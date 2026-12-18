package gocode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"balto/internal/box"
	"balto/internal/kind"
	"balto/internal/repo"
)

// Kind is work on Go code, as the rest of Balto sees it.
type Kind struct {
	Repos *repo.Store
	Owner string // whose containers these are
	Dir   string // for files that can be thrown away, and what is worth remembering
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

func strict(raw []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode(v)
}

func (k *Kind) Late() bool { return true }

func (k *Kind) Empty(g kind.Ground) json.RawMessage {
	b, _ := json.Marshal(Solution{g.Empty})
	return b
}

// guarded are the files that give orders to other tools, or that decide how the
// work is tested. No agent may touch them.
var guarded = regexp.MustCompile(`(?i)(^|/)(\.git[^/]*|\.github|\.gitlab-ci\.yml|\.circleci|\.claude|\.cursor[^/]*|\.agents?|\.vscode|\.idea|\.husky|\.envrc|claude\.md|agents\.md|gemini\.md|\.balto\.json|go\.mod|go\.sum|go\.work|go\.work\.sum|vendor)(/|$)`)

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
func CheckPatch(patch string) error {
	for _, p := range Paths(patch) {
		if path.Base(p) == ".gitignore" {
			continue
		}
		if guarded.MatchString(p) {
			if b := path.Base(p); b == "go.mod" || b == "go.sum" {
				return fmt.Errorf("%s cannot be changed: new dependencies need the internet, so only the user can add them", p)
			}
			return fmt.Errorf("%s is a file that agents may not change", p)
		}
	}
	if modes.MatchString(patch) {
		return errors.New("links and submodules are not allowed")
	}
	return nil
}

func (k *Kind) CheckSolution(ctx context.Context, g kind.Ground, raw json.RawMessage) error {
	var s Solution
	if err := strict(raw, &s); err != nil {
		return err
	}
	if err := CheckPatch(s.Patch); err != nil {
		return err
	}
	_, err := k.Repos.Apply(ctx, g.Project, g.Base, s.Patch)
	return err
}

func (k *Kind) CheckTest(raw json.RawMessage) error {
	t, err := parseTest(raw)
	if err == nil && guarded.MatchString(t.File) {
		err = fmt.Errorf("%s is a file that agents may not change", t.File)
	}
	return err
}

func (k *Kind) CheckWrong(ctx context.Context, g kind.Ground, raw json.RawMessage) error {
	var b Broken
	if err := strict(raw, &b); err != nil {
		return err
	}
	proof, _ := json.Marshal(b.Proof)
	if err := k.CheckTest(proof); err != nil {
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

// checkout puts a solution's files in a new folder.
func (k *Kind) checkout(ctx context.Context, g kind.Ground, solution json.RawMessage) (dir string, f *box.Folder, done func(), err error) {
	patch, err := patchOf(solution)
	if err != nil {
		return
	}
	tree, err := k.Repos.Apply(ctx, g.Project, g.Base, patch)
	if err != nil {
		return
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

// how long a set of new tests may take, each time they are run (starting value).
const newTests = 5 * time.Minute

func (k *Kind) Run(ctx context.Context, g kind.Ground, solution json.RawMessage, tests []json.RawMessage, repeats int) ([][]kind.Outcome, error) {
	out := make([][]kind.Outcome, len(tests))
	cases, sets := make([]TestCase, len(tests)), map[int64][]int{}
	for i, raw := range tests {
		t, err := parseTest(raw)
		if err != nil {
			return nil, err
		}
		cases[i] = t
		sets[t.Set] = append(sets[t.Set], i)
	}
	for _, set := range slices.Sorted(maps.Keys(sets)) {
		if err := k.runSet(ctx, g, solution, cases, sets[set], repeats, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (k *Kind) runSet(ctx context.Context, g kind.Ground, solution json.RawMessage, cases []TestCase, set []int, repeats int, out [][]kind.Outcome) error {
	dir, files, done, err := k.checkout(ctx, g, solution)
	if err != nil {
		return err
	}
	defer done()
	names, dirs := map[string]bool{}, map[string]bool{}
	for _, i := range set {
		t := cases[i]
		if err := files.Write(t.File, t.Source); err != nil {
			return err
		}
		names[t.Test], dirs["./"+path.Dir(t.File)] = true, true
	}
	c, conf, err := Box(ctx, k.Owner, dir, false)
	if err != nil {
		return err
	}
	defer c.Close()
	args := append([]string{"-count", fmt.Sprint(repeats), "-run", "^(" + strings.Join(slices.Sorted(maps.Keys(names)), "|") + ")$"}, conf.Flags...)
	// Repeating them takes that many times as long.
	r, err := Test(ctx, c, newTests*time.Duration(max(repeats, 1)), append(args, slices.Sorted(maps.Keys(dirs))...)...)
	if err != nil {
		return err
	}
	for _, i := range set {
		out[i] = r.Of(path.Dir(cases[i].File), cases[i].Test, repeats)
	}
	return nil
}

// Inspect makes sure that the code is formatted and passes go vet, and that every
// test that passed before still passes.
func (k *Kind) Inspect(ctx context.Context, g kind.Ground, solution json.RawMessage) (string, error) {
	before, err := k.baseline(ctx, g)
	if err != nil {
		return "", err
	}
	patch, err := patchOf(solution)
	if err != nil {
		return "", err
	}
	now, flaky, problem, err := k.inspect(ctx, g, solution, Paths(patch), before)
	if err != nil || problem != "" {
		return problem, err
	}
	var bad []string
	for _, t := range slices.Sorted(maps.Keys(now)) {
		if _, already := before[t]; !already && !flaky[t] {
			bad = append(bad, t+"\n"+now[t])
		}
	}
	if len(bad) == 0 {
		return "", nil
	}
	return tail(fmt.Sprintf("%d tests that passed before now fail:\n%s", len(bad), strings.Join(bad, "\n\n")), 8000), nil
}

// baseline returns the tests that already fail without the solution.
func (k *Kind) baseline(ctx context.Context, g kind.Ground) (map[string]string, error) {
	file := filepath.Join(k.Dir, "baselines", fmt.Sprintf("%d-%s.json", g.Project, g.Base))
	known := map[string]string{}
	if b, err := os.ReadFile(file); err == nil && json.Unmarshal(b, &known) == nil {
		return known, nil
	}
	known, _, problem, err := k.inspect(ctx, g, json.RawMessage(`{"patch":""}`), nil, nil)
	if err != nil {
		return nil, err
	}
	if problem != "" {
		return nil, errors.New("the project does not build as it is: " + problem)
	}
	b, err := json.Marshal(known)
	if err == nil {
		err = os.MkdirAll(filepath.Dir(file), 0o700)
	}
	if err == nil {
		err = os.WriteFile(file, b, 0o600)
	}
	return known, err
}

func (k *Kind) inspect(ctx context.Context, g kind.Ground, solution json.RawMessage, changed []string, before map[string]string) (failed map[string]string, flaky map[string]bool, problem string, err error) {
	dir, files, done, err := k.checkout(ctx, g, solution)
	if err != nil {
		return
	}
	defer done()
	c, conf, err := Box(ctx, k.Owner, dir, false)
	if err != nil {
		return
	}
	defer c.Close()
	if problem, err = Quick(ctx, c, files, changed); err != nil || problem != "" {
		return
	}
	r, err := Test(ctx, c, minutes(conf.Minutes), append(append([]string{"-count", "1"}, conf.Flags...), "./...")...)
	if err != nil {
		return
	}
	failed, flaky = r.Failed(), map[string]bool{}
	if r.Stopped {
		failed[". (all tests)"] = fmt.Sprintf("the tests took longer than %d minutes", conf.Minutes)
	}
	// One more try for what failed, so that nobody is blamed for an unsteady test.
	for t := range failed {
		dir, name, _ := strings.Cut(t, " ")
		if _, already := before[t]; already || before == nil || !strings.HasPrefix(name, "Test") {
			continue
		}
		again, err := Test(ctx, c, newTests, append(append([]string{"-count", "1", "-run", "^" + name + "$"}, conf.Flags...), "./"+dir)...)
		if err != nil {
			return nil, nil, "", err
		}
		flaky[t] = again.Of(dir, name, 1)[0].Failure == ""
	}
	return
}

// Quick makes the checks that take seconds: formatting, go build and go vet.
func Quick(ctx context.Context, c *box.Container, files *box.Folder, changed []string) (problem string, err error) {
	var gofiles []string
	for _, p := range changed {
		if strings.HasSuffix(p, ".go") && files.Exists(p) {
			gofiles = append(gofiles, p)
		}
	}
	if len(gofiles) > 0 {
		r, err := c.Exec(ctx, time.Minute, 4000, append([]string{"gofmt", "-l"}, gofiles...)...)
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(r.Output) != "" {
			return "not formatted with gofmt:\n" + r.Output, nil
		}
	}
	for _, what := range []string{"build", "vet"} {
		r, err := c.Exec(ctx, 10*time.Minute, 8000, "go", what, "./...")
		if err != nil {
			return "", err
		}
		if r.Exit != 0 {
			return "go " + what + " fails:\n" + r.Output, nil
		}
	}
	return "", nil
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
	case kind.NoBuild:
		return "the code no longer compiles after the change: " + tail(after[0][0].Got, 1000), nil
	}
	return "", nil
}

func (k *Kind) Explain(raw json.RawMessage, o kind.Outcome) string {
	t, _ := parseTest(raw)
	return fmt.Sprintf("%s in %s:\n%s", t.Test, t.File, o.Got)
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
	on = kind.Ground{Project: g.Project}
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
		t, err := parseTest(raw)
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
