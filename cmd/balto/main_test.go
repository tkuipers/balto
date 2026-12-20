package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"balto/internal/server"
	"balto/internal/testkit"
)

type cli struct {
	*testing.T
	bin, dir string
	env      []string
}

// built builds the program once for all tests.
var built = sync.OnceValues(func() (string, error) {
	dir, err := os.MkdirTemp("", "balto-bin")
	if err != nil {
		return "", err
	}
	bin := filepath.Join(dir, "balto")
	args := []string{"build", "-o", bin, "."}
	if raceDetector { // as the tests themselves are run
		args = []string{"build", "-race", "-o", bin, "."}
	}
	if out, err := exec.Command("go", args...).CombinedOutput(); err != nil {
		return "", fmt.Errorf("%v %s", err, out)
	}
	return bin, nil
})

func newCLI(t *testing.T) *cli {
	t.Parallel() // each has a database, a socket and ports of its own
	c := &cli{T: t, dir: t.TempDir()}
	var err error
	if c.bin, err = built(); err != nil {
		t.Fatal(err)
	}
	// A socket's path must be short, and t.TempDir is not.
	sock, err := os.MkdirTemp("", "balto")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sock) })
	c.env = append(os.Environ(), "XDG_DATA_HOME="+filepath.Join(c.dir, "data"), "BALTO_SOCKET="+filepath.Join(sock, "s", "balto.sock"))
	return c
}

func (c *cli) try(args ...string) (string, error) {
	cmd := exec.Command(c.bin, args...)
	cmd.Env = c.env
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func (c *cli) do(args ...string) string {
	c.Helper()
	var out string
	var err error
	for range 100 {
		if out, err = c.try(args...); err == nil || !strings.Contains(out, "cannot reach the server") {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		c.Fatalf("balto %s: %s", strings.Join(args, " "), out)
	}
	return out
}

// process is a command that can be killed and started again.
type process struct {
	c    *cli
	args []string
	cmd  *exec.Cmd
	log  *os.File
}

func (c *cli) process(args ...string) *process {
	log, err := os.Create(filepath.Join(c.dir, args[0]+".log"))
	if err != nil {
		c.Fatal(err)
	}
	p := &process{c: c, args: args, log: log}
	p.start()
	c.Cleanup(func() {
		p.kill()
		b, _ := os.ReadFile(log.Name())
		if strings.Contains(string(b), "DATA RACE") || c.Failed() {
			c.Errorf("%s log:\n%s", args[0], b[max(0, len(b)-6000):])
		}
	})
	return p
}

func (p *process) start() {
	p.cmd = exec.Command(p.c.bin, p.args...)
	p.cmd.Env, p.cmd.Stdout, p.cmd.Stderr = p.c.env, p.log, p.log
	if err := p.cmd.Start(); err != nil {
		p.c.Fatal(err)
	}
}

func (p *process) kill() { p.cmd.Process.Kill(); p.cmd.Wait() }

func (c *cli) write(name string, v any) string {
	b, _ := json.Marshal(v)
	path := filepath.Join(c.dir, name)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		c.Fatal(err)
	}
	return path
}

func freePort(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

// In a repository, one command starts everything and makes the folder a project.
func TestUp(t *testing.T) {
	c := newCLI(t)
	c.env = append(c.env, "XDG_DATA_HOME="+filepath.Join(c.dir, "data"), "BALTO_LISTEN="+freePort(t), "BALTO_WORKER_AGENT=fake")
	in := func(dir string, args ...string) (string, error) {
		cmd := exec.Command(c.bin, args...)
		cmd.Env, cmd.Dir = c.env, dir
		out, err := cmd.Output()
		return strings.TrimSpace(string(out)), err
	}
	t.Cleanup(func() { in(c.dir, "down") })
	plain := filepath.Join(c.dir, "plain")
	repo := filepath.Join(c.dir, "words")
	for _, dir := range []string{plain, repo} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init", "-q", "-b", "trunk"}, {"-c", "user.name=u", "-c", "user.email=u@u", "commit", "-q", "--allow-empty", "-m", "first"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Env = repo, append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
	}
	if out, err := in(plain, "up"); err == nil {
		t.Fatalf("a folder that is no repository became a project: %s", out)
	}
	for range 2 { // the second time, everything is there already
		if out, err := in(repo, "up"); err != nil || out != "words" {
			t.Fatalf("%q %v", out, err)
		}
	}
	if out := c.do("status"); strings.Count(out, ": connected") != 1 {
		t.Fatalf("not exactly one worker: %s", out)
	}
	if out, err := in(repo, "down"); err != nil || !strings.Contains(out, "stopped the server") || !strings.Contains(out, "stopped the worker") {
		t.Fatalf("%q %v", out, err)
	}
	if out, err := c.try("status"); err == nil {
		t.Fatalf("still running: %s", out)
	}
}

// The commands work as the plan shows them, while the server and the worker are
// killed at random moments.
func TestCommandsSurviveKills(t *testing.T) {
	kills := 3
	if testkit.Thorough() {
		kills = 50
	}
	c := newCLI(t)
	addr := freePort(t)
	serve := c.process("serve", "--listen", addr)
	token := c.do("worker", "add", "laptop")
	work := c.process("worker", "--config", c.write("worker.json", map[string]any{
		"server": "http://" + addr, "token": token, "slots": 4, "poll_ms": 20, "think_ms": 50,
		"models": []map[string]string{{"name": "a1", "family": "a", "strength": "cheap"}, {"name": "b1", "family": "b", "strength": "strong"}}}))
	spec := c.write("spec.json", map[string]any{"title": "Double", "requirements": []map[string]any{
		{"text": "doubles 1=2 2=4"}, {"text": "is clear", "judged": true}}})

	state := func(piece int64) server.PieceDetail {
		var d server.PieceDetail
		if err := json.Unmarshal([]byte(c.do("piece", fmt.Sprint(piece), "--json")), &d); err != nil {
			t.Fatal(err)
		}
		return d
	}
	pieces := []int64{}
	started := 0
	start := func() { // each in a project of its own, so that none is a change to another
		started++
		name := fmt.Sprint("demo", started)
		c.do("project", "create", name)
		c.do("plan", name, "--from", spec, "--yes")
	}
	goals := func() (ids []int64) {
		var st server.Status
		if err := json.Unmarshal([]byte(c.do("status", "--json")), &st); err != nil {
			t.Fatal(err)
		}
		for _, p := range st.Pieces {
			if !strings.HasPrefix(p.Title, "planning: ") {
				ids = append(ids, p.Piece)
			} else if p.State == "stuck" {
				c.do("piece", "retry", fmt.Sprint(p.Piece))
			}
		}
		return
	}
	for k := range kills {
		if k%5 == 0 {
			start()
		}
		time.Sleep(time.Duration(rand.IntN(900)) * time.Millisecond)
		p := []*process{serve, work}[rand.IntN(2)]
		p.kill()
		p.start()
	}
	start()
	for end := time.Now().Add(4 * time.Minute); len(pieces) < started; time.Sleep(300 * time.Millisecond) {
		if pieces = goals(); time.Now().After(end) {
			t.Fatalf("%d of %d conversations were handed over", len(pieces), started)
		}
	}
	for _, id := range pieces {
		for end := time.Now().Add(4 * time.Minute); ; time.Sleep(300 * time.Millisecond) {
			d := state(id)
			if d.State == "accepted" {
				break
			}
			// Enough lost workers use up a role's attempts, which is what Stuck is for.
			if d.State == "stuck" {
				c.do("piece", "retry", fmt.Sprint(id), "try", "again")
			}
			if time.Now().After(end) {
				t.Fatalf("piece %d is still %s", id, d.State)
			}
		}
	}
	if out := c.do("status"); !strings.Contains(out, "accepted") || !strings.Contains(out, "worker laptop: connected") {
		t.Error(out)
	}
	if out := c.do("piece", fmt.Sprint(pieces[len(pieces)-1])); !strings.Contains(out, "landing passed -> accepted") {
		t.Error(out)
	}
	if out, err := c.try("serve", "--listen", freePort(t)); err == nil || !strings.Contains(out, "another Balto server") {
		t.Errorf("a second server: %s", out)
	}
}

// Both ways of planning, through the commands, with the server killed before every one.
func TestPlanningSurvivesKills(t *testing.T) {
	c := newCLI(t)
	addr := freePort(t)
	serve := c.process("serve", "--listen", addr)
	token := c.do("worker", "add", "laptop")
	c.process("worker", "--config", c.write("worker.json", map[string]any{
		"server": "http://" + addr, "token": token, "slots": 4, "poll_ms": 20,
		"models": []map[string]string{{"name": "a1", "family": "a", "strength": "cheap"}, {"name": "b1", "family": "b", "strength": "strong"}}}))
	// The server is killed before every command, or before every third to be quick.
	every, n := 3, 0
	if testkit.Thorough() {
		every = 1
	}
	do := func(args ...string) string {
		t.Helper()
		if n++; n%every == 0 {
			serve.kill()
			serve.start()
		}
		return c.do(args...)
	}
	expect := func(out string, words ...string) {
		t.Helper()
		for _, w := range words {
			if !strings.Contains(out, w) {
				t.Fatalf("%q is missing from:\n%s", w, out)
			}
		}
	}
	waitFor := func(words string, args ...string) {
		t.Helper()
		for end := time.Now().Add(time.Minute); !strings.Contains(c.do(args...), words); time.Sleep(200 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%v never showed %q:\n%s", args, words, c.do(args...))
			}
		}
	}

	do("project", "create", "demo")
	expect(do("plan", "demo", "--say", "a converter please"), "planner", "cases")
	expect(do("plan", "demo", "--say", "small: 1=I 5=V"), "Added that")
	expect(do("needs"), "waiting for your reply")
	expect(do("plan", "demo", "--say", "judged: is easy to read; that's all"), "ready")
	expect(do("plan", "demo", "--spec"), "1. small: 1=I 5=V", "2. is easy to read", "found nothing unclear")
	if out, err := c.try("plan", "demo", "--sign-off", "--version", "1"); err == nil {
		t.Fatalf("signed off an old version: %s", out)
	}
	do("plan", "demo", "--sign-off", "--version", "2")
	waitFor("accepted", "status")

	// A change to the finished project.
	expect(do("plan", "demo", "--say", "large: 50=L; that's all"), "ready")
	do("plan", "demo", "--sign-off", "--version", "1")
	waitFor("add", "changes", "demo")
	expect(do("changes", "demo"), "add", "keep")
	waitFor("You signed this off", "plan", "demo", "--spec")
	waitFor("run 2", "status")
	for end := time.Now().Add(time.Minute); strings.Count(c.do("status"), "accepted") != 2; time.Sleep(200 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal(c.do("status"))
		}
	}
	expect(do("needs"), "Nothing needs you")
}

// The conversation as it is typed.
func TestTalking(t *testing.T) {
	c := newCLI(t)
	addr := freePort(t)
	c.process("serve", "--listen", addr)
	token := c.do("worker", "add", "laptop")
	c.process("worker", "--config", c.write("worker.json", map[string]any{
		"server": "http://" + addr, "token": token, "models": []map[string]string{{"name": "a1", "family": "a", "strength": "strong"}}}))
	c.do("project", "create", "demo")
	typed := func(lines ...string) string {
		cmd := exec.Command(c.bin, "plan", "demo")
		cmd.Env, cmd.Stdin = c.env, strings.NewReader(strings.Join(lines, "\n")+"\n")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return string(out)
	}
	if out := typed("small: 1=I", "/spec", "/leave"); !strings.Contains(out, "What do you want") || !strings.Contains(out, "version 1, by the planner") || !strings.Contains(out, "Continue any time") {
		t.Fatal(out)
	}
	if out := typed("that's all", "/sign-off", "n", "/sign-off", "y"); !strings.Contains(out, "     you  small: 1=I") || !strings.Contains(out, "found nothing unclear") || !strings.Contains(out, "This conversation is over") {
		t.Fatal(out)
	}
}

func TestRefusals(t *testing.T) {
	if _, err := listenLocal("0.0.0.0:0"); err == nil {
		t.Error("listened on every address")
	}
	if _, err := listenLocal("localhost:0"); err == nil {
		t.Error("took a name, which could point anywhere")
	}
	dir := t.TempDir()
	os.Chmod(dir, 0o755)
	if _, err := listenSocket(filepath.Join(dir, "s")); err == nil {
		t.Error("opened a socket in a folder that others can enter")
	}
	for _, args := range [][]string{nil, {"nonsense"}, {"run", "pause"}, {"piece"}, {"worker"}, {"plan"}, {"changes"}} {
		if err := run(context.Background(), args, os.Stdout); err != errUsage {
			t.Errorf("%v: %v", args, err)
		}
	}
	// An escape character, and the one-character form of an escape sequence's start.
	if got := clean("a" + string(rune(0x1b)) + "[2Jb" + string(rune(0x9b)) + "c"); got != "a [2Jb c" {
		t.Errorf("%q", got)
	}
}

// A split run, as the commands show it.
func TestTree(t *testing.T) {
	c := newCLI(t)
	addr := freePort(t)
	c.process("serve", "--listen", addr)
	token := c.do("worker", "add", "laptop")
	c.process("worker", "--config", c.write("worker.json", map[string]any{
		"server": "http://" + addr, "token": token, "slots": 4, "poll_ms": 20, "scenario": c.write("split.json", map[string]any{"rules": []map[string]string{{"duty": "design", "do": "split"}}}),
		"models": []map[string]string{{"name": "a1", "family": "a", "strength": "cheap"}, {"name": "b1", "family": "b", "strength": "strong"}}}))
	c.do("project", "create", "demo")
	c.do("plan", "demo", "--from", c.write("spec.json", map[string]any{"title": "Two", "requirements": []map[string]any{
		{"text": "first 1=2"}, {"text": "second 3=4"}}}), "--yes")
	var st server.Status
	json.Unmarshal([]byte(c.do("status", "--json")), &st)
	run := fmt.Sprint(st.Pieces[0].Run)
	var lines []server.TreeLine
	for end := time.Now().Add(3 * time.Minute); len(lines) == 0 || lines[0].State != "accepted"; time.Sleep(300 * time.Millisecond) {
		out, err := c.try("tree", run, "--json")
		if err == nil {
			json.Unmarshal([]byte(out), &lines)
		}
		if time.Now().After(end) {
			t.Fatalf("not finished: %s", out)
		}
	}
	want := fmt.Sprintf("piece %d  accepted  Two\n  piece %d  accepted  Two, part 1\n  piece %d  accepted  Two, part 2  (after %d)",
		lines[0].Piece, lines[1].Piece, lines[2].Piece, lines[1].Piece)
	if out := c.do("tree", run); out != want {
		t.Fatalf("got\n%s\nwant\n%s", out, want)
	}
	if out := c.do("piece", fmt.Sprint(lines[0].Piece)); !strings.Contains(out, "split, because") || !strings.Contains(out, fmt.Sprintf("piece %d  accepted", lines[1].Piece)) {
		t.Fatal(out)
	}
	if out := c.do("piece", fmt.Sprint(lines[2].Piece)); !strings.Contains(out, fmt.Sprintf("part of piece %d", lines[0].Piece)) || !strings.Contains(out, fmt.Sprintf("after %d", lines[1].Piece)) {
		t.Fatal(out)
	}
}
