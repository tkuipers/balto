package repo

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestStore(t *testing.T) {
	ctx := context.Background()
	src := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = src
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=x", "GIT_AUTHOR_EMAIL=x@x", "GIT_COMMITTER_NAME=x", "GIT_COMMITTER_EMAIL=x@x")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
		return strings.TrimSpace(string(out))
	}
	commit := func(name, body string) string {
		os.WriteFile(filepath.Join(src, name), []byte(body), 0o644)
		run("add", "-A")
		run("commit", "-qm", name)
		return run("rev-parse", "HEAD")
	}
	run("init", "-q", "-b", "main")
	first := commit("a.txt", "one")

	s := &Store{Dir: filepath.Join(t.TempDir(), "repos")}
	if err := s.Add(ctx, 1, src, "nope"); err == nil {
		t.Fatal("took a branch that does not exist")
	}
	if err := s.Add(ctx, 1, src, "main"); err != nil {
		t.Fatal(err)
	}
	if s.Head(1) != first {
		t.Fatalf("%s, not %s", s.Head(1), first)
	}
	second := commit("b.txt", "two")
	os.WriteFile(filepath.Join(src, "loose.txt"), []byte("not committed"), 0o644)
	if head, err := s.Refresh(ctx, 1, src, "main"); err != nil || head != second || s.Head(1) != second {
		t.Fatal(head, err)
	}
	var b bytes.Buffer
	if err := s.Files(ctx, 1, first, &b); err != nil || !bytes.Contains(b.Bytes(), []byte("a.txt")) || bytes.Contains(b.Bytes(), []byte("b.txt")) {
		t.Fatal("the archive does not hold the first commit")
	}
	for path, want := range map[string]bool{"a.txt": true, "b.txt": true, "c.txt": false, "loose.txt": false, ".": true, "../a.txt": false, "": true} {
		if got := s.Has(ctx, 1, second, path); got != want {
			t.Errorf("%q: %v", path, got)
		}
	}
	// The user may rewrite history; the clone follows.
	run("reset", "-q", "--hard", first)
	if head, err := s.Refresh(ctx, 1, src, "main"); err != nil || head != first {
		t.Fatal(head, err)
	}
}
