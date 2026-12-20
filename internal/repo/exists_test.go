package repo

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// gitRepo is a user's repository, made for one test.
type gitRepo struct {
	t   *testing.T
	dir string
}

func newGitRepo(t *testing.T) *gitRepo {
	g := &gitRepo{t: t, dir: t.TempDir()}
	g.run("init", "-q", "-b", "main")
	return g
}

func (g *gitRepo) run(args ...string) string {
	g.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = g.dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=x", "GIT_AUTHOR_EMAIL=x@x", "GIT_COMMITTER_NAME=x", "GIT_COMMITTER_EMAIL=x@x")
	out, err := cmd.CombinedOutput()
	if err != nil {
		g.t.Fatalf("git %v: %s", args, out)
	}
	return strings.TrimSpace(string(out))
}

// commit writes these files and commits everything, returning the commit.
func (g *gitRepo) commit(files map[string]string) string {
	g.t.Helper()
	for name, body := range files {
		p := filepath.Join(g.dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			g.t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			g.t.Fatal(err)
		}
	}
	g.run("add", "-A")
	g.run("commit", "-qm", "change")
	return g.run("rev-parse", "HEAD")
}

// store clones the repository as project 1.
func (g *gitRepo) store() *Store {
	g.t.Helper()
	s := &Store{Dir: filepath.Join(g.t.TempDir(), "repos")}
	if err := s.Add(context.Background(), 1, g.dir, "main"); err != nil {
		g.t.Fatal(err)
	}
	return s
}

// Exists finds files and folders at exactly their path, and nothing else.
func TestExistsSeesEntriesOfTheCommit(t *testing.T) {
	ctx := context.Background()
	g := newGitRepo(t)
	commit := g.commit(map[string]string{"a/b_test.go": "package a\n", "README": "hello\n"})
	s := g.store()
	for path, want := range map[string]bool{
		"a/b_test.go": true,
		"a":           true,
		"README":      true,
		"A/b_test.go": false,
		"a/c_test.go": false,
	} {
		got, err := s.Exists(ctx, 1, commit, path)
		if err != nil {
			t.Fatalf("%q: %v", path, err)
		}
		if got != want {
			t.Errorf("%q: got %v, want %v", path, got, want)
		}
	}
}
