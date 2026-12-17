// Package repo keeps the server's own clones of the projects' repositories.
package repo

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

type Store struct {
	Dir string

	mu    sync.Mutex
	heads map[int64]string
}

func (s *Store) path(project int64) string { return filepath.Join(s.Dir, fmt.Sprint(project)+".git") }

// git runs one command. Tyler's own Git settings and hooks play no part, and no
// remote can make it run a program.
func git(ctx context.Context, dir string, out io.Writer, args ...string) error {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.hooksPath=/dev/null", "-c", "protocol.ext.allow=never"}, args...)...)
	cmd.Dir = dir
	for _, k := range []string{"PATH", "HOME", "SSH_AUTH_SOCK"} {
		if v := os.Getenv(k); v != "" {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	var errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = out, &errs
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("git %s: %s", args[0], strings.TrimSpace(errs.String()+" "+err.Error()))
	}
	return nil
}

// Add clones a repository. It fails if the trunk branch does not exist.
func (s *Store) Add(ctx context.Context, project int64, url, trunk string) error {
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return err
	}
	dir := s.path(project)
	if err := os.RemoveAll(dir); err != nil { // left by an attempt that did not finish
		return err
	}
	if err := git(ctx, s.Dir, io.Discard, "clone", "--quiet", "--bare", "--single-branch", "--branch", trunk, "--", url, dir); err != nil {
		os.RemoveAll(dir)
		return err
	}
	_, err := s.Refresh(ctx, project, url, trunk)
	return err
}

// Refresh fetches the trunk and returns its newest commit.
func (s *Store) Refresh(ctx context.Context, project int64, url, trunk string) (string, error) {
	dir, ref := s.path(project), "refs/heads/"+trunk
	if err := git(ctx, dir, io.Discard, "fetch", "--quiet", "--no-tags", "--", url, "+"+ref+":"+ref); err != nil {
		return "", err
	}
	var out bytes.Buffer
	if err := git(ctx, dir, &out, "rev-parse", "--verify", ref+"^{commit}"); err != nil {
		return "", err
	}
	head := strings.TrimSpace(out.String())
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.heads == nil {
		s.heads = map[int64]string{}
	}
	s.heads[project] = head
	return head, nil
}

// Head returns the newest commit that Refresh has seen, or "".
func (s *Store) Head(project int64) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.heads[project]
}

// Files writes a commit's files as a tar archive.
func (s *Store) Files(ctx context.Context, project int64, commit string, w io.Writer) error {
	return git(ctx, s.path(project), w, "archive", "--format=tar", commit)
}

// Has reports whether a commit holds this file or folder.
func (s *Store) Has(ctx context.Context, project int64, commit, path string) bool {
	path = strings.Trim(filepath.ToSlash(filepath.Clean(path)), "/")
	return path == "." || git(ctx, s.path(project), io.Discard, "cat-file", "-e", commit+":"+path) == nil
}
