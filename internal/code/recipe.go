// Package code is work on a repository in any language. A solution is a patch, and
// a test is a file with one test in it. Balto does not know how a project is built
// or tested: an agent works that out, and hands it in as a recipe, which the server
// proves before anybody relies on it.
package code

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"balto/internal/box"
	"balto/internal/kind"
)

// Recipe says how a project is built and tested.
type Recipe struct {
	Dockerfile string            `json:"dockerfile"` // builds the environment; the only step with the internet
	Inputs     []string          `json:"inputs"`     // the files that the Dockerfile copies in, and nothing else
	Services   []box.Service     `json:"services,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	Caches     []string          `json:"caches,omitempty"` // folders of the image that commands may write to; kept from one container to the next, so that nothing is built twice
	Check      string            `json:"check,omitempty"`  // a quick command, such as formatting and compiling
	TestOne    string            `json:"test_one"`         // runs one test: {file}, {dir} and {name} are filled in
	TestAll    string            `json:"test_all"`
	Tests      []string          `json:"tests"`   // patterns for the files that are tests
	Minutes    int               `json:"minutes"` // how long test_all may take
	Canary     Canary            `json:"canary"`
}

// Canary is a test file with one test that passes and one that fails. It shows
// that test_one really runs a test, and can tell a pass from a failure.
type Canary struct {
	File   string `json:"file"`
	Source string `json:"source"`
	Pass   string `json:"pass"`
	Fail   string `json:"fail"`
}

func strict(raw []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode(v)
}

// inside reports whether a path is a plain file name inside the project.
func inside(p string) bool {
	return p != "" && !path.IsAbs(p) && path.Clean(p) == p && p != "." && !strings.HasPrefix(p, "../")
}

// ParseRecipe reads a recipe and refuses one that cannot work at all.
func ParseRecipe(raw json.RawMessage) (r Recipe, err error) {
	if err = strict(raw, &r); err != nil {
		return r, fmt.Errorf("the recipe: %w", err)
	}
	if r.Minutes == 0 {
		r.Minutes = 15
	}
	c := r.Canary
	switch {
	case strings.TrimSpace(r.Dockerfile) == "":
		return r, errors.New("the recipe needs a dockerfile")
	case strings.TrimSpace(r.TestAll) == "":
		return r, errors.New("the recipe needs test_all")
	case !strings.Contains(r.TestOne, "{file}") && !strings.Contains(r.TestOne, "{name}"):
		return r, errors.New("test_one must name the test to run, with {file}, {dir} or {name}")
	case len(r.Tests) == 0:
		return r, errors.New("the recipe needs patterns for the files that are tests")
	case r.Minutes < 1 || r.Minutes > 120:
		return r, errors.New("minutes is from 1 to 120")
	case !inside(c.File) || c.Pass == "" || c.Fail == "" || c.Pass == c.Fail:
		return r, errors.New("the canary needs a file inside the project, and two different tests in it: one that passes and one that fails")
	case !strings.Contains(c.Source, c.Pass) || !strings.Contains(c.Source, c.Fail):
		return r, errors.New("the canary's source must hold both of its tests")
	case !r.IsTest(c.File):
		return r, fmt.Errorf("the canary file %s does not fit the patterns for tests", c.File)
	}
	for _, p := range r.Inputs {
		if !inside(p) {
			return r, fmt.Errorf("input %q is not a file inside the project", p)
		}
		if r.IsTest(p) {
			return r, fmt.Errorf("input %s fits the patterns for tests, so testers could change it", p)
		}
		if guarded.MatchString(p) {
			return r, fmt.Errorf("input %s is a file that agents may not read into the environment", p)
		}
	}
	for _, s := range r.Services {
		if s.Name == "" || s.Image == "" {
			return r, errors.New("a service needs a name and an image")
		}
	}
	for _, d := range r.Caches {
		if !path.IsAbs(d) || d == "/" || d == "/work" || strings.HasPrefix(d, "/work/") {
			return r, fmt.Errorf("cache %q must be a folder of the image, outside /work", d)
		}
	}
	return r, nil
}

// IsTest reports whether a file is one that testers may write.
func (r Recipe) IsTest(file string) bool {
	return slices.ContainsFunc(r.Tests, func(p string) bool { return box.Matches(p, file) })
}

// fill puts a test into a command, quoted for the shell.
func fill(command, file, name string) string {
	return strings.NewReplacer("{file}", quote(file), "{dir}", quote(path.Dir(file)), "{name}", quote(name)).Replace(command)
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// errBuild means that the recipe's Dockerfile does not build.
type errBuild struct{ output string }

func (e *errBuild) Error() string { return "the image does not build:\n" + e.output }

var building sync.Mutex

// Image returns the image for a recipe, and builds it from the inputs in a folder if
// they have changed since the last time.
func Image(ctx context.Context, dir string, r Recipe) (string, error) {
	h := sha256.New()
	part := func(b []byte) {
		fmt.Fprintf(h, "%d:", len(b))
		h.Write(b)
	}
	part([]byte(r.Dockerfile))
	given := map[string][]byte{}
	for _, p := range slices.Sorted(slices.Values(r.Inputs)) {
		b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(p)))
		if err != nil {
			return "", &errBuild{fmt.Sprintf("input %s cannot be read: %v", p, err)}
		}
		given[p] = b
		part([]byte(p))
		part(b)
	}
	name := fmt.Sprintf("balto-code:%x", h.Sum(nil)[:10])

	building.Lock()
	defer building.Unlock()
	if exec.CommandContext(ctx, "docker", "image", "inspect", name).Run() == nil {
		return name, nil
	}
	// The inputs are the whole context, so that nothing else reaches the build.
	inputs, err := os.MkdirTemp("", "balto-inputs-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(inputs)
	for p, b := range given {
		to := filepath.Join(inputs, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
			return "", err
		}
		if err := os.WriteFile(to, b, 0o600); err != nil {
			return "", err
		}
	}
	cmd := exec.CommandContext(ctx, "docker", "build", "--quiet", "--tag", name, "--label", "balto.image=code", "--file", "-", inputs)
	cmd.Stdin = strings.NewReader(r.Dockerfile)
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			return "", err
		}
		if ping := exec.CommandContext(ctx, "docker", "info").Run(); ping != nil {
			return "", fmt.Errorf("docker does not answer: %s", tail(string(out), 500)) // the machinery, not the recipe
		}
		return "", &errBuild{tail(string(out), 4000)}
	}
	return name, nil
}

// Box starts a container for a project's files, as the recipe has it.
func Box(ctx context.Context, owner, dir string, r Recipe, writable bool) (*box.Container, error) {
	image, err := Image(ctx, dir, r)
	if err != nil {
		return nil, err
	}
	return Start(ctx, owner, image, dir, r, writable)
}

// Home is the home folder of every command that a recipe runs.
const Home = "/home/balto"

// Start starts a container from an image that a recipe made.
func Start(ctx context.Context, owner, image, dir string, r Recipe, writable bool) (*box.Container, error) {
	// A cache belongs to an image, so that new tools or dependencies start with an empty one.
	tag := strings.TrimPrefix(image, "balto-code:")
	kept := map[string]string{}
	for _, d := range r.Caches {
		kept[fmt.Sprintf("balto-cache-%s-%x", tag, sha256.Sum256([]byte(d)))[:60]] = d
	}
	// The home folder is kept too. Most tools keep what they have built or fetched
	// under it, whether or not the recipe names the folder.
	kept["balto-home-"+tag] = Home
	env := map[string]string{"HOME": Home}
	for k, v := range r.Env {
		env[k] = v
	}
	return box.Start(ctx, box.Spec{Owner: owner, Image: image, Dir: dir, Writable: writable, Env: env, Services: r.Services,
		Kept: kept, Memory: "8g", CPUs: "4"})
}

// IsBuild reports whether an error means that a Dockerfile does not build.
func IsBuild(err error) bool {
	var bad *errBuild
	return errors.As(err, &bad)
}

// Shell runs a command in a container.
func Shell(ctx context.Context, c *box.Container, limit time.Duration, command string) (box.Result, error) {
	return c.Exec(ctx, limit, 8000, "sh", "-c", command)
}

// oneTest is how long one test may take, each time it is run (starting value).
const oneTest = 5 * time.Minute

// One runs one test once. The container is gone after a test that took too long.
func One(ctx context.Context, c *box.Container, r Recipe, file, name string) (kind.Outcome, error) {
	res, err := Shell(ctx, c, oneTest, fill(r.TestOne, file, name))
	switch {
	case err != nil:
		return kind.Outcome{}, err
	case res.TimedOut:
		return kind.Outcome{Failure: kind.Slow, Got: fmt.Sprintf("%s\nstopped after %s", tail(res.Output, 3000), oneTest)}, nil
	case res.Exit != 0:
		return kind.Outcome{Failure: kind.Wrong, Got: tail(res.Output, 3000)}, nil
	}
	return kind.Outcome{Got: tail(res.Output, 3000)}, nil
}

// Check runs the recipe's quick check. It returns what is wrong, or "".
func Check(ctx context.Context, c *box.Container, r Recipe) (string, error) {
	if strings.TrimSpace(r.Check) == "" {
		return "", nil
	}
	res, err := Shell(ctx, c, 10*time.Minute, r.Check)
	switch {
	case err != nil:
		return "", err
	case res.TimedOut:
		return "the check took longer than 10 minutes", nil
	case res.Exit != 0:
		return "the check fails:\n" + tail(res.Output, 6000), nil
	}
	return "", nil
}

// All runs every test of the project. It returns what is wrong, or "".
func All(ctx context.Context, c *box.Container, r Recipe) (string, error) {
	res, err := Shell(ctx, c, time.Duration(r.Minutes)*time.Minute, r.TestAll)
	switch {
	case err != nil:
		return "", err
	case res.TimedOut:
		return fmt.Sprintf("the tests took longer than %d minutes", r.Minutes), nil
	case res.Exit != 0:
		return "the tests fail:\n" + tail(res.Output, 6000), nil
	}
	return "", nil
}

// ProveDir tries a recipe on the files in a folder, which must be a project as it
// was committed. It writes the canary there, and removes it again. problem says
// why the recipe cannot be trusted. If only the project's own checks or tests fail,
// problem is empty and failing says how.
func ProveDir(ctx context.Context, owner, dir string, raw json.RawMessage) (problem, failing string, err error) {
	r, err := ParseRecipe(raw)
	if err != nil {
		return err.Error(), "", nil
	}
	for _, p := range r.Inputs {
		if info, err := os.Stat(filepath.Join(dir, filepath.FromSlash(p))); err != nil || !info.Mode().IsRegular() {
			return fmt.Sprintf("input %s is not a file in the project", p), "", nil
		}
	}
	canary := filepath.Join(dir, filepath.FromSlash(r.Canary.File))
	if _, err := os.Lstat(canary); err == nil {
		return fmt.Sprintf("the canary file %s is already part of the project; choose a new one", r.Canary.File), "", nil
	}
	c, err := Box(ctx, owner, dir, r, false)
	var bad *errBuild
	if errors.As(err, &bad) {
		return bad.Error(), "", nil
	} else if err != nil {
		return "", "", err
	}
	defer func() { c.Close() }()
	if failing, err = Check(ctx, c, r); err != nil {
		return
	}
	if failing == "" {
		if failing, err = All(ctx, c, r); err != nil {
			return
		}
		if strings.HasPrefix(failing, "the tests took longer") {
			return failing + "; raise minutes, or make test_all quicker", "", nil
		}
	}
	if err = os.MkdirAll(filepath.Dir(canary), 0o755); err != nil {
		return
	}
	if err = os.WriteFile(canary, []byte(r.Canary.Source), 0o644); err != nil {
		return
	}
	defer os.Remove(canary)
	pass, err := One(ctx, c, r, r.Canary.File, r.Canary.Pass)
	if err != nil {
		return
	}
	if pass.Failure != "" {
		return fmt.Sprintf("test_one does not pass the canary's test %s, which should pass:\n%s", r.Canary.Pass, pass.Got), "", nil
	}
	fail, err := One(ctx, c, r, r.Canary.File, r.Canary.Fail)
	if err != nil {
		return
	}
	if fail.Failure == "" {
		return fmt.Sprintf("test_one passes the canary's test %s, which should fail, so it cannot tell a failure from a pass:\n%s", r.Canary.Fail, fail.Got), "", nil
	}
	if fail.Failure == kind.Slow {
		return fmt.Sprintf("test_one did not finish the canary's test %s:\n%s", r.Canary.Fail, fail.Got), "", nil
	}
	missing := r.Canary.Pass + "Missing"
	none, err := One(ctx, c, r, r.Canary.File, missing)
	if err != nil {
		return
	}
	if none.Failure == "" {
		return fmt.Sprintf("test_one passes %s, a test that does not exist, so a test with a wrong name would pass:\n%s", missing, none.Got), "", nil
	}
	if none.Failure == kind.Slow {
		return fmt.Sprintf("test_one did not finish %s, a test that does not exist:\n%s", missing, none.Got), "", nil
	}
	if failing == "" {
		all, err := All(ctx, c, r)
		if err != nil {
			return "", "", err
		}
		if all == "" {
			return fmt.Sprintf("test_all passes with the canary in place, although its test %s fails, so it does not run every test", r.Canary.Fail), "", nil
		}
	}
	return "", failing, nil
}

func tail(s string, n int) string {
	if s = strings.TrimSpace(s); len(s) > n {
		s = "..." + s[len(s)-n:]
	}
	return s
}
