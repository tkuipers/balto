package claude

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"balto/internal/client"
	m "balto/internal/machine"
	"balto/internal/repo"
	"balto/internal/server"
	"balto/internal/testkit"
	"balto/internal/worker"
)

// This test program plays two more parts: the bridge, and Claude Code itself.
func TestMain(t *testing.M) {
	if len(os.Args) > 2 && os.Args[1] == "agent-tools" {
		if err := Bridge(os.Args[2], os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 2 && os.Args[1] == "stand-in" {
		standIn(os.Args[2], os.Args[3:])
		return
	}
	os.Exit(t.Run())
}

// What Claude Code 2.1.351 printed on 2026-12-17, shortened.
const (
	okLimits  = `{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","resetsAt":%[1]d,"rateLimitType":"five_hour","overageStatus":"rejected","unifiedWindows":{"five_hour":{"utilization":%[2]g,"resetsAt":%[1]d,"status":"allowed"},"seven_day":{"utilization":0.05,"resetsAt":%[3]d,"status":"allowed"}}}}`
	okResult  = `{"type":"result","subtype":"success","is_error":false,"num_turns":2,"result":"ok","total_cost_usd":0.25,"usage":{"input_tokens":4,"cache_creation_input_tokens":1183,"cache_read_input_tokens":1067,"output_tokens":235},"terminal_reason":"completed"}`
	badResult = `{"type":"result","subtype":"success","is_error":true,"num_turns":1,"result":"There's an issue with the selected model (claude-nonsense-9). It may not exist or you may not have access to it.","total_cost_usd":0,"usage":{"input_tokens":0,"output_tokens":0},"terminal_reason":"api_error"}`
)

// standIn behaves like Claude Code: it starts the tool server it was told about, and
// then calls the tools that its script names, one for each line.
func standIn(script string, args []string) {
	flag := func(name string) string {
		if i := slices.Index(args, name); i >= 0 && i+1 < len(args) {
			return args[i+1]
		}
		return ""
	}
	body, _ := os.ReadFile(script)
	var config struct {
		Servers map[string]struct {
			Command string
			Args    []string
		} `json:"mcpServers"`
	}
	json.Unmarshal([]byte(flag("--mcp-config")), &config)
	b := config.Servers["balto"]
	cmd := exec.Command(b.Command, b.Args...)
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	answers, id := bufio.NewReader(out), 0
	ask := func(method string, params any) map[string]any {
		id++
		q, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		fmt.Fprintf(in, "%s\n", q)
		line, err := answers.ReadBytes('\n')
		if err != nil {
			os.Exit(7)
		}
		var a struct{ Result map[string]any }
		json.Unmarshal(line, &a)
		return a.Result
	}
	ask("initialize", map[string]any{"protocolVersion": "2025-06-18"})
	fmt.Fprintln(in, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	tools := []string{}
	for _, t := range ask("tools/list", nil)["tools"].([]any) {
		tools = append(tools, "mcp__balto__"+t.(map[string]any)["name"].(string))
	}
	start := func() {
		b, _ := json.Marshal(tools)
		fmt.Printf(`{"type":"system","subtype":"init","tools":%s,"mcp_servers":[{"name":"balto","status":"connected"}]}`+"\n", b)
	}
	for _, t := range ask("tools/list", nil)["tools"].([]any) {
		if t.(map[string]any)["_meta"].(map[string]any)["anthropic/maxResultSizeChars"].(float64) < 100_000 {
			fmt.Fprintln(os.Stderr, "long answers would be moved out of the agent's reach")
			os.Exit(1)
		}
	}
	started := false
	for _, line := range strings.Split(strings.TrimSpace(string(body)), "\n") {
		word, rest, _ := strings.Cut(strings.TrimSpace(line), " ")
		if word == "own-tool" {
			tools = append(tools, "Bash")
			continue
		}
		if !started {
			start()
			started = true
		}
		switch word {
		case "":
		case "limits":
			var used float64
			fmt.Sscan(rest, &used)
			fmt.Printf(okLimits+"\n", time.Now().Add(time.Hour).Unix(), used, time.Now().Add(100*time.Hour).Unix())
		case "print":
			fmt.Println(rest)
		case "wait": // long enough for a heartbeat or two
			time.Sleep(200 * time.Millisecond)
		case "hang":
			time.Sleep(time.Hour)
		case "exit":
			fmt.Fprintln(os.Stderr, "something broke")
			os.Exit(3)
		default:
			a := ask("tools/call", map[string]any{"name": word, "arguments": json.RawMessage(rest)})
			text := a["content"].([]any)[0].(map[string]any)["text"]
			b, _ := json.Marshal(map[string]any{"type": "user", "tool": word, "bad": a["isError"], "text": text})
			fmt.Println(string(b))
		}
	}
}

// adapter returns one whose Claude Code follows a script.
func adapter(t *testing.T, script string) *Adapter {
	t.Helper()
	testkit.NeedsDocker(t)
	dir := t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "script"), []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	program := filepath.Join(dir, "claude")
	if err := os.WriteFile(program, fmt.Appendf(nil, "#!/bin/sh\nexec '%s' stand-in '%s' \"$@\"\n", self, filepath.Join(dir, "script")), 0o700); err != nil {
		t.Fatal(err)
	}
	a := &Adapter{Program: program, Self: self, Dir: filepath.Join(dir, "data"), Keep: 0.3, Owner: "claude-test"}
	if err := a.Prepare(context.Background()); err != nil {
		t.Fatal(err)
	}
	return a
}

// env answers every tool call with ok, and remembers them.
func env(called *[]string) worker.Env {
	return worker.Env{
		Call: func(tool string, args any) (server.Answer, error) {
			*called = append(*called, tool)
			if tool == "update_spec" {
				return server.Answer{Error: &server.Error{Code: "stale_spec", Message: "read it again"}}, nil
			}
			return server.Answer{OK: true, Result: json.RawMessage(`{"hello":"there"}`)}, nil
		},
		Files: func(context.Context, io.Writer) error { return errors.New("there are no files") },
		Doing: func(string) {},
	}
}

var job = server.Job{Attempt: 5, Duty: m.Plan, Model: "some-model", LimitSeconds: 60, Kind: "code"}

func transcript(t *testing.T, a *Adapter) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(a.Dir, "transcripts", "5-plan.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestRun(t *testing.T) {
	a := adapter(t, "limits 0.4\nget_piece {}\nupdate_spec {}\nsend_message {\"text\":\"hi\"}\nprint "+okResult)
	var called []string
	used, err := a.Run(context.Background(), job, env(&called))
	if err != nil || strings.Join(called, " ") != "get_piece update_spec send_message" {
		t.Fatal(called, err)
	}
	if used != (server.Used{CostUSD: 0.25, InputTokens: 1187, CachedTokens: 1067, OutputTokens: 235, Turns: 2}) {
		t.Fatalf("%+v", used)
	}
	out := transcript(t, a)
	for _, want := range []string{`{\"hello\":\"there\"}`, "stale_spec: read it again", "Your job is finished"} {
		if !strings.Contains(out, want) {
			t.Errorf("%q is not in %s", want, out)
		}
	}
	if st := a.State(); st.Paused != "" || st.Usage["five_hour"] != 0.4 || st.Usage["seven_day"] != 0.05 {
		t.Fatalf("%+v", st)
	}
	if left, _ := os.ReadDir(filepath.Join(a.Dir, "jobs")); len(left) != 0 {
		t.Error("files were left behind")
	}
}

func TestHowRunsEnd(t *testing.T) {
	for name, c := range map[string]struct {
		script string
		outage string // "" if the agent itself is to blame
	}{
		"nothing handed in": {"get_piece {}\nprint " + okResult, ""},
		"a bad model":       {"print " + badResult, "selected model"},
		"a crash":           {"get_piece {}\nexit", "something broke"},
		"nonsense":          {"print hello\nprint {\"type\":\nprint []", "ended unexpectedly"},
	} {
		t.Run(name, func(t *testing.T) {
			var called []string
			_, err := adapter(t, c.script).Run(context.Background(), job, env(&called))
			if c.outage == "" && err != nil {
				t.Fatal(err)
			}
			if c.outage != "" && (!errors.Is(err, worker.ErrOutage) || !strings.Contains(err.Error(), c.outage)) {
				t.Fatalf("%v", err)
			}
		})
	}
	// One that handed in its work counts, however it ends.
	var called []string
	if _, err := adapter(t, "send_message {}\nexit").Run(context.Background(), job, env(&called)); err != nil {
		t.Fatal(err)
	}
	// One that hangs is stopped, with everything it started.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	began := time.Now()
	if _, err := adapter(t, "get_piece {}\nhang").Run(ctx, job, env(&called)); !errors.Is(err, context.DeadlineExceeded) || time.Since(began) > 10*time.Second {
		t.Fatalf("%v after %s", err, time.Since(began))
	}
}

// If Claude Code ever brings tools of its own, Balto stops using it.
func TestOwnToolsAreRefused(t *testing.T) {
	a := adapter(t, "own-tool\nhang")
	var called []string
	if _, err := a.Run(context.Background(), job, env(&called)); !errors.Is(err, worker.ErrOutage) || !strings.Contains(err.Error(), "Bash") {
		t.Fatal(err)
	}
	if st := a.State(); !strings.Contains(st.Paused, "Bash") || st.Until != nil {
		t.Fatalf("%+v", st)
	}
}

func TestLeavesSomeOfThePlan(t *testing.T) {
	var called []string
	a := adapter(t, "limits 0.71\nsend_message {}\nprint "+okResult)
	if _, err := a.Run(context.Background(), job, env(&called)); err != nil {
		t.Fatal(err)
	}
	st := a.State()
	if !strings.Contains(st.Paused, "71% of the five-hour limit") || st.Until == nil || time.Until(*st.Until) > time.Hour {
		t.Fatalf("%+v", st)
	}
	// A worker that starts again still knows.
	again := &Adapter{Dir: a.Dir, Keep: a.Keep, Owner: a.Owner}
	if err := again.Prepare(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := again.State(); got.Paused != st.Paused {
		t.Errorf("after a restart: %+v", got)
	}
	l := a.limits["five_hour"]
	l.Resets = time.Now().Add(-time.Second)
	a.limits["five_hour"] = l
	if st := a.State(); st.Paused != "" {
		t.Fatalf("still paused after the reset: %+v", st)
	}
	// A limit that is hit stops everything, even if nothing was to be kept.
	a = adapter(t, `print {"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resetsAt":`+fmt.Sprint(time.Now().Add(time.Hour).Unix())+`,"rateLimitType":"seven_day"}}`+"\nprint "+badResult)
	a.Keep = 0
	if _, err := a.Run(context.Background(), job, env(&called)); !errors.Is(err, worker.ErrOutage) {
		t.Fatal(err)
	}
	if st := a.State(); !strings.Contains(st.Paused, "weekly") {
		t.Fatalf("%+v", st)
	}
}

// The command line is what keeps Claude Code's own tools, settings and instructions
// out. A change here should be a decision, not an accident.
func TestCommandLine(t *testing.T) {
	a := &Adapter{Self: "/bin/balto", Effort: "high"}
	got := strings.Join(a.Args(job, "PROMPT", "/tmp/s"), "|")
	want := `--print|--model|some-model|--tools||--strict-mcp-config|--mcp-config|{"mcpServers":{"balto":{"args":["agent-tools","/tmp/s"],"command":"/bin/balto"}}}|` +
		`--allowedTools|mcp__balto|--permission-mode|dontAsk|--permission-prompts|none|--setting-sources||--disable-slash-commands|--no-session-persistence|` +
		`--system-prompt|PROMPT|--output-format|stream-json|--verbose|--effort|high`
	if got != want {
		t.Fatalf("%s", got)
	}
	t.Setenv("ANTHROPIC_API_KEY", "x")
	t.Setenv("CLAUDECODE", "1")
	for _, e := range environ() {
		if strings.HasPrefix(e, "ANTHROPIC") || strings.HasPrefix(e, "CLAUDECODE") {
			t.Errorf("passed on %s", e)
		}
	}
}

// A conversation about a real repository, with the stand-in answering.
func TestPlanningAboutCode(t *testing.T) {
	testkit.NeedsDocker(t)
	ctx := context.Background()
	src := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = src
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=x", "GIT_AUTHOR_EMAIL=x@x", "GIT_COMMITTER_NAME=x", "GIT_COMMITTER_EMAIL=x@x")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s", out)
		}
	}
	os.WriteFile(filepath.Join(src, "main.go"), []byte("package main\n\nfunc main() { println(\"MARKER\") }\n"), 0o644)
	git("init", "-q", "-b", "main")
	git("add", "-A")
	git("commit", "-qm", "first")

	db := testkit.DB(t)
	s := server.New(db, server.Config{Repos: &repo.Store{Dir: filepath.Join(t.TempDir(), "repos")}})
	ts := httptest.NewServer(s.WorkerHandler())
	defer ts.Close()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.AddProject(ctx, server.ProjectRequest{Name: "bad", Repo: src, Trunk: "nope"}); err == nil {
		t.Fatal("took a repository without that branch")
	}
	_, err := s.AddProject(ctx, server.ProjectRequest{Name: "code", Repo: src})
	must(err)
	token, err := s.AddWorker(ctx, "w")
	must(err)

	// One script serves every duty: calls that a duty does not have are refused, and it goes on.
	script := `limits 0.2
read_file {"path":"main.go"}
search {"regex":"MARKER"}
get_piece {}
update_spec {"base":0,"spec":{"title":"Louder","requirements":[{"text":"it prints LOUD"},{"text":"it still prints to standard error"},{"text":"it exits with 0"}]}}
submit_changes {"items":[{"action":"change","requirement":1,"paths":["nowhere.go"],"why":"it prints something else"}]}
submit_changes {"items":[{"action":"change","requirement":1,"paths":["main.go"],"why":"it prints something else"},{"action":"keep","requirement":2,"paths":["main.go"]},{"action":"add","requirement":3},{"action":"add","requirement":3,"paths":["exit.go"]}]}
submit_spec_check {"findings":[]}
submit_change_check {"pass":true}
submit_concerns {"concerns":[]}
say_ready {"text":"I read main.go. Ready?"}
wait
print ` + okResult
	a := adapter(t, script)
	w := &worker.Worker{Client: &client.Client{Base: ts.URL, Token: token, HTTP: ts.Client()}, Adapter: a, Slots: 2, Poll: 10 * time.Millisecond, Heartbeat: 5 * time.Millisecond,
		Models: []m.Model{{Name: "big", Family: "claude", Strength: m.Strong}, {Name: "small", Family: "claude", Strength: m.Cheap}}}
	run, stop := context.WithCancel(ctx)
	done := make(chan error)
	go func() { done <- w.Run(run) }()
	defer func() { stop(); <-done }()

	turn := func() server.Conversation {
		t.Helper()
		for end := time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			c, err := s.Conversation(ctx, "code")
			must(err)
			if c.Waiting == "you" || c.Waiting == "nobody" {
				return c
			}
		}
		c, _ := s.Conversation(ctx, "code")
		t.Fatalf("it never became the user's turn: %+v", c)
		return c
	}
	_, err = s.OpenConversation(ctx, server.OpenRequest{Project: "code"})
	must(err)
	must(s.Say(ctx, "code", "make it louder"))
	c := turn()
	if c.State != m.Ready || c.Draft.Spec.Title != "Louder" || c.Messages[len(c.Messages)-1].Body != "I read main.go. Ready?" {
		t.Fatalf("%s %+v %+v", c.State, c.Draft, c.Messages)
	}
	files, _ := filepath.Glob(filepath.Join(a.Dir, "transcripts", "*-plan.jsonl"))
	if len(files) != 1 {
		t.Fatal(files)
	}
	b, _ := os.ReadFile(files[0])
	for text, want := range map[string]bool{"main.go:3:": true, "func main()": true, `\"author\":\"user\"`: true, "nobody@example.com": false} {
		if strings.Contains(string(b), text) != want {
			t.Errorf("%q in the planner's transcript: want %v\n%s", text, want, b)
		}
	}
	must(s.SignOff(ctx, "code", 1))
	c = turn()
	if c.State != m.HandedOff {
		t.Fatalf("%s %+v", c.State, c.Messages)
	}

	if c.Changes == nil || len(c.Changes.Items) != 4 || c.Changes.Items[0].Paths[0] != "main.go" {
		t.Fatalf("the analyst did not look at the code: %+v", c.Changes)
	}

	u, err := s.Usage(ctx)
	must(err)
	// Every run of an agent costs 0.25 here. How often the setup agent has run by now
	// depends on how busy the machine is, so each line is checked against its own count.
	billed := func() bool {
		return len(u.Lines) >= 2 && !slices.ContainsFunc(u.Lines, func(l server.UsageLine) bool { return l.CostUSD != 0.25*float64(l.Times) })
	}
	for end := time.Now().Add(20 * time.Second); !billed() && time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		u, err = s.Usage(ctx) // the bill comes when the agent has stopped, just after its work
		must(err)
	}
	if !billed() || len(u.Limits) != 1 || u.Limits[0].Used["five_hour"] != 0.2 {
		t.Fatalf("%+v", u)
	}
	goal, err := s.Piece(ctx, c.Piece+1)
	must(err)
	if len(goal.Spec.Requirements) != 3 || goal.Spec.Requirements[1].Text != "it still prints to standard error" {
		t.Fatalf("what must not change was lost on the way: %+v", goal.Spec)
	}
}
