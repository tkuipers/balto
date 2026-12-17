package gocode

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"
	"time"

	"balto/internal/box"
	"balto/internal/kind"
)

// Report is what go test said. Keys are "package/folder TestName".
type Report struct {
	Ran     map[string][]kind.Outcome
	Broken  map[string]string // packages that do not compile, with the reason
	Stopped bool              // the time limit was reached
}

func key(dir, test string) string { return dir + " " + test }

// Test runs go test in a container and reads its results.
func Test(ctx context.Context, c *box.Container, limit time.Duration, args ...string) (*Report, error) {
	module, err := c.Exec(ctx, time.Minute, 1000, "go", "list", "-m")
	if err != nil {
		return nil, err
	}
	if module.Exit != 0 {
		return nil, fmt.Errorf("go list: %s", module.Output)
	}
	r := &Report{Ran: map[string][]kind.Outcome{}, Broken: map[string]string{}}
	in, out := io.Pipe()
	read := make(chan struct{})
	go func() {
		defer close(read)
		r.read(in, strings.TrimSpace(module.Output))
		io.Copy(io.Discard, in)
	}()
	var errs strings.Builder
	cmd := append([]string{"go", "test", "-json", "-timeout", limit.String()}, args...)
	// go test stops itself at the limit. This is for when it does not.
	res, err := c.Stream(ctx, limit+2*time.Minute, out, &capped{&errs, 20_000}, cmd...)
	out.Close()
	<-read
	if err != nil {
		return nil, err
	}
	r.Stopped = r.Stopped || res.TimedOut
	if res.Exit != 0 && len(r.Ran) == 0 && len(r.Broken) == 0 && !r.Stopped {
		return nil, fmt.Errorf("go test: %s", tail(errs.String(), 2000))
	}
	return r, nil
}

type testEvent struct {
	Action      string
	Package     string
	ImportPath  string
	Test        string
	Output      string
	FailedBuild string
}

func (r *Report) read(in io.Reader, module string) {
	dir := func(pkg string) string {
		pkg, _, _ = strings.Cut(pkg, " ") // "pkg [pkg.test]"
		pkg = strings.TrimSuffix(strings.TrimSuffix(pkg, ".test"), "_test")
		if pkg == module {
			return "."
		}
		return strings.TrimPrefix(pkg, module+"/")
	}
	output, builds := map[string]*strings.Builder{}, map[string]*strings.Builder{}
	add := func(m map[string]*strings.Builder, k, text string) {
		if m[k] == nil {
			m[k] = &strings.Builder{}
		}
		if m[k].Len() < 100_000 {
			m[k].WriteString(text)
		}
	}
	s := bufio.NewReader(in)
	for {
		line, err := s.ReadBytes('\n')
		var e testEvent
		if json.Unmarshal(line, &e) == nil {
			top, _, _ := strings.Cut(e.Test, "/")
			k := key(dir(e.Package), top)
			switch e.Action {
			case "build-output":
				add(builds, e.ImportPath, e.Output)
			case "output":
				if strings.Contains(e.Output, "panic: test timed out") {
					r.Stopped = true
				}
				add(output, k, e.Output)
			case "pass", "fail", "skip":
				if e.Test == "" {
					if e.FailedBuild != "" {
						text := ""
						if b := builds[e.FailedBuild]; b != nil {
							text = b.String()
						}
						r.Broken[dir(e.Package)] = tail(text, 3000)
					}
					break
				}
				if e.Test != top {
					break // a part of a test; the whole says enough
				}
				o := kind.Outcome{}
				if b := output[k]; b != nil && e.Action == "fail" {
					o.Got = tail(b.String(), 3000)
				}
				if e.Action != "pass" {
					o.Failure = kind.Wrong
					if strings.Contains(o.Got, "panic: test timed out") {
						o.Failure = kind.Slow
					} else if strings.Contains(o.Got, "panic:") {
						o.Failure = kind.Crash
					}
				}
				if e.Action == "skip" {
					o.Got = "it was skipped"
				}
				r.Ran[k] = append(r.Ran[k], o)
				delete(output, k)
			}
		}
		if err != nil {
			return
		}
	}
}

// Of returns how one test went, repeats times. Runs that are missing count as
// failures: a test that says nothing has not passed.
func (r *Report) Of(dir, test string, repeats int) []kind.Outcome {
	out := slices.Clone(r.Ran[key(dir, test)])
	for len(out) < repeats {
		o := kind.Outcome{Failure: kind.Crash, Got: "it did not finish"}
		if text, ok := r.Broken[dir]; ok {
			o = kind.Outcome{Failure: kind.NoBuild, Got: text}
		} else if r.Stopped {
			o.Failure = kind.Slow
		}
		out = append(out, o)
	}
	return out[:repeats]
}

// Failed lists every test that failed, and every package that does not compile.
func (r *Report) Failed() map[string]string {
	f := map[string]string{}
	for k, runs := range r.Ran {
		for _, o := range runs {
			if o.Failure != "" && o.Got != "it was skipped" {
				f[k] = o.Got
			}
		}
	}
	for dir, text := range r.Broken {
		f[key(dir, "(does not compile)")] = text
	}
	return f
}

// TestCase is the body of a test.
type TestCase struct {
	File   string `json:"file"`
	Test   string `json:"test"`
	Source string `json:"source"`
	// Tests that were written together are compiled together, and apart from all
	// others, so that two authors may use the same names.
	Set int64 `json:"set"`
}

func parseTest(raw json.RawMessage) (t TestCase, err error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err = d.Decode(&t); err != nil {
		return
	}
	switch {
	case !strings.HasPrefix(t.Test, "Test") || strings.ContainsAny(t.Test, " /|^$()"):
		err = errors.New("a test is a Go function whose name starts with Test")
	case !strings.HasSuffix(t.File, "_test.go") || path.IsAbs(t.File) || path.Clean(t.File) != t.File || strings.HasPrefix(t.File, "../"):
		err = fmt.Errorf("%s is not a test file inside the project", t.File)
	case !strings.Contains(t.Source, "func "+t.Test+"("):
		err = fmt.Errorf("%s holds no %s", t.File, t.Test)
	}
	return
}

type capped struct {
	b    *strings.Builder
	left int
}

func (c *capped) Write(p []byte) (int, error) {
	k := min(c.left, len(p))
	c.b.Write(p[:k])
	c.left -= k
	return len(p), nil
}
