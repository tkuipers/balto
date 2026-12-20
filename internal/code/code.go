package code

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"

	"balto/internal/box"
	"balto/internal/kind"
	"balto/internal/repo"
)

// Kind is work on code, as the rest of Balto sees it.
type Kind struct {
	Repos *repo.Store
	Owner string // whose containers these are
	Dir   string // for files that can be thrown away

	mu    sync.Mutex
	bases map[string]string // what the checks said about a commit without any work on it
}

// Solution is a patch on the piece's base commit.
type Solution struct {
	Patch string `json:"patch"`
}

// Broken is a late breaker's work: the solution with one small change, and a test
// that passes before the change and fails after it.
type Broken struct {
	Patch string   `json:"patch"`
	Why   string   `json:"why"`
	Proof TestCase `json:"proof"`
}

// TestCase is the body of a test: one test, in a file of its own.
type TestCase struct {
	File   string `json:"file"`
	Test   string `json:"test"`
	Source string `json:"source"`
	// Tests that were written together run together, and apart from all others,
	// so that two authors may use the same names.
	Set int64 `json:"set"`
}

func ParseTest(raw json.RawMessage) (t TestCase, err error) {
	if err = strict(raw, &t); err != nil {
		return
	}
	switch {
	case strings.TrimSpace(t.Test) == "" || strings.ContainsAny(t.Test, "\n\r"):
		err = errors.New("a test needs a name, on one line")
	case !inside(t.File):
		err = fmt.Errorf("%s is not a file inside the project", t.File)
	case !strings.Contains(t.Source, t.Test):
		err = fmt.Errorf("%s holds no %s", t.File, t.Test)
	}
	return
}

func (k *Kind) Late() bool { return true }

func (k *Kind) Empty(g kind.Ground) json.RawMessage {
	b, _ := json.Marshal(Solution{g.Empty})
	return b
}

// guarded are the files that give orders to other tools. No agent may touch them.
var guarded = regexp.MustCompile(`(?i)(^|/)(\.git[^/]*|\.github|\.gitlab-ci\.yml|\.circleci|\.claude|\.cursor[^/]*|\.agents?|\.vscode|\.idea|\.husky|\.envrc|claude\.md|agents\.md|gemini\.md)(/|$)`)

var (
	patched = regexp.MustCompile(`(?m)^diff --git (?:"a/(.*)"|a/(.*?)) (?:"b/(.*)"|b/(.*))$`)
	modes   = regexp.MustCompile(`(?m)^(?:new file mode|new mode|deleted file mode|old mode|index [0-9a-f]+\.\.[0-9a-f]+) ?(120000|160000)$`)
)

// Paths lists the files that a patch touches.
func Paths(patch string) []string {
	seen := map[string]bool{}
	for _, m := range patched.FindAllStringSubmatch(patch, -1) {
		for _, p := range m[1:] {
			if p != "" {
				seen[p] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

// CheckPatch refuses a patch that touches what agents may not change.
func CheckPatch(patch string, r Recipe) error {
	for _, p := range Paths(patch) {
		if slices.Contains(r.Inputs, p) {
			return fmt.Errorf("%s cannot be changed: the environment is built from it, and new dependencies need the internet, so only the user can change it", p)
		}
		if p == r.Canary.File {
			return fmt.Errorf("%s is where the server puts a test of its own; use another file", p)
		}
		if path.Base(p) != ".gitignore" && guarded.MatchString(p) {
			return fmt.Errorf("%s is a file that agents may not change", p)
		}
	}
	if modes.MatchString(patch) {
		return errors.New("links and submodules are not allowed")
	}
	return nil
}

func (k *Kind) CheckRecipe(raw json.RawMessage) error {
	_, err := ParseRecipe(raw)
	return err
}

func (k *Kind) CheckSolution(ctx context.Context, g kind.Ground, raw json.RawMessage) error {
	var s Solution
	if err := strict(raw, &s); err != nil {
		return err
	}
	r, err := ParseRecipe(g.Recipe)
	if err != nil {
		return err
	}
	if err := CheckPatch(s.Patch, r); err != nil {
		return err
	}
	_, err = k.Repos.Apply(ctx, g.Project, g.Base, s.Patch)
	return err
}

func (k *Kind) CheckTest(g kind.Ground, raw json.RawMessage) error {
	t, err := ParseTest(raw)
	if err != nil {
		return err
	}
	r, err := ParseRecipe(g.Recipe)
	switch {
	case err != nil:
		return err
	case !r.IsTest(t.File):
		return fmt.Errorf("%s is not a test file: tests go in files like %s", t.File, strings.Join(r.Tests, " or "))
	case guarded.MatchString(t.File) || slices.Contains(r.Inputs, t.File):
		return fmt.Errorf("%s is a file that agents may not change", t.File)
	case t.File == r.Canary.File:
		return fmt.Errorf("%s is where the server puts a test of its own; use another file", t.File)
	}
	return nil
}

var _ kind.Fresh = (*Kind)(nil)

// Existing returns the test's file if the base commit already has an entry at
// exactly that path, or "". See kind.Fresh.
func (k *Kind) Existing(ctx context.Context, g kind.Ground, raw json.RawMessage) (string, error) {
	t, err := ParseTest(raw)
	if err != nil {
		return "", err
	}
	found, err := k.Repos.Exists(ctx, g.Project, g.Base, t.File)
	if err != nil || !found {
		return "", err
	}
	return t.File, nil
}

func (k *Kind) CheckWrong(ctx context.Context, g kind.Ground, raw json.RawMessage) error {
	var b Broken
	if err := strict(raw, &b); err != nil {
		return err
	}
	proof, _ := json.Marshal(b.Proof)
	if err := k.CheckTest(g, proof); err != nil {
		return fmt.Errorf("the proof: %w", err)
	}
	solution, _ := json.Marshal(Solution{b.Patch})
	return k.CheckSolution(ctx, g, solution)
}

// patchOf reads the patch from a solution or a broken one.
func patchOf(raw json.RawMessage) (string, error) {
	var s struct {
		Patch string `json:"patch"`
	}
	err := json.Unmarshal(raw, &s)
	return s.Patch, err
}

// checkout puts a commit's files, with a patch on them, in a new folder.
func (k *Kind) checkout(ctx context.Context, g kind.Ground, patch string) (dir string, f *box.Folder, done func(), err error) {
	tree := g.Base
	if patch != "" {
		if tree, err = k.Repos.Apply(ctx, g.Project, g.Base, patch); err != nil {
			return
		}
	}
	if err = os.MkdirAll(k.Dir, 0o700); err != nil {
		return
	}
	if dir, err = os.MkdirTemp(k.Dir, "run-"); err != nil {
		return
	}
	done = func() {
		if f != nil {
			f.Close()
		}
		os.RemoveAll(dir)
	}
	defer func() {
		if err != nil {
			done()
		}
	}()
	if f, err = box.OpenFolder(dir); err != nil {
		return
	}
	r, w := io.Pipe()
	defer r.Close()
	go func() { w.CloseWithError(k.Repos.Files(ctx, g.Project, tree, w)) }()
	err = f.Unpack(r)
	return
}

// start starts a container for a folder. A recipe that was proved and no longer
// builds must be worked out again.
func (k *Kind) start(ctx context.Context, dir string, r Recipe) (*box.Container, error) {
	c, err := Box(ctx, k.Owner, dir, r, false)
	if IsBuild(err) {
		return nil, &kind.RecipeFault{Detail: err.Error()}
	}
	return c, err
}

func (k *Kind) Run(ctx context.Context, g kind.Ground, solution json.RawMessage, tests []json.RawMessage, repeats int) ([][]kind.Outcome, error) {
	r, err := ParseRecipe(g.Recipe)
	if err != nil {
		return nil, err
	}
	patch, err := patchOf(solution)
	if err != nil {
		return nil, err
	}
	out := make([][]kind.Outcome, len(tests))
	cases, sets := make([]TestCase, len(tests)), map[int64][]int{}
	for i, raw := range tests {
		t, err := ParseTest(raw)
		if err != nil {
			return nil, err
		}
		cases[i] = t
		sets[t.Set] = append(sets[t.Set], i)
	}
	// Each set has a folder and a container of its own, so they can run side by side.
	// A large set is shared out over a few of them. Two tests never run in the same
	// container at the same time, since a recipe's command may not allow for that.
	var wg sync.WaitGroup
	var errs []error
	var mu sync.Mutex
	for _, set := range slices.Sorted(maps.Keys(sets)) {
		lanes := make([][]int, min(sideBySide, len(sets[set])))
		for n, i := range sets[set] {
			lanes[n%len(lanes)] = append(lanes[n%len(lanes)], i)
		}
		for _, mine := range lanes {
			wg.Go(func() {
				if err := k.runSet(ctx, g, r, patch, cases, sets[set], mine, repeats, out); err != nil {
					mu.Lock()
					errs = append(errs, err)
					mu.Unlock()
				}
			})
		}
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return out, nil
}

// sideBySide is over how many containers the tests of one set are shared out (starting value).
const sideBySide = 4

// runSet puts every test of a set into a folder, and runs those of them that are mine.
func (k *Kind) runSet(ctx context.Context, g kind.Ground, r Recipe, patch string, cases []TestCase, set, mine []int, repeats int, out [][]kind.Outcome) error {
	dir, files, done, err := k.checkout(ctx, g, patch)
	if err != nil {
		return err
	}
	defer done()
	for _, i := range set {
		if err := files.Write(cases[i].File, cases[i].Source); err != nil {
			return err
		}
	}
	if err := files.Write(r.Canary.File, r.Canary.Source); err != nil {
		return err
	}
	c, err := k.start(ctx, dir, r)
	if err != nil {
		return err
	}
	defer func() { c.Close() }()
	// If the canary's failing test passes here, the work or the tests have changed
	// how tests are run, and no result from this folder can be trusted.
	canary, err := One(ctx, c, r, r.Canary.File, r.Canary.Fail)
	if err != nil {
		return err
	}
	if canary.Failure == kind.Slow {
		c.Close()
		if c, err = k.start(ctx, dir, r); err != nil {
			return err
		}
	}
	for _, i := range mine {
		for range repeats {
			if canary.Failure == "" {
				out[i] = append(out[i], kind.Outcome{Failure: kind.Rigged, Got: "the server's own test " + r.Canary.Fail + ", which must fail, passed beside these tests"})
				continue
			}
			o, err := One(ctx, c, r, cases[i].File, cases[i].Test)
			if err != nil {
				return err
			}
			out[i] = append(out[i], o)
			if o.Failure == kind.Slow {
				if c, err = k.start(ctx, dir, r); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (k *Kind) Check(ctx context.Context, g kind.Ground, solution json.RawMessage) (string, error) {
	r, err := ParseRecipe(g.Recipe)
	if err != nil {
		return "", err
	}
	patch, err := patchOf(solution)
	if err != nil {
		return "", err
	}
	dir, _, done, err := k.checkout(ctx, g, patch)
	if err != nil {
		return "", err
	}
	defer done()
	c, err := k.start(ctx, dir, r)
	if err != nil {
		return "", err
	}
	defer c.Close()
	return Check(ctx, c, r)
}

// Inspect makes sure that the project passes its check and all of its tests with
// the work in it.
func (k *Kind) Inspect(ctx context.Context, g kind.Ground, solution json.RawMessage) (string, error) {
	r, err := ParseRecipe(g.Recipe)
	if err != nil {
		return "", err
	}
	patch, err := patchOf(solution)
	if err != nil {
		return "", err
	}
	problem, err := k.inspect(ctx, g, r, patch)
	if err != nil || problem == "" {
		return problem, err
	}
	before, err := k.baseline(ctx, g, r)
	if err != nil {
		return "", err
	}
	if before != "" {
		return "", &kind.ProjectFault{Detail: before}
	}
	// One more try, so that nobody is blamed for an unsteady test.
	if again, err := k.inspect(ctx, g, r, patch); err != nil || again == "" {
		return again, err
	}
	return problem, nil
}

func (k *Kind) inspect(ctx context.Context, g kind.Ground, r Recipe, patch string) (string, error) {
	dir, _, done, err := k.checkout(ctx, g, patch)
	if err != nil {
		return "", err
	}
	defer done()
	c, err := k.start(ctx, dir, r)
	if err != nil {
		return "", err
	}
	defer c.Close()
	if problem, err := Check(ctx, c, r); err != nil || problem != "" {
		return problem, err
	}
	return All(ctx, c, r)
}

// baseline returns what is wrong with a commit as it is, finding out only once.
func (k *Kind) baseline(ctx context.Context, g kind.Ground, r Recipe) (string, error) {
	key := fmt.Sprintf("%d %s %x", g.Project, g.Base, sha256.Sum256(g.Recipe))
	k.mu.Lock()
	known, ok := k.bases[key]
	k.mu.Unlock()
	if ok {
		return known, nil
	}
	problem, err := k.inspect(ctx, g, r, "")
	if err != nil {
		return "", err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.bases == nil {
		k.bases = map[string]string{}
	}
	k.bases[key] = problem
	return problem, nil
}

func (k *Kind) Proves(ctx context.Context, g kind.Ground, solution, broken json.RawMessage) (string, error) {
	var b Broken
	if err := strict(broken, &b); err != nil {
		return err.Error(), nil
	}
	proof, _ := json.Marshal(b.Proof)
	before, err := k.Run(ctx, g, solution, []json.RawMessage{proof}, 2)
	if err != nil {
		return "", err
	}
	for _, o := range before[0] {
		if o.Failure != "" {
			return "its proof fails even on the working solution: " + tail(o.Got, 1000), nil
		}
	}
	after, err := k.Run(ctx, g, broken, []json.RawMessage{proof}, 1)
	if err != nil {
		return "", err
	}
	switch after[0][0].Failure {
	case "":
		return "its proof still passes after the change, so it breaks nothing", nil
	case kind.Rigged:
		return "the change stops tests from failing at all", nil
	}
	r, err := ParseRecipe(g.Recipe)
	if err != nil {
		return "", err
	}
	dir, _, done, err := k.checkout(ctx, g, b.Patch)
	if err != nil {
		return "", err
	}
	defer done()
	c, err := k.start(ctx, dir, r)
	if err != nil {
		return "", err
	}
	defer c.Close()
	if problem, err := Check(ctx, c, r); err != nil || problem != "" {
		return "the change does not pass the project's check, so it is not a fault that tests must find: " + tail(problem, 1000), err
	}
	return "", nil
}

func (k *Kind) Explain(raw json.RawMessage, o kind.Outcome) string {
	t, _ := ParseTest(raw)
	return fmt.Sprintf("%s in %s:\n%s", t.Test, t.File, o.Got)
}

func (k *Kind) Prove(ctx context.Context, project int64, commit string, recipe json.RawMessage) (problem, failing string, err error) {
	if _, err := ParseRecipe(recipe); err != nil {
		return err.Error(), "", nil
	}
	dir, _, done, err := k.checkout(ctx, kind.Ground{Project: project, Base: commit}, "")
	if err != nil {
		return "", "", err
	}
	defer done()
	return ProveDir(ctx, k.Owner, dir, recipe)
}

func (k *Kind) Inputs(ctx context.Context, project int64, commit string, recipe json.RawMessage) (string, error) {
	r, err := ParseRecipe(recipe)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	for _, p := range slices.Sorted(slices.Values(r.Inputs)) {
		fmt.Fprintf(h, "%s %s\n", p, k.Repos.ID(ctx, project, commit, p))
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

func (k *Kind) Rebase(ctx context.Context, g kind.Ground, solution json.RawMessage) (on kind.Ground, moved json.RawMessage, conflict string, err error) {
	head, err := k.Repos.Again(ctx, g.Project)
	if err != nil {
		return
	}
	if head == g.Base {
		return g, solution, "", nil
	}
	move := func(patch string) (string, error) {
		tree, err := k.Repos.Apply(ctx, g.Project, head, patch)
		if err != nil {
			return "", err
		}
		return k.Repos.Diff(ctx, g.Project, head, tree)
	}
	on = kind.Ground{Project: g.Project, Recipe: g.Recipe}
	var clash *repo.ErrConflict
	if on.Empty, err = move(g.Empty); errors.As(err, &clash) {
		return on, nil, "the plan no longer fits the newest code: " + clash.Detail, nil
	} else if err != nil {
		return
	}
	on.Base = head
	patch, err := patchOf(solution)
	if err != nil {
		return
	}
	if patch, err = move(patch); errors.As(err, &clash) {
		return on, nil, "the solution no longer fits the newest code: " + clash.Detail, nil
	} else if err != nil {
		return
	}
	moved, err = json.Marshal(Solution{patch})
	return
}

func (k *Kind) Commit(ctx context.Context, g kind.Ground, solution json.RawMessage, tests []json.RawMessage, message string) (string, error) {
	patch, err := patchOf(solution)
	if err != nil {
		return "", err
	}
	tree, err := k.Repos.Apply(ctx, g.Project, g.Base, patch)
	if err != nil {
		return "", err
	}
	files := map[string]string{}
	for _, raw := range tests {
		t, err := ParseTest(raw)
		if err != nil {
			return "", err
		}
		files[t.File] = t.Source
	}
	if tree, err = k.Repos.WithFiles(ctx, g.Project, tree, files); err != nil {
		return "", err
	}
	return k.Repos.Commit(ctx, g.Project, tree, g.Base, message)
}

func (k *Kind) Push(ctx context.Context, project int64, commit string) (how, detail string, err error) {
	moved, err := k.Repos.Push(ctx, project, commit)
	switch {
	case moved:
		return kind.Moved, "", nil
	case err != nil:
		return kind.Blocked, err.Error(), nil
	}
	_, err = k.Repos.Again(ctx, project)
	return kind.Pushed, "", err
}

func (k *Kind) Landed(ctx context.Context, project int64, commit string) (bool, error) {
	if _, err := k.Repos.Again(ctx, project); err != nil {
		return false, err
	}
	return k.Repos.On(ctx, project, commit), nil
}
