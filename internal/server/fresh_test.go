package server_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"balto/internal/kind"
	m "balto/internal/machine"
	"balto/internal/repo"
	"balto/internal/server"
	"balto/internal/testkit"
	"balto/internal/toy"
)

// freshKind is the stand-in for code with the rule that tests go into new files.
// A test's input stands for its file.
type freshKind struct{ *standIn }

func (k freshKind) Existing(ctx context.Context, g kind.Ground, raw json.RawMessage) (string, error) {
	t, err := toy.ParseTest(raw)
	if err != nil {
		return "", err
	}
	found, err := k.repos.Exists(ctx, g.Project, g.Base, t.Input)
	if err != nil || !found {
		return "", err
	}
	return t.Input, nil
}

var _ kind.Fresh = freshKind{}

// newFreshRig is a code rig whose project already has README, kept_test.go and
// pkg/inner_test.go.
func newFreshRig(t *testing.T) *codeRig {
	together(t)
	db := testkit.DB(t)
	c := &codeRig{rig: &rig{T: t, db: db, clock: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)}, dir: t.TempDir()}
	c.k = &standIn{repos: &repo.Store{Dir: filepath.Join(t.TempDir(), "repos")}, inputs: map[string]string{}, dir: c.dir}
	c.Server = server.New(db, server.Config{Now: func() time.Time { return c.clock }, Repos: c.k.repos, Kinds: map[string]kind.Kind{"code": freshKind{c.k}}})
	gitIn(t, c.dir, "init", "-q", "-b", "main")
	os.MkdirAll(filepath.Join(c.dir, "pkg"), 0o755)
	for name, body := range map[string]string{"README": "hello\n", "kept_test.go": "package p\n", "pkg/inner_test.go": "package pkg\n"} {
		c.ok(os.WriteFile(filepath.Join(c.dir, name), []byte(body), 0o644))
	}
	gitIn(t, c.dir, "add", "-A")
	gitIn(t, c.dir, "commit", "-qm", "first")
	_, err := c.AddProject(ctx, server.ProjectRequest{Name: "p", Repo: c.dir})
	c.ok(err)
	token, err := c.AddWorker(ctx, "w")
	c.ok(err)
	c.work, err = c.Connect(ctx, token, server.Protocol, []m.Model{cheapA, strongB}, server.Can{Kind: "code"})
	c.ok(err)
	return c
}

// fileTest is a test in a file: for the stand-in, its input is the file.
func fileTest(kind string, requirement int, file string) map[string]any {
	t := map[string]any{"requirement": requirement, "body": map[string]string{"input": file, "expected": "yes"}}
	if kind != "" {
		t["kind"] = kind
	}
	return t
}

func tests(ts ...map[string]any) map[string]any {
	all := []any{}
	for _, t := range ts {
		all = append(all, t)
	}
	return map[string]any{"tests": all}
}

// refusedFor checks a file_exists refusal and what its message names.
func (c *codeRig) refusedFor(a server.Answer, n, path string) {
	c.Helper()
	c.refused(a, "file_exists")
	if !strings.Contains(a.Error.Message, "test "+n) || !strings.Contains(a.Error.Message, path) {
		c.Fatalf("the message does not name test %s and %s: %q", n, path, a.Error.Message)
	}
}

// QA's tests go into files that the project does not have yet.
func TestTestsGoInNewFiles(t *testing.T) {
	c := newFreshRig(t)
	c.start(spec)
	qa := c.rig.until(c.work, m.Tests)
	c.refusedFor(c.tool(c.work, qa, "submit_tests", tests(fileTest("example", 1, "kept_test.go"))), "1", "kept_test.go")
	if a := c.tool(c.work, qa, "submit_tests", tests(fileTest("example", 1, "new_test.go"))); !a.OK {
		t.Fatal(a.Error)
	}
}
