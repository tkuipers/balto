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
	"testing"
	"time"

	"balto/internal/pgtest"
	"balto/internal/server"
)

type cli struct {
	*testing.T
	bin, dir string
	env      []string
}

func newCLI(t *testing.T) *cli {
	c := &cli{T: t, dir: t.TempDir()}
	c.bin = filepath.Join(c.dir, "balto")
	if out, err := exec.Command("go", "build", "-race", "-o", c.bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	// A socket's path must be short, and t.TempDir is not.
	sock, err := os.MkdirTemp("", "balto")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sock) })
	c.env = append(os.Environ(), "BALTO_DATABASE_URL="+pgtest.URL(t), "BALTO_SOCKET="+filepath.Join(sock, "s", "balto.sock"))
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

// The commands work as the plan shows them, while the server and the worker are
// killed at random moments.
func TestCommandsSurviveKills(t *testing.T) {
	kills := 10
	if os.Getenv("BALTO_RANDOM_RUNS") != "" {
		kills = 50
	}
	c := newCLI(t)
	addr := freePort(t)
	serve := c.process("serve", "--listen", addr)
	token := c.do("worker", "add", "laptop")
	work := c.process("worker", "--config", c.write("worker.json", map[string]any{
		"server": "http://" + addr, "token": token, "slots": 4, "think_ms": 50,
		"models": []map[string]string{{"name": "a1", "family": "a", "strength": "cheap"}, {"name": "b1", "family": "b", "strength": "strong"}}}))
	c.do("project", "create", "demo")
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
	start := func() {
		var run, piece int64
		if _, err := fmt.Sscanf(c.do("run", "start", "demo", spec), "run %d, piece %d", &run, &piece); err != nil {
			t.Fatal(err)
		}
		pieces = append(pieces, piece)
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
	for _, args := range [][]string{nil, {"nonsense"}, {"run", "start", "p"}, {"piece"}, {"worker"}} {
		if err := run(context.Background(), args, os.Stdout); err != errUsage {
			t.Errorf("%v: %v", args, err)
		}
	}
	// An escape character, and the one-character form of an escape sequence's start.
	if got := clean("a" + string(rune(0x1b)) + "[2Jb" + string(rune(0x9b)) + "c"); got != "a [2Jb c" {
		t.Errorf("%q", got)
	}
}
