package bench

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"balto/internal/box"
	"balto/internal/client"
	"balto/internal/code"
	"balto/internal/engine"
	"balto/internal/kind"
	m "balto/internal/machine"
	"balto/internal/repo"
	"balto/internal/server"
	"balto/internal/store"
	"balto/internal/testkit"
	"balto/internal/worker"
)

type object = map[string]any

// thorough skips a test that starts many containers, unless the slow tests were
// asked for. One of them takes a minute or more, and they slow each other down.
func thorough(t *testing.T) {
	if !testkit.Thorough() {
		t.Skip("slow; set BALTO_THOROUGH to run it")
	}
}

func TestMain(t *testing.M) {
	engine.FirstDelay = 10 * time.Millisecond
	os.Exit(t.Run())
}

// lang is what a practice repository looks like in one language, and how a
// scripted agent works in it.
type lang struct {
	files       map[string]string                  // the project, as the user has it
	recipe      object                             // what a setup agent finds out
	impl        string                             // the file with the feature in it
	empty, good string                             // that file with the feature empty, and built
	tests       func(name string) string           // the file for a test
	name        func(s string) string              // a test's name
	test        func(name, in, want string) string // a file with one test of the feature
	breaks      [2][2]string                       // a change to the good file that breaks each requirement
}

var goLang = lang{
	files: map[string]string{
		"go.mod":        "module example.com/greet\n\ngo 1.26\n",
		"greet.go":      "// Package greet says hello.\npackage greet\n\n// Hello greets somebody.\nfunc Hello(name string) string { return \"Hello, \" + name }\n",
		"greet_test.go": "package greet\n\nimport \"testing\"\n\nfunc TestHello(t *testing.T) {\n\tif got := Hello(\"Ann\"); got != \"Hello, Ann\" {\n\t\tt.Fatal(got)\n\t}\n}\n",
	},
	recipe: object{
		// The build cache is warmed in the image, so that little is compiled twice.
		"dockerfile": `FROM golang:1.26
ENV GOTOOLCHAIN=local GOFLAGS=-mod=mod GOPROXY=off GOCACHE=/cache
WORKDIR /warm
COPY go.mod ./
RUN printf 'package w\nimport "strings"\nimport "testing"\nfunc TestW(t *testing.T) { _ = strings.ToUpper("") }\n' > w_test.go && go vet . && go test . ; chmod -R a+rwX /cache
WORKDIR /work
`,
		"inputs":   []string{"go.mod"},
		"caches":   []string{"/cache"},
		"check":    "out=$(gofmt -l .); [ -z \"$out\" ] || { echo \"not formatted with gofmt: $out\"; exit 1; }; go vet ./...",
		"test_one": "go test -count=1 -v -run ^{name}$ ./{dir} > /tmp/out 2>&1; s=$?; cat /tmp/out; [ $s = 0 ] && grep -q -- \"--- PASS: \"{name} /tmp/out",
		"test_all": "go test -count=1 ./...",
		"tests":    []string{"*_test.go"},
		"minutes":  5,
		"canary": object{"file": "canary_test.go", "source": "package greet\n\nimport \"testing\"\n\nfunc TestCanaryPasses(t *testing.T) {}\n\nfunc TestCanaryFails(t *testing.T) { t.Fatal(\"it fails\") }\n",
			"pass": "TestCanaryPasses", "fail": "TestCanaryFails"},
	},
	impl:  "shout.go",
	empty: "package greet\n\n// Shout greets somebody in capitals. Without a name it returns HELLO!\nfunc Shout(name string) string { return \"\" }\n",
	good:  "package greet\n\nimport \"strings\"\n\n// Shout greets somebody in capitals. Without a name it returns HELLO!\nfunc Shout(name string) string {\n\tif name == \"\" {\n\t\treturn \"HELLO!\"\n\t}\n\treturn strings.ToUpper(Hello(name)) + \"!\"\n}\n",
	tests: func(name string) string { return name + "_test.go" },
	name:  func(s string) string { return "Test" + s },
	test: func(name, in, want string) string {
		return fmt.Sprintf("package greet\n\nimport \"testing\"\n\nfunc %s(t *testing.T) {\n\tif got := Shout(%q); got != %q {\n\t\tt.Fatalf(\"got %%q\", got)\n\t}\n}\n", name, in, want)
	},
	breaks: [2][2]string{{"strings.ToUpper(Hello(name))", "strings.ToUpper(Hello(name)+\" \")"}, {"\"HELLO!\"", "\"HELLO, !\""}},
}

// shLang is a project in shell, with its own small test runner.
var shLang = lang{
	files: map[string]string{
		"greet.sh": "hello() { echo \"Hello, $1\"; }\n",
		"deps.txt": "nothing yet\n",
		"tests/run.sh": `# sh tests/run.sh [FILE NAME] runs one test, or every test.
for f in ./*.sh; do . "$f"; done
one() { ( . "./$1" && type "$2" >/dev/null 2>&1 && "$2" ) || { echo "FAIL: $2 in $1"; return 1; }; }
if [ $# -eq 2 ]; then one "$1" "$2"; exit; fi
status=0
for f in tests/*_test.sh; do
	for t in $(sed -n 's/^\(test_[a-z0-9_]*\)().*/\1/p' "$f"); do one "$f" "$t" || status=1; done
done
exit $status
`,
		"tests/greet_test.sh": "test_hello() { [ \"$(hello Ann)\" = \"Hello, Ann\" ]; }\n",
	},
	recipe: object{
		"dockerfile": "FROM busybox:1.37\nCOPY deps.txt /deps.txt\n",
		"inputs":     []string{"deps.txt"},
		"check":      "for f in $(find . -name '*.sh'); do sh -n \"$f\" || exit 1; done",
		"test_one":   "sh tests/run.sh {file} {name}",
		"test_all":   "sh tests/run.sh",
		"tests":      []string{"tests/*_test.sh"},
		"minutes":    2,
		"canary": object{"file": "tests/canary_test.sh", "source": "test_canary_passes() { true; }\ntest_canary_fails() { false; }\n",
			"pass": "test_canary_passes", "fail": "test_canary_fails"},
	},
	impl:  "shout.sh",
	empty: "# shout greets somebody in capitals. Without a name it says HELLO!\nshout() { :; }\n",
	good:  "# shout greets somebody in capitals. Without a name it says HELLO!\nshout() {\n\tif [ -z \"$1\" ]; then echo \"HELLO!\"; return; fi\n\techo \"$(hello \"$1\" | tr a-z A-Z)!\"\n}\n",
	tests: func(name string) string { return "tests/" + name + "_test.sh" },
	name:  func(s string) string { return "test_" + strings.ToLower(s) },
	test: func(name, in, want string) string {
		return fmt.Sprintf("%s() {\n\tgot=$(shout %q)\n\t[ \"$got\" = %q ] || { echo \"got $got\"; return 1; }\n}\n", name, in, want)
	},
	breaks: [2][2]string{{"tr a-z A-Z)!", "tr a-z A-Z) !"}, {"echo \"HELLO!\"", "echo \"HELLO\""}},
}

// practice is a small repository, as the user would have it.
type practice struct {
	*testing.T
	dir string
	lang
}

func newPractice(t *testing.T, l lang) *practice {
	testkit.NeedsDocker(t)
	p := &practice{t, t.TempDir(), l}
	for name, body := range l.files {
		p.write(name, body)
	}
	p.git("init", "-q", "-b", "main")
	p.commit("first")
	return p
}

func (p *practice) write(name, body string) {
	p.Helper()
	os.MkdirAll(filepath.Dir(filepath.Join(p.dir, name)), 0o755)
	if err := os.WriteFile(filepath.Join(p.dir, name), []byte(body), 0o644); err != nil {
		p.Fatal(err)
	}
}

func (p *practice) read(name string) string {
	b, _ := os.ReadFile(filepath.Join(p.dir, name))
	return string(b)
}

func (p *practice) git(args ...string) string {
	p.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = p.dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=User", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=User", "GIT_COMMITTER_EMAIL=t@t")
	out, err := cmd.CombinedOutput()
	if err != nil {
		p.Fatalf("git %v: %s", args, out)
	}
	return strings.TrimSpace(string(out))
}

func (p *practice) commit(message string) {
	p.Helper()
	p.git("add", "-A")
	p.git("commit", "-qm", message)
}

// script is an agent that follows a program instead of a model. do may take over
// any job; it returns false to have it done properly.
type script struct {
	t     *testing.T
	dir   string
	owner string
	lang  lang
	do    func(c *caller, j server.Job) bool
	mu    sync.Mutex
	jobs  []string
}

func (s *script) Can() []server.Can { return []server.Can{{Kind: "code"}} }

func (s *script) Run(ctx context.Context, j server.Job, env worker.Env) (used server.Used, err error) {
	s.mu.Lock()
	s.jobs = append(s.jobs, fmt.Sprintf("%s#%d", j.Duty, j.Try))
	s.mu.Unlock()
	dir := filepath.Join(s.dir, fmt.Sprint(j.Attempt))
	b, err := Open(ctx, dir, s.owner, j, env)
	if err != nil {
		if ctx.Err() == nil {
			s.t.Errorf("%s: %v", j.Duty, err)
		}
		return used, err
	}
	defer b.Close()
	c := &caller{s.t, ctx, b, s.lang}
	if s.do == nil || j.Duty == m.Vet || !s.do(c, j) { // the practice repositories are safe
		c.properly(j)
	}
	return used, ctx.Err()
}

type caller struct {
	t   *testing.T
	ctx context.Context
	*Bench
	lang
}

func (c *caller) try(tool string, args any) (string, bool) {
	b, _ := json.Marshal(args)
	text, bad := c.Call(c.ctx, tool, b)
	return text, !bad
}

func (c *caller) ok(tool string, args any) string {
	text, ok := c.try(tool, args)
	if !ok && c.ctx.Err() == nil && !strings.Contains(text, "this job is over") {
		c.t.Errorf("%s was refused: %s", tool, text)
	}
	return text
}

func (c *caller) no(tool string, args any, want string) {
	if text, ok := c.try(tool, args); ok || !strings.Contains(text, want) {
		c.t.Errorf("%s should be refused with %q: %s", tool, want, text)
	}
}

func (c *caller) write(name, body string) { c.ok("write_file", object{"path": name, "body": body}) }

// shout writes a test of the feature, in a file of its own.
func (c *caller) shout(file, name, in, want string) (string, string) {
	f, n := c.tests(file), c.name(name)
	c.write(f, c.test(n, in, want))
	return f, n
}

var spec = server.Spec{Title: "Shout a greeting", Requirements: []server.Requirement{
	{Text: "shout of a name gives the greeting in capitals with an exclamation mark, such as HELLO, ANN!"},
	{Text: "shout of an empty name gives HELLO!"},
	{Text: "The code is easy to read", Judged: true},
}}

func (c *caller) properly(j server.Job) {
	c.ok("get_piece", object{})
	pass := object{"pass": true}
	switch j.Duty {
	case m.Vet:
		if v := c.ok("list_files", object{}); !strings.Contains(v, "greet") {
			c.t.Errorf("the check of the code does not see the project: %s", v)
		}
		c.ok("submit_concerns", object{"concerns": []object{}})
	case m.Setup:
		c.ok("submit_recipe", object{"recipe": c.lang.recipe})
	case m.Design:
		c.write(c.impl, c.empty)
		c.ok("submit_plan", object{"interface": "shout, in " + c.impl, "approach": "use hello", "constraints": "leave hello alone"})
	case m.PlanReview:
		c.ok("submit_plan_review", pass)
	case m.Tests:
		f1, n1 := c.shout("shout", "Shout", "Ann", "HELLO, ANN!")
		f2, n2 := c.shout("shout_hidden", "ShoutEmpty", "", "HELLO!")
		c.ok("submit_tests", object{"tests": []object{{"requirement": 1, "kind": "example", "file": f1, "test": n1}}})
		c.ok("submit_tests", object{"tests": []object{{"requirement": 2, "kind": "hidden", "file": f2, "test": n2}}, "done": true})
	case m.CheckTests:
		c.ok("submit_test_check", object{"set_aside": []object{}})
	case m.Build:
		c.write(c.impl, c.good)
		c.ok("submit_result", object{})
	case m.WrongAnswers:
		c.breakIt(1, c.breaks[0], "Ann", "HELLO, ANN!")
		c.breakIt(2, c.breaks[1], "", "HELLO!")
		c.ok("submit_wrong_answers", object{})
	case m.Ruling:
		var rulings []object
		for _, t := range c.view.Tests {
			rulings = append(rulings, object{"test": t.ID, "fault": "impl", "quote": "gives HELLO!", "reason": "the spec says so"})
		}
		c.ok("submit_ruling", object{"rulings": rulings})
	case m.Audit:
		// The same names as QA's tests, which must not get in each other's way.
		f1, n1 := c.shout("shout", "Shout", "Bob", "HELLO, BOB!")
		f2, n2 := c.shout("more", "ShoutEmpty", "", "HELLO!")
		var mine struct{ Tests []int64 }
		json.Unmarshal([]byte(c.ok("submit_tests", object{"tests": []object{{"requirement": 1, "file": f1, "test": n1}, {"requirement": 2, "file": f2, "test": n2}}})), &mine)
		v := c.solution()
		var closes []object
		for _, o := range v.Objections {
			closes = append(closes, object{"objection": o.ID, "evidence": "read it again"})
		}
		if len(mine.Tests) == 2 {
			c.ok("submit_verdict", object{"pass": true, "closes": closes, "evidence": []object{{"requirement": 1, "tests": mine.Tests[:1]},
				{"requirement": 2, "tests": mine.Tests[1:]}, {"requirement": 3, "judgement": "it is short"}}})
		}
	case m.Judge, m.CheckDescription:
		c.ok("submit_verdict", object{"pass": true, "reason": "it is short"})
	case m.Describe:
		c.ok("submit_description", object{"summary": "Greets in capitals.", "body": "shout returns a greeting in capitals."})
	}
}

// solution waits until the auditor's own tests have been run.
func (c *caller) solution() (v server.SolutionView) {
	for c.ctx.Err() == nil {
		text := c.ok("get_solution", object{})
		v = server.SolutionView{}
		var raw struct {
			Running    bool               `json:"own_tests_running"`
			OwnTests   []server.OwnTest   `json:"own_tests"`
			Objections []server.Objection `json:"open_objections"`
		}
		json.Unmarshal([]byte(text), &raw)
		if v.OwnTests, v.Objections = raw.OwnTests, raw.Objections; !raw.Running {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	return
}

func (c *caller) breakIt(requirement int, change [2]string, in, want string) {
	f, n := c.shout("proof", "Proof", in, want)
	c.ok("edit_file", object{"path": c.impl, "old": change[0], "new": change[1]})
	c.ok("submit_break", object{"requirement": requirement, "why": "it is wrong", "proof_file": f, "proof_test": n})
}

// shop is a server with one worker, working on a practice repository.
type shop struct {
	*practice
	now   atomic.Pointer[server.Server]
	agent *script
	piece int64
}

func open(t *testing.T, l lang, do func(c *caller, j server.Job) bool) *shop {
	return openCrashing(t, l, do, nil)
}

// openCrashing opens a shop whose server crashes where hook says so, and starts again.
func openCrashing(t *testing.T, l lang, do func(c *caller, j server.Job) bool, hook func(stage, name string) error) *shop {
	ctx := context.Background()
	p := newPractice(t, l)
	// The first stays open, so that the database in memory outlives every server.
	url := testkit.DB(t).Path()
	owner := "bench-test-" + strings.ToLower(filepath.Base(p.dir)) + strings.ReplaceAll(t.Name(), "/", "-")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	h := &shop{practice: p, agent: &script{t: t, dir: t.TempDir(), owner: owner, lang: l, do: do}}
	repoDir, testDir := filepath.Join(t.TempDir(), "repos"), filepath.Join(t.TempDir(), "testing")
	again := make(chan struct{}, 1)
	begin := func() (stop func()) {
		db, err := store.Open(url)
		must(err)
		for err = db.BecomeServer(ctx); errors.Is(err, store.ErrAnotherServer); err = db.BecomeServer(ctx) {
			time.Sleep(time.Millisecond)
		}
		must(err)
		if hook != nil {
			db.Hook = func(stage, name string) error {
				err := hook(stage, name)
				if err != nil {
					again <- struct{}{}
				}
				return err
			}
		}
		repos := &repo.Store{Dir: repoDir}
		s := server.New(db, server.Config{Repos: repos, Retry: 300 * time.Millisecond, RunLease: time.Hour, LandingRepeats: 2,
			Kinds: map[string]kind.Kind{"code": &code.Kind{Repos: repos, Owner: owner, Dir: testDir}}})
		must(s.Recover(ctx))
		must(s.Fetch(ctx))
		h.now.Store(s)
		run, cancel := context.WithCancel(ctx)
		var wg sync.WaitGroup
		wg.Go(func() { s.Loop(run, 50*time.Millisecond, 20*time.Millisecond) })
		return func() { cancel(); wg.Wait(); db.Close() }
	}
	stop := begin()
	s := h.now.Load()
	_, err := s.AddProject(ctx, server.ProjectRequest{Name: "greet", Repo: p.dir})
	must(err)
	token, err := s.AddWorker(ctx, "w")
	must(err)
	_, h.piece, err = s.StartRun(ctx, "greet", spec)
	must(err)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.now.Load().WorkerHandler().ServeHTTP(w, r) }))
	run, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-run.Done():
				stop()
				return
			case <-again:
				stop()
				stop = begin()
			}
		}
	})
	w := &worker.Worker{Client: &client.Client{Base: ts.URL, Token: token, HTTP: ts.Client()}, Adapter: h.agent, Slots: 4, Poll: 20 * time.Millisecond,
		Models: []m.Model{{Name: "big", Family: "x", Strength: m.Strong}, {Name: "small", Family: "x", Strength: m.Cheap}}}
	done := make(chan struct{})
	go func() { w.Run(run); close(done) }()
	t.Cleanup(func() {
		cancel()
		<-done
		wg.Wait()
		ts.Close()
		box.Clean(ctx, owner)
	})
	return h
}

// waitFor polls until ok says so, or fails after a while.
func (h *shop) waitFor(what string, ok func() bool) {
	h.Helper()
	for end := time.Now().Add(6 * time.Minute); !ok(); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(end) {
			d, _ := h.now.Load().Piece(context.Background(), h.piece)
			h.Fatalf("%s did not happen: %s %s", what, d.State, history(d))
		}
	}
}

func (h *shop) wait(states ...m.State) server.PieceDetail {
	h.Helper()
	var d server.PieceDetail
	h.waitFor("reaching "+fmt.Sprint(states), func() bool {
		var err error
		if d, err = h.now.Load().Piece(context.Background(), h.piece); errors.Is(err, store.ErrCrashed) {
			return false
		} else if err != nil {
			h.Fatal(err)
		}
		return slices.Contains(append(states, m.Stuck), d.State)
	})
	return d
}

func (h *shop) needs() []server.Need {
	n, err := h.now.Load().Needs(context.Background())
	if err != nil && !errors.Is(err, store.ErrCrashed) {
		h.Fatal(err)
	}
	return n
}

func history(d server.PieceDetail) string {
	var b strings.Builder
	for _, t := range d.History {
		fmt.Fprintf(&b, "%s", t.Event)
		if t.Charged != "" || t.Event == string(m.LandingFailed) {
			fmt.Fprintf(&b, "(%s: %s)", t.Charged, t.Reason)
		}
		b.WriteString(" ")
	}
	return b.String()
}

// Practice repositories in two languages go the whole way: an agent works out
// how each is built and tested, and the work lands.
func TestAllTheWay(t *testing.T) {
	t.Parallel()
	for name, l := range map[string]lang{"go": goLang, "shell": shLang} {
		t.Run(name, func(t *testing.T) {
			thorough(t)
			t.Parallel()
			h := open(t, l, nil)
			d := h.wait(m.Accepted)
			if d.State != m.Accepted || len(d.Failed) != 0 {
				t.Fatalf("%s %v %s", d.State, d.Failed, history(d))
			}
			// The user's own folder has the work and the example test, and nothing that was hidden.
			if h.read(l.impl) != l.good || !strings.Contains(h.read(l.tests("shout")), "HELLO, ANN!") || h.read(l.tests("shout_hidden")) != "" || h.read(l.tests("more")) != "" {
				t.Fatal(h.git("ls-files"))
			}
			if h.git("status", "--porcelain") != "" || h.git("rev-parse", "HEAD") != d.Commit {
				t.Fatalf("%q %s %s", h.git("status", "--porcelain"), h.git("rev-parse", "HEAD"), d.Commit)
			}
			if log := h.git("log", "-1", "--format=%an|%s|%G?|%b"); log != "Balto|Shout a greeting|N|Piece 2 of run 1." {
				t.Fatal(log)
			}
			if len(d.After) != 1 || d.After[0] != 1 || setups(h.agent) != 1 {
				t.Fatalf("the work did not wait for the setup: %v %v", d.After, h.agent.jobs)
			}
		})
	}
}

// Everybody makes mistakes, and the user keeps working in the same repository.
func TestGoingWrong(t *testing.T) {
	thorough(t)
	t.Parallel()
	var h *shop
	moved := sync.OnceFunc(func() { // in the middle of it all, the user commits something
		h.practice.write("notes.txt", "mine\n")
		h.commit("notes")
	})
	ready := make(chan struct{})
	l := goLang
	h = open(t, l, func(c *caller, j server.Job) bool {
		<-ready
		switch {
		case j.Duty == m.Setup && j.Try == 1:
			bad := object{}
			for k, v := range l.recipe {
				bad[k] = v
			}
			bad["test_one"] = "go test -count=1 -run ^{name}$ ./{dir}" // a test with a wrong name passes
			c.no("submit_recipe", object{"recipe": bad}, "does not exist")
			bad["inputs"] = []string{"go.sum"}
			c.no("submit_recipe", object{"recipe": bad}, "not a file in the project")
		case j.Duty == m.Design:
			c.no("submit_plan", object{"interface": "", "approach": ""}, "needs an interface")
			c.write("shout.go", "package greet\n\nfunc Shout(name string) string { return 1 }\n")
			c.no("submit_plan", object{"interface": "i", "approach": "a"}, "the check fails")
			c.write("go.mod", "module other\n")
			c.no("submit_plan", object{"interface": "i", "approach": "a"}, "go.mod cannot be changed")
			c.write("go.mod", l.files["go.mod"])
		case j.Duty == m.Tests && j.Try == 1:
			c.no("write_file", object{"path": "greet.go", "body": "x"}, "you write tests")
			c.no("write_file", object{"path": "canary_test.go", "body": "x"}, "a test of its own")
			c.no("edit_file", object{"path": "greet_test.go", "old": "Ann", "new": "Bob"}, "already part of the project")
			c.write("a_test.go", "package greet\n\nimport \"testing\"\n\nfunc TestOld(t *testing.T) {\n\tif Hello(\"x\") == \"\" {\n\t\tt.Fatal()\n\t}\n}\n")
			old := object{"requirement": 1, "kind": "hidden", "file": "a_test.go", "test": "TestOld"}
			c.no("submit_tests", object{"tests": []object{old}}, "already passes")
			c.write("b_test.go", "package greet\n\nimport \"testing\"\n\nfunc TestNew(t *testing.T) { Whisper() }\n")
			c.no("submit_tests", object{"tests": []object{{"requirement": 1, "kind": "hidden", "file": "b_test.go", "test": "TestNew"}}}, "Whisper")
			c.ok("remove_file", object{"path": "b_test.go"})
			// Weak: nothing here notices when the empty name goes wrong.
			c.write("weak_test.go", "package greet\n\nimport \"testing\"\n\nfunc TestWeak(t *testing.T) {\n\tif Shout(\"\") == \"\" {\n\t\tt.Fatal(\"nothing\")\n\t}\n}\n")
			c.shout("shout", "Shout", "Ann", "HELLO, ANN!")
			old["stays_true"] = true
			c.ok("submit_tests", object{"done": true, "tests": []object{old, {"requirement": 1, "kind": "example", "file": "shout_test.go", "test": "TestShout"},
				{"requirement": 2, "kind": "hidden", "file": "weak_test.go", "test": "TestWeak"}}})
			return true
		case j.Duty == m.Build && j.Try == 1:
			if text := c.ok("get_piece", object{}); strings.Contains(text, "TestWeak") || strings.Contains(text, "a_test.go") {
				c.t.Error("impl can see a hidden test")
			}
			c.no("submit_result", object{}, "not built anything")
			return true // and gives up
		case j.Duty == m.Build && j.Try == 2: // it breaks what worked before, which only landing finds out
			c.write("shout.go", l.good)
			c.ok("edit_file", object{"path": "greet_test.go", "old": "Hello, Ann", "new": "Hello Ann"})
			c.ok("submit_result", object{})
			return true
		case j.Duty == m.Build && j.Try == 3:
			if text := c.ok("get_piece", object{}); !strings.Contains(text, "TestHello") {
				c.t.Errorf("impl was not told what it broke: %s", text)
			}
			c.write("shout.go", strings.Replace(l.good, "\tif", "    if", 1))
			c.no("submit_result", object{}, "gofmt")
		case j.Duty == m.WrongAnswers && j.Try == 1:
			f, n := c.shout("proof", "Proof", "", "HELLO!")
			proof := object{"requirement": 2, "why": "w", "proof_file": f, "proof_test": n}
			c.no("submit_break", proof, "have not changed anything")
			c.ok("edit_file", object{"path": "shout.go", "old": "// Shout greets", "new": "// Shout welcomes"})
			c.no("submit_break", proof, "does not show that anything is broken")
			c.ok("edit_file", object{"path": "shout.go", "old": "// Shout welcomes", "new": "// Shout greets"})
			c.no("submit_wrong_answers", object{}, "nothing to hand in")
		case j.Duty == m.Describe:
			moved()
		}
		return false
	})
	close(ready)
	d := h.wait(m.Accepted)
	if d.State != m.Accepted {
		t.Fatalf("%s: %s", d.State, history(d))
	}
	if d.Failed[m.QA] != 1 || d.Failed[m.Impl] != 2 || !strings.Contains(history(d), "requirement 2 is broken") || !strings.Contains(history(d), "TestHello") {
		t.Fatalf("%v %s", d.Failed, history(d))
	}
	if h.read("notes.txt") != "mine\n" || h.read("shout.go") != l.good || h.git("log", "--format=%s") != "Shout a greeting\nnotes\nfirst" {
		t.Fatalf("the user's commit did not survive: %s", h.git("log", "--format=%s"))
	}
}

// Work that no longer fits goes back to the builder, and never over what the user has not committed.
func TestLandingWaitsForUser(t *testing.T) {
	thorough(t)
	t.Parallel()
	var h *shop
	l := shLang
	ready := make(chan struct{})
	meddle := sync.OnceFunc(func() {
		h.practice.write("shout.sh", "# whisper is the user's.\nwhisper() { :; }\n")
		h.commit("the same file")
	})
	dirty := sync.OnceFunc(func() { h.practice.write("greet.sh", h.read("greet.sh")+"\n# not committed\n") })
	h = open(t, l, func(c *caller, j server.Job) bool {
		<-ready
		if j.Duty == m.Describe && j.Try == 1 {
			meddle()
		}
		if j.Duty == m.Design && j.Try == 2 {
			c.write("loud.sh", l.empty)
			c.ok("submit_plan", object{"interface": "shout, in loud.sh", "approach": "a"})
			return true
		}
		if j.Duty == m.Build && h.read("shout.sh") != "" {
			c.write("loud.sh", l.good)
			c.ok("submit_result", object{})
			return true
		}
		if j.Duty == m.WrongAnswers && h.read("shout.sh") != "" {
			c.impl = "loud.sh"
			c.breakIt(1, l.breaks[0], "Ann", "HELLO, ANN!")
			c.breakIt(2, l.breaks[1], "", "HELLO!")
			c.ok("submit_wrong_answers", object{})
			return true
		}
		if j.Duty == m.Describe && j.Try == 2 {
			dirty()
		}
		return false
	})
	close(ready)
	h.waitFor("a landing blocked by the user", func() bool {
		n := h.needs()
		return len(n) == 1 && strings.Contains(n[0].What, "cannot land")
	})
	if !strings.Contains(h.read("greet.sh"), "# not committed") || h.read("loud.sh") != "" {
		t.Fatal("something was done to a folder with uncommitted changes")
	}
	h.git("checkout", "-q", "greet.sh")
	d := h.wait(m.Accepted)
	if d.State != m.Accepted || len(d.Failed) != 0 || !strings.Contains(history(d), "conflict") {
		t.Fatalf("%s %v %s", d.State, d.Failed, history(d))
	}
	if h.read("loud.sh") != l.good || !strings.Contains(h.read("shout.sh"), "whisper") {
		t.Fatal(h.git("log", "--stat"))
	}
}

// However the server dies around a push, the work lands exactly once.
func TestCrashWhileLanding(t *testing.T) {
	thorough(t)
	t.Parallel()
	for _, at := range []string{"before landing recorded", "after landing recorded", "before test done landing", "after test done landing"} {
		t.Run(at, func(t *testing.T) {
			t.Parallel()
			var crashed atomic.Bool
			h := openCrashing(t, shLang, nil, func(stage, name string) error {
				if stage+" "+name == at && !crashed.Swap(true) {
					return errors.New("crash")
				}
				return nil
			})
			d := h.wait(m.Accepted)
			if d.State != m.Accepted || len(d.Failed) != 0 || !crashed.Load() {
				t.Fatalf("%s %v crashed: %v; %s", d.State, d.Failed, crashed.Load(), history(d))
			}
			if log := h.git("log", "--format=%s"); log != "Shout a greeting\nfirst" || h.git("rev-parse", "HEAD") != d.Commit {
				t.Fatalf("%q, and the record says %s", log, d.Commit)
			}
		})
	}
}

// A project whose own tests fail is reported as that. Nobody is charged, and the
// work goes on once the user has mended it.
func TestBrokenProject(t *testing.T) {
	thorough(t)
	t.Parallel()
	var h *shop
	l := shLang
	l.files = map[string]string{"tests/old_test.sh": "test_old() { false; }\n"}
	for k, v := range shLang.files {
		l.files[k] = v
	}
	h = open(t, l, func(c *caller, j server.Job) bool {
		if j.Duty == m.Setup && j.Try == 1 {
			c.no("submit_recipe", object{"recipe": c.lang.recipe}, "FAIL: test_old")
			c.ok("submit_recipe", object{"recipe": c.lang.recipe, "failing": "test_old fails on main"})
			return true
		}
		return false
	})
	h.waitFor("the user is asked", func() bool {
		n := h.needs()
		return len(n) == 1 && strings.Contains(n[0].What, "FAIL: test_old") && strings.Contains(n[0].What, "piece 2 waits")
	})
	setup, err := h.now.Load().Piece(context.Background(), 1)
	if err != nil || setup.State != m.Stuck || len(setup.Failed) != 0 {
		t.Fatalf("%v %s %v", err, setup.State, setup.Failed)
	}
	h.practice.write("tests/old_test.sh", "test_old() { true; }\n")
	h.commit("mend test_old")
	h.waitFor("the fetch", func() bool { return h.now.Load().Fetch(context.Background()) == nil })
	if err := h.now.Load().Retry(context.Background(), 1, "it is mended"); err != nil {
		t.Fatal(err)
	}
	d := h.wait(m.Accepted)
	if d.State != m.Accepted || len(d.Failed) != 0 {
		t.Fatalf("%s %v %s", d.State, d.Failed, history(d))
	}
}

// When the files that the environment is built from change, the landing waits for
// a new setup, and nobody is charged.
func TestInputsChange(t *testing.T) {
	thorough(t)
	t.Parallel()
	var h *shop
	l := shLang
	change := sync.OnceFunc(func() {
		h.practice.write("deps.txt", "something new\n")
		h.commit("new dependencies")
	})
	h = open(t, l, func(c *caller, j server.Job) bool {
		if j.Duty == m.Describe {
			change()
		}
		return false
	})
	d := h.wait(m.Accepted)
	if d.State != m.Accepted || len(d.Failed) != 0 || setups(h.agent) != 2 {
		t.Fatalf("%s %v %v %s", d.State, d.Failed, h.agent.jobs, history(d))
	}
	if log := h.git("log", "--format=%s"); log != "Shout a greeting\nnew dependencies\nfirst" {
		t.Fatal(log)
	}
}

// A goal split in two lands as three commits, in order, and the project passes
// its tests after each.
func TestSplitLandsInOrder(t *testing.T) {
	thorough(t)
	t.Parallel()
	l := shLang
	const loud = "# shout greets somebody in capitals. Without a name it says HELLO!\nshout() { echo \"$(hello \"$1\" | tr a-z A-Z)!\"; }\n"
	h := open(t, l, func(c *caller, j server.Job) bool {
		v := c.view
		switch {
		case j.Duty == m.Setup:
			return false
		case v.Spec.Title == spec.Title && j.Duty == m.Design && !v.Finishing:
			c.ok("get_piece", object{})
			c.ok("submit_split", object{"reason": "two people want it at once", "finish": "check that it reads well",
				"pieces": []object{
					{"title": "Shout a name", "requirements": []object{{"text": spec.Requirements[0].Text}}},
					{"title": "Shout no name", "requirements": []object{{"text": spec.Requirements[1].Text}}, "after": []int{1}}},
				"cover": []object{{"requirement": 1, "pieces": []int{1}}, {"requirement": 2, "pieces": []int{2}}, {"requirement": 3, "finish": true}}})
		case v.Spec.Title == spec.Title && j.Duty == m.Design:
			if len(v.Pieces) != 2 || v.Pieces[1].Interface == "" {
				c.t.Errorf("the architect does not see the pieces: %+v", v.Pieces)
			}
			c.ok("submit_plan", object{"interface": "shout, in shout.sh, already there", "approach": "check it"})
		case v.Spec.Title == spec.Title && j.Duty == m.Build:
			c.ok("submit_result", object{}) // the pieces did it all
		case v.Spec.Title == spec.Title:
			if j.Duty == m.CheckTests && !slices.ContainsFunc(v.Tests, func(t server.TestCase) bool { return t.Passes }) {
				c.t.Error("the test checker is not told which tests pass already")
			}
			return false
		case j.Duty == m.Design:
			if v.Spec.Title == "Shout a name" {
				c.write(c.impl, c.empty)
			} else if len(v.After) != 1 || !strings.Contains(v.After[0].Interface, "shout") {
				c.t.Errorf("the second piece does not see the first: %+v", v.After)
			}
			c.ok("submit_plan", object{"interface": "shout, in shout.sh", "approach": "use hello"})
		case j.Duty == m.Tests:
			n := map[string]string{"Shout a name": "1", "Shout no name": "2"}[v.Spec.Title]
			x := map[string][2]string{"1": {"Ann", "HELLO, ANN!"}, "2": {"", "HELLO!"}}[n]
			f, name := c.shout("shout"+n, "Shout"+n, x[0], x[1])
			c.ok("submit_tests", object{"done": true, "tests": []object{{"requirement": 1, "kind": "example", "file": f, "test": name}}})
		case j.Duty == m.Build:
			c.write(c.impl, map[string]string{"Shout a name": loud, "Shout no name": l.good}[v.Spec.Title])
			c.ok("submit_result", object{})
		case j.Duty == m.WrongAnswers && v.Spec.Title == "Shout a name":
			c.breakIt(1, l.breaks[0], "Ann", "HELLO, ANN!")
			c.ok("submit_wrong_answers", object{})
		case j.Duty == m.WrongAnswers:
			c.breakIt(1, l.breaks[1], "", "HELLO!")
			c.ok("submit_wrong_answers", object{})
		case j.Duty == m.Audit:
			in, want := "Bob", "HELLO, BOB!"
			if v.Spec.Title == "Shout no name" {
				in, want = "", "HELLO!"
			}
			f, name := c.shout("audit", "Audit", in, want)
			var mine struct{ Tests []int64 }
			json.Unmarshal([]byte(c.ok("submit_tests", object{"tests": []object{{"requirement": 1, "file": f, "test": name}}})), &mine)
			c.solution()
			if len(mine.Tests) == 1 {
				c.ok("submit_verdict", object{"pass": true, "evidence": []object{{"requirement": 1, "tests": mine.Tests}}})
			}
		default:
			return false
		}
		return true
	})
	d := h.wait(m.Accepted)
	if d.State != m.Accepted {
		t.Fatalf("%s: %s", d.State, history(d))
	}
	if log := h.git("log", "--format=%s"); log != "Shout a greeting\nShout no name\nShout a name\nfirst" {
		t.Fatal(log)
	}
	if h.read("shout.sh") != l.good {
		t.Fatal(h.read("shout.sh"))
	}
	for _, commit := range strings.Fields(h.git("log", "--format=%H", "-3")) {
		dir := t.TempDir()
		h.git("worktree", "add", "-q", "--detach", dir, commit)
		cmd := exec.Command("sh", "tests/run.sh")
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s fails its tests: %s", commit, out)
		}
		h.git("worktree", "remove", "--force", dir)
	}
}

func setups(s *script) (n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, j := range s.jobs {
		if strings.HasPrefix(j, "setup#") {
			n++
		}
	}
	return
}
