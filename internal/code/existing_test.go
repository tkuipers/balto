package code

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"balto/internal/kind"
	"balto/internal/repo"
)

// trunk is a user's repository holding the shell project, made for one test.
type trunk struct {
	t   *testing.T
	dir string
}

func newTrunk(t *testing.T) *trunk {
	tr := &trunk{t: t, dir: t.TempDir()}
	tr.git("init", "-q", "-b", "main")
	return tr
}

func (tr *trunk) git(args ...string) string {
	tr.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = tr.dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=x", "GIT_AUTHOR_EMAIL=x@x", "GIT_COMMITTER_NAME=x", "GIT_COMMITTER_EMAIL=x@x")
	out, err := cmd.CombinedOutput()
	if err != nil {
		tr.t.Fatalf("git %v: %s", args, out)
	}
	return strings.TrimSpace(string(out))
}

// commit writes these files and commits everything, returning the commit.
func (tr *trunk) commit(files map[string]string) string {
	tr.t.Helper()
	for name, body := range files {
		p := filepath.Join(tr.dir, name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			tr.t.Fatal(err)
		}
	}
	tr.git("add", "-A")
	tr.git("commit", "-qm", "change")
	return tr.git("rev-parse", "HEAD")
}

// kindOn clones the trunk as project 1, for a Kind to read.
func (tr *trunk) kindOn() *Kind {
	tr.t.Helper()
	s := &repo.Store{Dir: filepath.Join(tr.t.TempDir(), "repos")}
	if err := s.Add(context.Background(), 1, tr.dir, "main"); err != nil {
		tr.t.Fatal(err)
	}
	return &Kind{Repos: s, Dir: tr.t.TempDir()}
}

func testIn(file string) json.RawMessage {
	b, _ := json.Marshal(TestCase{File: file, Test: "test_x", Source: "test_x() { true; }\n"})
	return b
}

// A test whose file the base already has names that file; a new file names nothing.
func TestExistingNamesAFileOfTheBase(t *testing.T) {
	tr := newTrunk(t)
	base := tr.commit(project)
	k := tr.kindOn()
	g := kind.Ground{Project: 1, Base: base, Recipe: recipe(nil)}
	if got, err := k.Existing(context.Background(), g, testIn("tests/greet_test.sh")); err != nil || got != "tests/greet_test.sh" {
		t.Fatalf("an existing file: %q %v", got, err)
	}
	if got, err := k.Existing(context.Background(), g, testIn("tests/new_test.sh")); err != nil || got != "" {
		t.Fatalf("a new file: %q %v", got, err)
	}
}
