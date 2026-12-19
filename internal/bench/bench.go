// Package bench is where one agent does one job about code: the project's files, a
// sealed container to run commands in, and the tools to hand work in. It is the
// same for every kind of agent.
package bench

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"balto/internal/agent"
	"balto/internal/box"
	"balto/internal/code"
	"balto/internal/kind"
	m "balto/internal/machine"
	"balto/internal/mcp"
	"balto/internal/server"
	"balto/internal/worker"
)

type Bench struct {
	job    server.Job
	env    worker.Env
	owner  string
	dir    string // holds work, which agents see, and git, which they do not
	files  *box.Folder
	box    *box.Container
	image  string      // built from the inputs as they were given, whatever the agent does to them
	recipe code.Recipe // how the project is built and tested

	view     server.PieceView
	start    string   // the tree that the agent's work is compared with
	found    string   // the tree that it found in its folder
	given    []string // files that are not the agent's own work
	broken   []map[string]any
	solution bool // the solution is in the folder
	done     bool
}

// Open prepares a job in an empty folder.
func Open(ctx context.Context, dir, owner string, job server.Job, env worker.Env) (b *Bench, err error) {
	b = &Bench{job: job, env: env, owner: owner, dir: dir}
	defer func() {
		if err != nil {
			b.Close()
		}
	}()
	work := b.work()
	if err = os.MkdirAll(work, 0o700); err != nil {
		return
	}
	if b.files, err = box.OpenFolder(work); err != nil {
		return
	}
	if job.Base == "" {
		return
	}
	env.Doing("fetching the code")
	r, w := io.Pipe()
	defer r.Close()
	go func() { w.CloseWithError(env.Files(ctx, w)) }()
	if err = b.files.Unpack(r); err != nil {
		return b, fmt.Errorf("fetching the code: %w", err)
	}
	if slices.Contains(m.PlanDuties, job.Duty) || job.Duty == m.Vet {
		return // it only reads the project
	}
	if _, err = b.git(ctx, nil, "init", "--quiet"); err != nil {
		return
	}

	// What else belongs in the folder depends on the job.
	a, err := env.Call("get_piece", struct{}{})
	if err != nil {
		return
	}
	if !a.OK {
		return b, a.Error
	}
	if err = json.Unmarshal(a.Result, &b.view); err != nil {
		return
	}
	if job.Duty == m.Setup {
		return // it reads the project as it is, and tries environments of its own
	}
	if b.recipe, err = code.ParseRecipe(b.view.Recipe); err != nil {
		return b, fmt.Errorf("the project has no usable recipe: %w", err)
	}
	patch := b.view.Stub
	if len(b.view.Solution) > 0 && job.Duty != m.Build {
		if patch, err = patchOf(b.view.Solution); err != nil {
			return
		}
		b.solution = true
	}
	if b.start, err = b.snapshot(ctx, true); err != nil {
		return
	}
	base := b.start
	if patch != "" {
		if _, err = b.git(ctx, strings.NewReader(patch), "apply", "--whitespace=nowarn"); err != nil {
			return
		}
	}
	for _, t := range slices.Concat(b.view.Examples, b.view.Tests) {
		var c code.TestCase
		if err = json.Unmarshal(t.Body, &c); err != nil {
			return
		}
		if err = b.files.Write(c.File, c.Source); err != nil {
			return
		}
		b.given = append(b.given, c.File)
	}
	// Impl hands in everything since the base commit. A breaker and the testers
	// start from what they were given.
	if b.found, err = b.snapshot(ctx, true); err != nil {
		return
	}
	if b.start = base; job.Duty == m.WrongAnswers {
		b.start = b.found
	}
	return
}

func (b *Bench) work() string { return filepath.Join(b.dir, "work") }

// Close removes the container. The folder is the caller's.
func (b *Bench) Close() {
	if b.box != nil {
		b.box.Close()
	}
	if b.files != nil {
		b.files.Close()
	}
}

// Done reports whether the job has been handed in.
func (b *Bench) Done() bool { return b.done }

func patchOf(raw json.RawMessage) (string, error) {
	var s code.Solution
	err := json.Unmarshal(raw, &s)
	return s.Patch, err
}

// git runs on the folder, with its records where the agent cannot reach them.
func (b *Bench) git(ctx context.Context, in io.Reader, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.hooksPath=/dev/null", "-c", "core.autocrlf=false", "-c", "core.fsmonitor=false"}, args...)...)
	cmd.Dir, cmd.Stdin = b.work(), in
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + b.dir, "LC_ALL=C", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_DIR=" + filepath.Join(b.dir, "git"), "GIT_WORK_TREE=" + b.work()}
	var out, errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errs
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %s", args[0], strings.TrimSpace(errs.String()+" "+err.Error()))
	}
	return out.String(), nil
}

// snapshot records the folder as it is, and returns its tree.
func (b *Bench) snapshot(ctx context.Context, all bool) (string, error) {
	args := []string{"add", "--all"}
	if all {
		args = append(args, "--force")
	}
	if _, err := b.git(ctx, nil, append(args, ".")...); err != nil {
		return "", err
	}
	out, err := b.git(ctx, nil, "write-tree")
	return strings.TrimSpace(out), err
}

// diff returns the agent's work as a patch, leaving out the files it was given and those named.
func (b *Bench) diff(ctx context.Context, without ...string) (string, error) {
	now, err := b.snapshot(ctx, false)
	if err != nil {
		return "", err
	}
	args := []string{"diff", "--binary", "--no-color", "--no-ext-diff", "--no-textconv", b.start, now, "--", "."}
	for _, f := range slices.Concat(b.given, without) {
		args = append(args, ":(exclude,literal)"+f)
	}
	return b.git(ctx, nil, args...)
}

// container starts the job's container the first time it is needed. Its image is
// built from the inputs as they were given, so that nothing the agent changes gets
// to the internet.
func (b *Bench) container(ctx context.Context) (*box.Container, error) {
	if b.box != nil {
		return b.box, nil
	}
	if b.image == "" {
		b.env.Doing("building the environment")
		given := filepath.Join(b.dir, "inputs")
		for _, p := range b.recipe.Inputs {
			body, err := b.git(ctx, nil, "show", b.start+":"+p)
			if err != nil {
				return nil, err
			}
			to := filepath.Join(given, filepath.FromSlash(p))
			if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
				return nil, err
			}
			if err := os.WriteFile(to, []byte(body), 0o600); err != nil {
				return nil, err
			}
		}
		image, err := code.Image(ctx, given, b.recipe)
		if err != nil {
			return nil, err
		}
		b.image = image
	}
	b.env.Doing("starting a container")
	c, err := code.Start(ctx, b.owner, b.image, b.work(), b.recipe, true)
	if err != nil {
		return nil, err
	}
	b.box = c
	return c, nil
}

// Tools lists what the agent can call.
func (b *Bench) Tools() []mcp.Tool { return agent.Tools(b.job.Duty) }

// refusal is something that the agent can put right.
type refusal string

func (r refusal) Error() string { return string(r) }

func no(format string, a ...any) error { return refusal(fmt.Sprintf(format, a...)) }

// Call answers one tool call. bad marks a refusal or an error.
func (b *Bench) Call(ctx context.Context, tool string, args json.RawMessage) (text string, bad bool) {
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage("{}")
	}
	text, err := b.call(ctx, tool, args)
	if err != nil {
		return err.Error(), true
	}
	return text, false
}

func (b *Bench) call(ctx context.Context, tool string, args json.RawMessage) (string, error) {
	if !slices.ContainsFunc(b.Tools(), func(t mcp.Tool) bool { return t.Name == tool }) {
		return "", no("there is no tool called %s", tool)
	}
	if b.done {
		return "", no("your job is finished")
	}
	switch tool {
	case "list_files", "read_file", "search":
		return b.look(tool, args)
	case "write_file", "edit_file", "remove_file":
		return b.change(ctx, tool, args)
	case "run":
		return b.run(ctx, args)
	case "get_piece":
		return b.piece(args)
	case "get_solution":
		return b.getSolution(ctx, args)
	case "submit_plan":
		return b.submitPlan(ctx, args)
	case "submit_tests":
		return b.submitTests(ctx, args)
	case "submit_result":
		return b.submitResult(ctx)
	case "submit_break":
		return b.submitBreak(ctx, args)
	case "try_environment":
		return b.tryEnvironment(ctx, args)
	case "submit_recipe":
		return b.submitRecipe(ctx, args)
	case "submit_wrong_answers":
		if len(b.broken) == 0 {
			return "", no("there is nothing to hand in yet; use submit_break for each requirement first")
		}
		return b.send(tool, map[string]any{"answers": b.broken})
	}
	return b.send(tool, args)
}

// send passes a call on to the server.
func (b *Bench) send(tool string, args any) (string, error) {
	b.env.Doing(strings.ReplaceAll(tool, "_", " "))
	a, err := b.env.Call(tool, args)
	if err != nil {
		return "", fmt.Errorf("this job is over: %w", err)
	}
	if !a.OK {
		return "", no("%s: %s", a.Error.Code, a.Error.Message)
	}
	if agent.Finishes(b.job.Duty, tool) {
		b.done = true
		return "Done. Your job is finished. Stop now.", nil
	}
	return string(a.Result), nil
}

func (b *Bench) look(tool string, args json.RawMessage) (string, error) {
	var in struct {
		Path    string `json:"path"`
		Pattern string `json:"pattern"`
		Regex   string `json:"regex"`
		From    int    `json:"from"`
		Lines   int    `json:"lines"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return "", err
	}
	switch tool {
	case "list_files":
		b.env.Doing("looking through the files")
		return b.files.List(in.Path, in.Pattern)
	case "read_file":
		b.env.Doing("reading " + in.Path)
		return b.files.Read(in.Path, in.From, in.Lines)
	}
	b.env.Doing("searching for " + in.Regex)
	return b.files.Search(in.Regex, in.Path, in.Pattern)
}

// testers may add tests, and change nothing else.
func (b *Bench) tester() bool { return b.job.Duty == m.Tests || b.job.Duty == m.Audit }

func (b *Bench) change(ctx context.Context, tool string, args json.RawMessage) (string, error) {
	var in struct {
		Path string `json:"path"`
		Body string `json:"body"`
		Old  string `json:"old"`
		New  string `json:"new"`
		All  bool   `json:"all"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return "", err
	}
	name := path.Clean("/" + in.Path)[1:]
	if slices.Contains(b.given, name) {
		return "", no("%s was given to you, and cannot be changed", name)
	}
	if b.tester() {
		if !b.recipe.IsTest(name) {
			return "", no("you write tests, and nothing else: %s is not a test file. Test files are named like %s", name, strings.Join(b.recipe.Tests, " or "))
		}
		if name == b.recipe.Canary.File {
			return "", no("%s is where the server puts a test of its own; use another file", name)
		}
		if _, err := b.git(ctx, nil, "cat-file", "-e", b.start+":"+name); err == nil {
			return "", no("%s is already part of the project; put your tests in a new file", name)
		}
	}
	b.env.Doing("editing " + name)
	switch tool {
	case "write_file":
		return "written", b.files.Write(name, in.Body)
	case "remove_file":
		return "removed", b.files.Remove(name)
	}
	return "changed", b.files.Edit(name, in.Old, in.New, in.All)
}

// How long one command may take, and how much of its output is shown (starting values).
const (
	runLimit  = 10 * time.Minute
	runOutput = 30_000
)

func (b *Bench) run(ctx context.Context, args json.RawMessage) (string, error) {
	var in struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return "", err
	}
	if strings.TrimSpace(in.Command) == "" {
		return "", no("there is no command")
	}
	c, err := b.container(ctx)
	if err != nil {
		return "", err
	}
	b.env.Doing("running " + strings.Join(strings.Fields(in.Command), " "))
	r, err := c.Exec(ctx, runLimit, runOutput, "sh", "-c", in.Command)
	if err != nil {
		return "", err
	}
	if r.TimedOut {
		b.box = nil // the next command gets a new one
		return "", no("%s\nstopped: it took longer than %s", r.Output, runLimit)
	}
	if r.Exit != 0 {
		return "", no("%s\nexit code %d", r.Output, r.Exit)
	}
	if r.Output == "" {
		return "no output", nil
	}
	return r.Output, nil
}

// piece shows the job. What is already in the folder is not repeated as a patch.
func (b *Bench) piece(args json.RawMessage) (string, error) {
	if b.start == "" {
		return b.send("get_piece", args)
	}
	v := b.view
	show := struct {
		server.PieceView
		Stub     string   `json:"empty_functions,omitempty"`
		Solution string   `json:"solution,omitempty"`
		Given    []string `json:"files_given_to_you,omitempty"`
		Note     string   `json:"note"`
	}{PieceView: v, Given: b.given, Note: "The files are in your folder as described below."}
	switch {
	case b.job.Duty == m.Design && v.Finishing:
		show.Note = "Your folder holds the project as it is now, with the pieces of this one in it. Add the empty functions there, if any are still missing."
	case b.job.Duty == m.Design:
		show.Note = "Your folder holds the project as it is now. Add the empty functions there."
	case b.job.Duty == m.Build && len(v.Solution) > 0:
		show.Note = "Your folder holds the project with the plan's empty functions. The patch below is the last attempt, which was sent back. Use from it what is good."
		show.Solution, _ = patchOf(v.Solution)
	case b.solution:
		show.Note = "Your folder holds the project with the solution in it. The patch below shows what the solution changed."
		show.Solution, _ = patchOf(v.Solution)
	default:
		show.Note = "Your folder holds the project with the plan's empty functions, which the patch below added. The feature itself is not there yet."
		show.Stub = v.Stub
	}
	show.PieceView.Stub, show.PieceView.Solution = "", nil
	show.Examples, show.Tests = brief(v.Examples), brief(v.Tests)
	out, err := json.MarshalIndent(show, "", " ")
	return string(out), err
}

// brief leaves out the source of tests that are in the folder anyway.
func brief(tests []server.TestCase) []server.TestCase {
	out := slices.Clone(tests)
	for i, t := range out {
		var c code.TestCase
		json.Unmarshal(t.Body, &c)
		out[i].Body, _ = json.Marshal(map[string]string{"file": c.File, "test": c.Test})
	}
	return out
}

// getSolution puts the solution in the folder, and keeps the auditor's own tests.
func (b *Bench) getSolution(ctx context.Context, args json.RawMessage) (string, error) {
	text, err := b.send("get_solution", args)
	if err != nil {
		return "", err
	}
	var v server.SolutionView
	if err := json.Unmarshal([]byte(text), &v); err != nil {
		return "", err
	}
	patch, err := patchOf(v.Solution)
	if err != nil {
		return "", err
	}
	if !b.solution {
		if b.view.Stub != "" {
			if _, err := b.git(ctx, strings.NewReader(b.view.Stub), "apply", "--reverse", "--whitespace=nowarn"); err != nil {
				return "", err
			}
		}
		if patch != "" {
			if _, err := b.git(ctx, strings.NewReader(patch), "apply", "--whitespace=nowarn"); err != nil {
				return "", err
			}
		}
		b.solution = true
	}
	show := struct {
		server.SolutionView
		Solution string `json:"solution"`
		Note     string `json:"note"`
	}{v, patch, "The solution is now in your folder, with your own tests. The patch shows what it changed."}
	show.SolutionView.Solution, show.Plan.Patch = nil, ""
	out, err := json.MarshalIndent(show, "", " ")
	return string(out), err
}

func (b *Bench) quick(ctx context.Context, patch string) error {
	c, err := b.container(ctx)
	if err != nil {
		return err
	}
	b.env.Doing("running the project's check")
	problem, err := code.Check(ctx, c, b.recipe)
	if err == nil && problem != "" {
		err = no("%s", problem)
	}
	return err
}

func (b *Bench) submitPlan(ctx context.Context, args json.RawMessage) (string, error) {
	var in map[string]any
	if err := json.Unmarshal(args, &in); err != nil {
		return "", err
	}
	patch, err := b.diff(ctx)
	if err != nil {
		return "", err
	}
	if err := code.CheckPatch(patch, b.recipe); err != nil {
		return "", no("%v", err)
	}
	if err := b.quick(ctx, patch); err != nil {
		return "", err
	}
	in["patch"] = patch
	return b.send("submit_plan", in)
}

func (b *Bench) submitResult(ctx context.Context) (string, error) {
	patch, err := b.diff(ctx)
	if err != nil {
		return "", err
	}
	if now, err := b.snapshot(ctx, false); err != nil {
		return "", err
	} else if now == b.found && !b.view.Finishing { // the pieces it was split into may have done it all
		return "", no("you have not built anything yet")
	}
	if err := code.CheckPatch(patch, b.recipe); err != nil {
		return "", no("%v", err)
	}
	if err := b.quick(ctx, patch); err != nil {
		return "", err
	}
	return b.send("submit_result", map[string]any{"solution": code.Solution{Patch: patch}})
}

// testCase reads a test from the folder.
func (b *Bench) testCase(file, test string) (code.TestCase, error) {
	file = path.Clean("/" + file)[1:]
	source, err := b.files.ReadAll(file)
	if err != nil {
		return code.TestCase{}, no("%v", err)
	}
	t := code.TestCase{File: file, Test: test, Source: source, Set: b.job.Attempt}
	raw, _ := json.Marshal(t)
	if _, err := code.ParseTest(raw); err != nil {
		return t, no("%v", err)
	}
	if !b.recipe.IsTest(file) {
		return t, no("%s is not a test file. Test files are named like %s", file, strings.Join(b.recipe.Tests, " or "))
	}
	return t, nil
}

// one runs one test in the folder.
func (b *Bench) one(ctx context.Context, file, test string) (kind.Outcome, error) {
	c, err := b.container(ctx)
	if err != nil {
		return kind.Outcome{}, err
	}
	o, err := code.One(ctx, c, b.recipe, file, test)
	if o.Failure == kind.Slow {
		b.box = nil // the next command gets a new one
	}
	return o, err
}

type handedTest struct {
	Requirement int    `json:"requirement"`
	Kind        string `json:"kind"`
	File        string `json:"file"`
	Test        string `json:"test"`
	StaysTrue   bool   `json:"stays_true"`
}

// submitTests tries the tests before they are handed in. They must compile. As
// long as there is no solution, they must fail, unless they guard what already works.
func (b *Bench) submitTests(ctx context.Context, args json.RawMessage) (string, error) {
	var in struct {
		Tests []handedTest `json:"tests"`
		Done  bool         `json:"done"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return "", err
	}
	out := []map[string]any{}
	for _, t := range in.Tests {
		c, err := b.testCase(t.File, t.Test)
		if err != nil {
			return "", err
		}
		one := map[string]any{"requirement": t.Requirement, "body": c}
		if b.job.Duty == m.Tests {
			one["kind"] = t.Kind
		}
		out = append(out, one)
	}
	if len(in.Tests) > 0 {
		// With the tests in place, the project must still pass its check.
		if err := b.quick(ctx, ""); err != nil {
			return "", no("with your tests in place: %v", err)
		}
		b.env.Doing("trying the tests")
		for i, t := range in.Tests {
			o, err := b.one(ctx, path.Clean("/" + t.File)[1:], t.Test)
			if err != nil {
				return "", err
			}
			switch {
			case o.Failure == kind.Slow:
				return "", no("%s did not finish:\n%s", t.Test, o.Got)
			case o.Failure == "" && !b.solution && !t.StaysTrue && !b.view.Finishing:
				return "", no("%s already passes, although the feature is not there yet, so it proves nothing. Make it fail without the feature, or set stays_true if it guards something that must not change.", t.Test)
			case o.Failure == "" && !b.solution:
				out[i]["already_passes"] = true // whoever checks the tests is told
			}
		}
	}
	send := map[string]any{"tests": out}
	if b.job.Duty == m.Tests {
		send["done"] = in.Done
		text, err := b.send("submit_tests", send)
		if err == nil && !in.Done {
			b.done = false
			return "Handed in: " + text + ". Your job goes on until you hand in the last tests with done.", nil
		}
		return text, err
	}
	return b.send("submit_tests", send)
}

// submitBreak takes the change that is in the folder now, and puts the folder back.
func (b *Bench) submitBreak(ctx context.Context, args json.RawMessage) (string, error) {
	var in struct {
		Requirement int    `json:"requirement"`
		Why         string `json:"why"`
		File        string `json:"proof_file"`
		Test        string `json:"proof_test"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return "", err
	}
	proof, err := b.testCase(in.File, in.Test)
	if err != nil {
		return "", err
	}
	if _, err := b.git(ctx, nil, "cat-file", "-e", b.start+":"+proof.File); err == nil {
		return "", no("%s is already part of the project; put the proof in a new file", proof.File)
	}
	change, err := b.diff(ctx, proof.File)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(change) == "" {
		return "", no("you have not changed anything apart from the proof")
	}
	try := func() (string, string, error) {
		o, err := b.one(ctx, proof.File, proof.Test)
		return o.Failure, o.Got, err
	}
	if err := b.quick(ctx, change); err != nil {
		return "", no("with your change, the project must still pass its check: %v", err)
	}
	b.env.Doing("trying the change")
	failure, got, err := try()
	if err != nil {
		return "", err
	}
	if failure == "" {
		return "", no("the proof passes with your change in place, so it does not show that anything is broken")
	}

	// The whole work with the change in it, as a patch on the base commit.
	whole, err := b.whole(ctx, change)
	if err != nil {
		return "", err
	}
	if err := b.restore(ctx); err != nil {
		return "", err
	}
	if err := b.files.Write(proof.File, proof.Source); err != nil {
		return "", err
	}
	failure, got, err = try()
	b.files.Remove(proof.File)
	if err != nil {
		return "", err
	}
	if failure != "" {
		return "", no("the folder is back as it was, and the proof fails there too, so it is the proof that is wrong:\n%s", got)
	}
	b.broken = append(b.broken, map[string]any{"requirement": in.Requirement, "solution": code.Broken{Patch: whole, Why: in.Why, Proof: proof}})
	return fmt.Sprintf("Kept change %d. The folder is back as it was, ready for the next one.", len(b.broken)), nil
}

// whole joins the solution and a change to it into one patch.
func (b *Bench) whole(ctx context.Context, change string) (string, error) {
	solution, err := patchOf(b.view.Solution)
	if err != nil {
		return "", err
	}
	// Undo the solution from the starting tree to find the base, in an index of its own.
	tmp := filepath.Join(b.dir, "index-whole")
	defer os.Remove(tmp)
	index := func(in io.Reader, args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir, cmd.Stdin = b.work(), in
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + b.dir, "LC_ALL=C", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
			"GIT_DIR=" + filepath.Join(b.dir, "git"), "GIT_WORK_TREE=" + b.work(), "GIT_INDEX_FILE=" + tmp}
		var out, errs bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errs
		if err := cmd.Run(); err != nil {
			return "", fmt.Errorf("git %s: %s", args[0], strings.TrimSpace(errs.String()))
		}
		return strings.TrimSpace(out.String()), nil
	}
	tree := func(patch string, reverse bool) (string, error) {
		if _, err := index(nil, "read-tree", b.start); err != nil {
			return "", err
		}
		if patch == "" { // an empty solution: its pieces did the work
			return index(nil, "write-tree")
		}
		args := []string{"apply", "--cached", "--whitespace=nowarn"}
		if reverse {
			args = append(args, "--reverse")
		}
		if _, err := index(strings.NewReader(patch), args...); err != nil {
			return "", err
		}
		return index(nil, "write-tree")
	}
	base, err := tree(solution, true)
	if err != nil {
		return "", err
	}
	changed, err := tree(change, false)
	if err != nil {
		return "", err
	}
	return b.git(ctx, nil, "diff", "--binary", "--no-color", "--no-ext-diff", "--no-textconv", base, changed)
}

// restore puts the folder back as the agent found it.
func (b *Bench) restore(ctx context.Context) error {
	if _, err := b.git(ctx, nil, "read-tree", b.start); err != nil {
		return err
	}
	if _, err := b.git(ctx, nil, "checkout-index", "--all", "--force"); err != nil {
		return err
	}
	_, err := b.git(ctx, nil, "clean", "-fdq")
	return err
}

// ErrNotCode is returned for jobs that a bench cannot help with.
var ErrNotCode = errors.New("this job is not about code")

// tryEnvironment builds an image as a recipe would, and runs one command in it
// with the project's files, which are read-only there, as they are when tests run.
func (b *Bench) tryEnvironment(ctx context.Context, args json.RawMessage) (string, error) {
	var in struct {
		code.Recipe
		Command string `json:"command"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return "", err
	}
	if strings.TrimSpace(in.Dockerfile) == "" || strings.TrimSpace(in.Command) == "" {
		return "", no("give a dockerfile and a command")
	}
	b.env.Doing("building an environment")
	image, err := code.Image(ctx, b.work(), in.Recipe)
	if code.IsBuild(err) {
		return "", no("%v", err)
	} else if err != nil {
		return "", err
	}
	c, err := code.Start(ctx, b.owner, image, b.work(), in.Recipe, false)
	if err != nil {
		return "", no("%v", err)
	}
	defer c.Close()
	b.env.Doing("running " + strings.Join(strings.Fields(in.Command), " "))
	r, err := c.Exec(ctx, runLimit, runOutput, "sh", "-c", in.Command)
	switch {
	case err != nil:
		return "", err
	case r.TimedOut:
		return "", no("%s\nstopped: it took longer than %s", r.Output, runLimit)
	case r.Exit != 0:
		return "", no("%s\nexit code %d", r.Output, r.Exit)
	case r.Output == "":
		return "no output", nil
	}
	return r.Output, nil
}

// submitRecipe proves a recipe here first, as the server will, so that the agent
// can put it right before handing it in.
func (b *Bench) submitRecipe(ctx context.Context, args json.RawMessage) (string, error) {
	var in struct {
		Recipe  json.RawMessage `json:"recipe"`
		Failing string          `json:"failing"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return "", err
	}
	b.env.Doing("trying the recipe as the server will")
	problem, failing, err := code.ProveDir(ctx, b.owner, b.work(), in.Recipe)
	switch {
	case err != nil:
		return "", err
	case problem != "":
		return "", no("%s", problem)
	case failing != "" && strings.TrimSpace(in.Failing) == "":
		return "", no("%s\n\nIf the project itself is broken, and not your recipe, hand it in with failing, and say what is wrong.", failing)
	}
	return b.send("submit_recipe", in)
}
