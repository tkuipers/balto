// Package claude runs Claude Code as an agent. It runs outside any container, with
// all of its own tools switched off, so it can do only what Balto's tools allow.
package claude

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"balto/internal/agent"
	"balto/internal/box"
	"balto/internal/mcp"
	"balto/internal/server"
	"balto/internal/worker"
)

type Adapter struct {
	Program string  // default: claude
	Self    string  // the balto program, which carries tool calls from Claude Code to here
	Dir     string  // for transcripts and jobs' files
	Effort  string  // low to max; Claude Code's own default if empty
	Keep    float64 // how much of each usage limit to leave for Tyler, from 0 to 1

	mu     sync.Mutex
	limits map[string]limit
	broken string // why it must not be used at all
}

type limit struct {
	used   float64
	resets time.Time
	hit    bool
}

// transcripts are kept this long (starting value).
const keepTranscripts = 90 * 24 * time.Hour

func (a *Adapter) Can() []server.Can { return []server.Can{{Kind: "go", Duties: agent.Duties}} }

// Prepare makes the folders, and removes what earlier runs left behind.
func (a *Adapter) Prepare() error {
	if err := os.RemoveAll(filepath.Join(a.Dir, "jobs")); err != nil {
		return err
	}
	for _, d := range []string{"jobs", "transcripts", "empty"} {
		if err := os.MkdirAll(filepath.Join(a.Dir, d), 0o700); err != nil {
			return err
		}
	}
	old, err := os.ReadDir(filepath.Join(a.Dir, "transcripts"))
	if err != nil {
		return err
	}
	for _, f := range old {
		if info, err := f.Info(); err == nil && time.Since(info.ModTime()) > keepTranscripts {
			os.Remove(filepath.Join(a.Dir, "transcripts", f.Name()))
		}
	}
	return nil
}

// Args is the exact command line. Everything that would give Claude Code tools,
// settings, instructions or a memory of its own is switched off here.
func (a *Adapter) Args(job server.Job, prompt, socket string) []string {
	config, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{
		"balto": map[string]any{"command": a.Self, "args": []string{"agent-tools", socket}}}})
	args := []string{"--print",
		"--model", job.Model,
		"--tools", "",
		"--strict-mcp-config", "--mcp-config", string(config),
		"--allowedTools", "mcp__balto",
		"--permission-mode", "dontAsk", "--permission-prompts", "none",
		"--setting-sources", "",
		"--disable-slash-commands",
		"--no-session-persistence",
		"--system-prompt", prompt,
		"--output-format", "stream-json", "--verbose"}
	if a.Effort != "" {
		args = append(args, "--effort", a.Effort)
	}
	return args
}

// environ passes on what Claude Code needs to find its login, and nothing else. API
// keys are left out on purpose, so that it can only ever use the subscription.
func environ() []string {
	var env []string
	for _, k := range []string{"PATH", "HOME", "USER", "LOGNAME", "LANG", "LC_ALL", "TMPDIR", "XDG_CONFIG_HOME", "XDG_RUNTIME_DIR",
		"SSL_CERT_FILE", "SSL_CERT_DIR", "NIX_SSL_CERT_FILE", "NODE_EXTRA_CA_CERTS", "HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY",
		"CLAUDE_CODE_OAUTH_TOKEN", "CLAUDE_CONFIG_DIR"} {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// State stops new work before Tyler's plan runs out.
func (a *Adapter) State() server.WorkerState {
	a.mu.Lock()
	defer a.mu.Unlock()
	st := server.WorkerState{Usage: map[string]float64{}, Paused: a.broken}
	names := map[string]string{"five_hour": "five-hour", "seven_day": "weekly"}
	for k, l := range a.limits {
		if !time.Now().Before(l.resets) {
			delete(a.limits, k)
			continue
		}
		st.Usage[k] = l.used
		if a.broken != "" || (!l.hit && l.used < 1-a.Keep) || (st.Until != nil && st.Until.After(l.resets)) {
			continue
		}
		name := names[k]
		if name == "" {
			name = strings.ReplaceAll(k, "_", " ")
		}
		until := l.resets
		st.Until, st.Paused = &until, fmt.Sprintf("%.0f%% of the %s limit is used, and %.0f%% is kept for you", l.used*100, name, a.Keep*100)
	}
	return st
}

// event is a line of Claude Code's output, as far as Balto cares.
type event struct {
	Type    string   `json:"type"`
	Subtype string   `json:"subtype"`
	Tools   []string `json:"tools"`
	Servers []struct {
		Name   string `json:"name"`
		Status string `json:"status"`
	} `json:"mcp_servers"`

	Limits *struct {
		Status  string `json:"status"`
		Type    string `json:"rateLimitType"`
		Resets  int64  `json:"resetsAt"`
		Windows map[string]struct {
			Used   float64 `json:"utilization"`
			Resets int64   `json:"resetsAt"`
			Status string  `json:"status"`
		} `json:"unifiedWindows"`
	} `json:"rate_limit_info"`

	IsError bool    `json:"is_error"`
	Result  string  `json:"result"`
	Cost    float64 `json:"total_cost_usd"`
	Turns   int     `json:"num_turns"`
	Usage   struct {
		Input   int64 `json:"input_tokens"`
		Written int64 `json:"cache_creation_input_tokens"`
		Read    int64 `json:"cache_read_input_tokens"`
		Output  int64 `json:"output_tokens"`
	} `json:"usage"`
}

func (a *Adapter) noteLimits(e event) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.limits == nil {
		a.limits = map[string]limit{}
	}
	for k, w := range e.Limits.Windows {
		a.limits[k] = limit{w.Used, time.Unix(w.Resets, 0), w.Status == "rejected"}
	}
	if e.Limits.Status == "rejected" && e.Limits.Type != "" {
		l := a.limits[e.Limits.Type]
		l.hit, l.resets = true, time.Unix(e.Limits.Resets, 0)
		l.used = max(l.used, 1)
		a.limits[e.Limits.Type] = l
	}
}

func outage(format string, args ...any) error {
	return fmt.Errorf("%w: %s", worker.ErrOutage, fmt.Sprintf(format, args...))
}

func (a *Adapter) Run(ctx context.Context, job server.Job, env worker.Env) (used server.Used, err error) {
	prompt, err := agent.Prompt(job.Duty)
	if err != nil {
		return used, outage("%v", err)
	}
	dir := filepath.Join(a.Dir, "jobs", fmt.Sprint(job.Attempt))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return used, outage("%v", err)
	}
	defer os.RemoveAll(dir)
	files, err := box.OpenFolder(dir)
	if err != nil {
		return used, outage("%v", err)
	}
	defer files.Close()
	if job.Base != "" {
		env.Doing("fetching the code")
		r, w := io.Pipe()
		defer r.Close()
		go func() { w.CloseWithError(env.Files(ctx, w)) }()
		if err := files.Unpack(r); err != nil {
			return used, outage("fetching the code: %v", err)
		}
		io.Copy(io.Discard, r)
	}

	// A socket's path must be short, so it cannot live with the job.
	private, err := os.MkdirTemp("", "balto-")
	if err != nil {
		return used, outage("%v", err)
	}
	defer os.RemoveAll(private)
	socket := filepath.Join(private, "tools")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		return used, outage("%v", err)
	}
	defer listener.Close()

	run, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	finished := make(chan struct{})
	tools := &toolbox{job: job, env: env, files: files, finished: sync.OnceFunc(func() { close(finished) })}
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		context.AfterFunc(run, func() { conn.Close() })
		mcp.Serve(run, conn, agent.Tools(job.Duty), tools.call)
	}()
	go func() { // an agent that has handed in its work has nothing more to do
		select {
		case <-finished:
			select {
			case <-time.After(30 * time.Second):
				stop(errDone)
			case <-run.Done():
			}
		case <-run.Done():
		}
	}()

	program := a.Program
	if program == "" {
		program = "claude"
	}
	cmd := exec.CommandContext(run, program, a.Args(job, prompt, socket)...)
	cmd.Dir, cmd.Env = filepath.Join(a.Dir, "empty"), environ()
	cmd.Stdin = strings.NewReader("Begin. Call get_piece first.")
	// It starts other programs, so stop the whole group.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	var errs strings.Builder
	cmd.Stderr = &capped{&errs, 4000}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return used, outage("%v", err)
	}
	transcript, err := os.OpenFile(filepath.Join(a.Dir, "transcripts", fmt.Sprintf("%d-%s.jsonl", job.Attempt, job.Duty)), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return used, outage("%v", err)
	}
	defer transcript.Close()
	env.Doing("starting")
	if err := cmd.Start(); err != nil {
		return used, outage("cannot start Claude Code: %v", err)
	}

	var last *event
	lines := bufio.NewReader(io.TeeReader(out, transcript))
	for {
		line, readErr := lines.ReadBytes('\n')
		var e event
		if json.Unmarshal(line, &e) == nil {
			switch {
			case e.Type == "system" && e.Subtype == "init":
				if why := strange(e); why != "" {
					a.mu.Lock()
					a.broken = why
					a.mu.Unlock()
					stop(errors.New(why))
				}
			case e.Limits != nil:
				a.noteLimits(e)
			case e.Type == "result":
				last = &e
			}
		}
		if readErr != nil {
			break
		}
	}
	waitErr := cmd.Wait()

	if last != nil {
		used = server.Used{CostUSD: last.Cost, InputTokens: last.Usage.Input + last.Usage.Written, CachedTokens: last.Usage.Read,
			OutputTokens: last.Usage.Output, Turns: last.Turns}
	}
	select {
	case <-finished:
		return used, nil
	default:
	}
	switch cause := context.Cause(run); {
	case ctx.Err() != nil:
		return used, ctx.Err()
	case cause != nil:
		return used, outage("%v", cause)
	case last != nil && !last.IsError:
		return used, nil // it ended by itself, without handing anything in
	case last != nil:
		return used, outage("Claude Code: %s", short(last.Result))
	}
	return used, outage("Claude Code ended unexpectedly (%v): %s", waitErr, short(errs.String()))
}

var errDone = errors.New("done")

// strange says what is wrong with how Claude Code started, or "". If a new version
// ever offers tools of its own in spite of the command line, nothing more is run.
func strange(e event) string {
	for _, t := range e.Tools {
		if !strings.HasPrefix(t, "mcp__balto__") {
			return fmt.Sprintf("Claude Code started with a tool of its own (%s), so Balto will not use it", t)
		}
	}
	if !slices.ContainsFunc(e.Servers, func(s struct {
		Name   string `json:"name"`
		Status string `json:"status"`
	}) bool {
		return s.Name == "balto" && s.Status != "failed"
	}) {
		return "Claude Code could not reach Balto's tools"
	}
	return ""
}

func short(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 300 {
		s = string(r[:300]) + "..."
	}
	return s
}

// capped keeps only the start of what is written.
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

// toolbox answers an agent's tool calls.
type toolbox struct {
	job      server.Job
	env      worker.Env
	files    *box.Folder
	finished func()
}

func (t *toolbox) call(ctx context.Context, tool string, args json.RawMessage) (string, bool) {
	if agent.IsFileTool(tool) {
		text, err := t.file(tool, args)
		if err != nil {
			return err.Error(), true
		}
		return text, false
	}
	if tool != "get_piece" {
		t.env.Doing(strings.ReplaceAll(tool, "_", " "))
	}
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage("{}")
	}
	answer, err := t.env.Call(tool, args)
	if err != nil {
		return "this job is over: " + err.Error(), true
	}
	if !answer.OK {
		return answer.Error.Code + ": " + answer.Error.Message, true
	}
	if agent.Finishes(t.job.Duty, tool) {
		t.finished()
		return "Done. Your job is finished. Stop now.", false
	}
	return string(answer.Result), false
}

func (t *toolbox) file(tool string, args json.RawMessage) (string, error) {
	var in struct {
		Path    string `json:"path"`
		Pattern string `json:"pattern"`
		Regex   string `json:"regex"`
		From    int    `json:"from"`
		Lines   int    `json:"lines"`
	}
	if len(args) > 0 {
		if err := json.Unmarshal(args, &in); err != nil {
			return "", err
		}
	}
	switch tool {
	case "list_files":
		t.env.Doing("looking through the files")
		return t.files.List(in.Path, in.Pattern)
	case "read_file":
		t.env.Doing("reading " + in.Path)
		return t.files.Read(in.Path, in.From, in.Lines)
	}
	t.env.Doing("searching for " + in.Regex)
	return t.files.Search(in.Regex, in.Path, in.Pattern)
}

// Bridge carries tool calls between Claude Code, which started this program, and the worker.
func Bridge(socket string, in io.Reader, out io.Writer) error {
	conn, err := net.Dial("unix", socket)
	if err != nil {
		return err
	}
	defer conn.Close()
	go func() {
		io.Copy(conn, in)
		conn.(*net.UnixConn).CloseWrite()
	}()
	_, err = io.Copy(out, conn)
	return err
}
