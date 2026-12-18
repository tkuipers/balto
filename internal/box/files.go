// Package box holds the places where agents work: folders they cannot leave, and
// containers without a network.
package box

import (
	"archive/tar"
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Folder is a job's files. Nothing done through it can reach outside, not even
// through a link, whatever a program in its container has put there.
type Folder struct {
	Dir  string
	root *os.Root
}

func OpenFolder(dir string) (*Folder, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	return &Folder{dir, root}, nil
}

func (f *Folder) Close() error { return f.root.Close() }

const maxUnpacked = 2 << 30

// Unpack fills the folder from a tar archive.
func (f *Folder) Unpack(r io.Reader) error {
	t := tar.NewReader(r)
	left := int64(maxUnpacked)
	for {
		h, err := t.Next()
		if errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
		name := path.Clean(h.Name)
		if h.Typeflag == tar.TypeXGlobalHeader || name == "." {
			continue
		}
		if err := f.root.MkdirAll(path.Dir(name), 0o755); err != nil {
			return err
		}
		switch h.Typeflag {
		case tar.TypeDir:
			err = f.root.MkdirAll(name, 0o755)
		case tar.TypeSymlink:
			err = f.root.Symlink(h.Linkname, name)
		case tar.TypeReg:
			if left -= h.Size; left < 0 {
				return errors.New("the files are too large")
			}
			var w *os.File
			if w, err = f.root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644|fs.FileMode(h.Mode&0o111)); err == nil {
				_, err = io.Copy(w, t)
				err = errors.Join(err, w.Close())
			}
		}
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
}

// clean turns a path from an agent into one inside the folder.
func clean(p string) string {
	p = path.Clean("/" + filepath.ToSlash(p))[1:]
	if p == "" {
		return "."
	}
	return p
}

// walk visits every file under a path, leaving out .git.
func (f *Folder) walk(under string, fn func(name string, size int64) error) error {
	return fs.WalkDir(f.root.FS(), clean(under), func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		return fn(p, info.Size())
	})
}

var errFull = errors.New("full")

// glob turns a pattern into a regular expression. ** crosses folders and * does
// not. A pattern without a slash matches the name of the file alone.
func glob(pattern string) (*regexp.Regexp, error) {
	if pattern == "" {
		return nil, nil
	}
	q := regexp.QuoteMeta(strings.TrimPrefix(pattern, "/"))
	q = strings.NewReplacer(`\*\*/`, "(.*/)?", `\*\*`, ".*", `\*`, "[^/]*", `\?`, "[^/]").Replace(q)
	if !strings.Contains(pattern, "/") {
		q = "(.*/)?" + q
	}
	return regexp.Compile("^" + q + "$")
}

// Matches reports whether a file's name fits a pattern, read as List reads it.
func Matches(pattern, name string) bool {
	re, err := glob(pattern)
	return err == nil && re != nil && re.MatchString(clean(name))
}

// List returns the files under a path, with their sizes.
func (f *Folder) List(under, pattern string) (string, error) {
	match, err := glob(pattern)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	n := 0
	err = f.walk(under, func(name string, size int64) error {
		if match != nil && !match.MatchString(name) {
			return nil
		}
		if n++; n > 1000 {
			return errFull
		}
		fmt.Fprintf(&b, "%s (%d bytes)\n", name, size)
		return nil
	})
	if errors.Is(err, errFull) {
		b.WriteString("... and more. Narrow it down with a path or a pattern.\n")
		err = nil
	}
	if b.Len() == 0 && err == nil {
		return "no files", nil
	}
	return b.String(), err
}

const maxRead = 60_000

// Read returns part of a file, with its lines numbered from 1.
func (f *Folder) Read(name string, from, lines int) (string, error) {
	r, err := f.root.Open(clean(name))
	if err != nil {
		return "", err
	}
	defer r.Close()
	if info, err := r.Stat(); err != nil {
		return "", err
	} else if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a file", name)
	}
	from = max(from, 1)
	if lines <= 0 {
		lines = 2000
	}
	var b strings.Builder
	s := bufio.NewReader(r)
	for n := 1; ; n++ {
		line, err := s.ReadString('\n')
		if n >= from && line != "" {
			if strings.ContainsRune(line, 0) {
				return "", fmt.Errorf("%s is not text", name)
			}
			if n >= from+lines || b.Len() > maxRead {
				fmt.Fprintf(&b, "... more from line %d\n", n)
				break
			}
			if len(line) > 2000 {
				line = line[:2000] + "...\n"
			}
			fmt.Fprintf(&b, "%d\t%s", n, line)
			if !strings.HasSuffix(line, "\n") {
				b.WriteByte('\n')
			}
		}
		if errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return "", err
		}
	}
	if b.Len() == 0 {
		return "nothing there", nil
	}
	return b.String(), nil
}

// Search finds the lines that match a regular expression.
func (f *Folder) Search(expr, under, pattern string) (string, error) {
	re, err := regexp.Compile(expr)
	if err != nil {
		return "", err
	}
	match, err := glob(pattern)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	n := 0
	err = f.walk(under, func(name string, size int64) error {
		if size > 2<<20 || (match != nil && !match.MatchString(name)) {
			return nil
		}
		data, err := f.root.ReadFile(name)
		if err != nil || bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data) {
			return nil // unreadable, or not text
		}
		for i, line := range strings.Split(string(data), "\n") {
			if !re.MatchString(line) {
				continue
			}
			if n++; n > 200 {
				return errFull
			}
			if len(line) > 300 {
				line = line[:300] + "..."
			}
			fmt.Fprintf(&b, "%s:%d: %s\n", name, i+1, line)
		}
		return nil
	})
	if errors.Is(err, errFull) {
		b.WriteString("... and more. Narrow it down.\n")
		err = nil
	}
	if b.Len() == 0 && err == nil {
		return "no matches", nil
	}
	return b.String(), err
}

// Exists reports whether there is a file or folder of this name.
func (f *Folder) Exists(name string) bool {
	_, err := f.root.Lstat(clean(name))
	return err == nil
}

// Write writes a whole file, and makes the folders it is in.
func (f *Folder) Write(name, body string) error {
	name = clean(name)
	if name == "." || name == ".git" || strings.HasPrefix(name, ".git/") {
		return fmt.Errorf("%s cannot be written", name)
	}
	if err := f.root.MkdirAll(path.Dir(name), 0o755); err != nil {
		return err
	}
	return f.root.WriteFile(name, []byte(body), 0o644)
}

// Edit replaces one piece of text in a file. The text must occur exactly once,
// unless all is set.
func (f *Folder) Edit(name, old, new string, all bool) error {
	name = clean(name)
	b, err := f.root.ReadFile(name)
	if err != nil {
		return err
	}
	if old == "" {
		return errors.New("say which text to replace")
	}
	switch n := strings.Count(string(b), old); {
	case n == 0:
		return fmt.Errorf("that text is not in %s; it must match exactly, spaces and all", name)
	case n > 1 && !all:
		return fmt.Errorf("that text is in %s %d times; include more around it, or replace all", name, n)
	}
	return f.Write(name, strings.ReplaceAll(string(b), old, new))
}

// Remove deletes a file.
func (f *Folder) Remove(name string) error { return f.root.Remove(clean(name)) }

// ReadAll returns a whole file.
func (f *Folder) ReadAll(name string) (string, error) {
	b, err := f.root.ReadFile(clean(name))
	return string(b), err
}
