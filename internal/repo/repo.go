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
	known map[int64]remote
}

type remote struct{ url, trunk, head string }

func (s *Store) path(project int64) string { return filepath.Join(s.Dir, fmt.Sprint(project)+".git") }

// git runs one command. The user's own Git settings and hooks play no part, and no
// remote can make it run a program.
func git(ctx context.Context, dir string, out io.Writer, args ...string) error {
	return run(ctx, dir, nil, nil, out, args...)
}

func run(ctx context.Context, dir string, env []string, in io.Reader, out io.Writer, args ...string) error {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.hooksPath=/dev/null", "-c", "protocol.ext.allow=never"}, args...)...)
	cmd.Dir, cmd.Stdin, cmd.Env = dir, in, env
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
	if s.known == nil {
		s.known = map[int64]remote{}
	}
	s.known[project] = remote{url, trunk, head}
	return head, nil
}

// Head returns the newest commit that Refresh has seen, or "".
func (s *Store) Head(project int64) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.known[project].head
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

// Exists reports whether the tree of a commit has an entry (file, folder, link or
// submodule) at exactly this path, compared byte for byte and case-sensitively;
// the path is not cleaned first. err is set when the commit does not exist or a
// Git call fails.
func (s *Store) Exists(ctx context.Context, project int64, commit, path string) (bool, error) {
	dir := s.path(project)
	if err := git(ctx, dir, io.Discard, "rev-parse", "--verify", "--quiet", commit+"^{commit}"); err != nil {
		return false, fmt.Errorf("commit %q is not in the repository: %w", commit, err)
	}
	var out bytes.Buffer
	if err := git(ctx, dir, &out, "ls-tree", "-r", "-t", "-z", "--name-only", "--full-tree", commit); err != nil {
		return false, err
	}
	for _, name := range strings.Split(out.String(), "\x00") {
		if name != "" && name == path {
			return true, nil
		}
	}
	return false, nil
}

// ID returns the object that a path names in a commit, or "" if there is none.
func (s *Store) ID(ctx context.Context, project int64, commit, path string) string {
	var out strings.Builder
	path = strings.Trim(filepath.ToSlash(filepath.Clean(path)), "/")
	if git(ctx, s.path(project), &out, "rev-parse", "--verify", "--quiet", commit+":"+path) != nil {
		return ""
	}
	return strings.TrimSpace(out.String())
}

// Again fetches a project's trunk once more.
func (s *Store) Again(ctx context.Context, project int64) (string, error) {
	s.mu.Lock()
	r, ok := s.known[project]
	s.mu.Unlock()
	if !ok {
		return "", fmt.Errorf("project %d has no repository", project)
	}
	return s.Refresh(ctx, project, r.url, r.trunk)
}

// ErrConflict means that a patch does not fit the files it was applied to.
type ErrConflict struct{ Detail string }

func (e *ErrConflict) Error() string { return "the patch does not apply: " + e.Detail }

// Apply applies patches to a commit, one after the other, without touching any
// working files, and returns the resulting tree. Where the files have changed since
// a patch was made, it merges if it can.
func (s *Store) Apply(ctx context.Context, project int64, base string, patches ...string) (tree string, err error) {
	tmp, err := os.MkdirTemp("", "balto-index-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	dir, env := s.path(project), []string{"GIT_INDEX_FILE=" + filepath.Join(tmp, "index")}
	if err := run(ctx, dir, env, nil, io.Discard, "read-tree", base+"^{tree}"); err != nil {
		return "", err
	}
	for _, p := range patches {
		if strings.TrimSpace(p) == "" {
			continue
		}
		if err := run(ctx, dir, env, strings.NewReader(p), io.Discard, "apply", "--cached", "--3way", "--whitespace=nowarn"); err != nil {
			return "", &ErrConflict{err.Error()}
		}
	}
	var unmerged, out bytes.Buffer
	if err := run(ctx, dir, env, nil, &unmerged, "ls-files", "--unmerged"); err != nil {
		return "", err
	}
	if unmerged.Len() > 0 {
		return "", &ErrConflict{"it changes the same lines as the trunk"}
	}
	err = run(ctx, dir, env, nil, &out, "write-tree")
	return strings.TrimSpace(out.String()), err
}

// WithFiles adds files to a tree.
func (s *Store) WithFiles(ctx context.Context, project int64, tree string, files map[string]string) (string, error) {
	if len(files) == 0 {
		return tree, nil
	}
	tmp, err := os.MkdirTemp("", "balto-index-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	dir, env := s.path(project), []string{"GIT_INDEX_FILE=" + filepath.Join(tmp, "index")}
	if err := run(ctx, dir, env, nil, io.Discard, "read-tree", tree); err != nil {
		return "", err
	}
	for name, body := range files {
		var blob bytes.Buffer
		if err := run(ctx, dir, env, strings.NewReader(body), &blob, "hash-object", "-w", "--stdin"); err != nil {
			return "", err
		}
		if err := run(ctx, dir, env, nil, io.Discard, "update-index", "--add", "--cacheinfo", "100644,"+strings.TrimSpace(blob.String())+","+name); err != nil {
			return "", err
		}
	}
	var out bytes.Buffer
	err = run(ctx, dir, env, nil, &out, "write-tree")
	return strings.TrimSpace(out.String()), err
}

// Diff returns the patch that turns one tree into another.
func (s *Store) Diff(ctx context.Context, project int64, from, to string) (string, error) {
	var out bytes.Buffer
	err := git(ctx, s.path(project), &out, "diff", "--binary", "--no-color", "--no-ext-diff", "--no-textconv", from, to)
	return out.String(), err
}

// Commit makes a commit that nothing points to yet. It is never signed.
func (s *Store) Commit(ctx context.Context, project int64, tree, parent, message string) (string, error) {
	var out bytes.Buffer
	env := []string{"GIT_AUTHOR_NAME=Balto", "GIT_AUTHOR_EMAIL=balto@localhost", "GIT_COMMITTER_NAME=Balto", "GIT_COMMITTER_EMAIL=balto@localhost"}
	err := run(ctx, s.path(project), env, strings.NewReader(message), &out, "commit-tree", "--no-gpg-sign", tree, "-p", parent)
	return strings.TrimSpace(out.String()), err
}

// Push puts a commit on the trunk. moved means that the trunk has commits that
// this one does not build on. Nothing is ever overwritten.
func (s *Store) Push(ctx context.Context, project int64, commit string) (moved bool, err error) {
	s.mu.Lock()
	r := s.known[project]
	s.mu.Unlock()
	err = git(ctx, s.path(project), io.Discard, "push", "--quiet", "--", r.url, commit+":refs/heads/"+r.trunk)
	if err != nil && (strings.Contains(err.Error(), "non-fast-forward") || strings.Contains(err.Error(), "fetch first")) {
		return true, nil
	}
	return false, err
}

// Ancestor reports whether one commit is the other, or comes before it.
func (s *Store) Ancestor(ctx context.Context, project int64, older, newer string) bool {
	return git(ctx, s.path(project), io.Discard, "merge-base", "--is-ancestor", older, newer) == nil
}

// Changed lists the files that differ between two commits.
func (s *Store) Changed(ctx context.Context, project int64, from, to string) ([]string, error) {
	var out bytes.Buffer
	if err := git(ctx, s.path(project), &out, "diff", "--name-only", "--no-renames", "-z", from, to); err != nil {
		return nil, err
	}
	var files []string
	for _, f := range strings.Split(out.String(), "\x00") {
		if f != "" {
			files = append(files, f)
		}
	}
	return files, nil
}

// On reports whether a commit is on the trunk, as last fetched.
func (s *Store) On(ctx context.Context, project int64, commit string) bool {
	head := s.Head(project)
	return head != "" && git(ctx, s.path(project), io.Discard, "merge-base", "--is-ancestor", commit, head) == nil
}

// Welcome lets pushes update the files of a repository that the user works in, as
// long as it has no uncommitted changes. Without this, Git refuses them.
func Welcome(ctx context.Context, url string) error {
	if strings.Contains(url, "://") || strings.Contains(url, "@") {
		return nil
	}
	var bare bytes.Buffer
	if err := git(ctx, url, &bare, "rev-parse", "--is-bare-repository"); err != nil || strings.TrimSpace(bare.String()) == "true" {
		return err
	}
	return git(ctx, url, io.Discard, "config", "receive.denyCurrentBranch", "updateInstead")
}
