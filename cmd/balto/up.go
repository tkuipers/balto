package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"balto/internal/client"
	"balto/internal/server"
)

// listenAddr is where the server listens for workers when balto starts it itself.
func listenAddr() string {
	if a := os.Getenv("BALTO_LISTEN"); a != "" {
		return a
	}
	return "127.0.0.1:7117"
}

func reachable(ctx context.Context) (st server.Status, ok bool) {
	c, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return st, client.Socket(socketPath()).Call(c, "/op/status", server.Empty{}, &st) == nil
}

// background starts this program again with other arguments, so that it goes on
// when the terminal is closed. What it prints goes to a log in the data folder.
func background(name string, env []string, args ...string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	log, err := os.OpenFile(filepath.Join(dataDir(), name+".log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer log.Close()
	cmd := exec.Command(self, args...)
	cmd.Stdout, cmd.Stderr, cmd.Env = log, log, append(os.Environ(), env...)
	cmd.Dir = dataDir()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	pid := cmd.Process.Pid
	go cmd.Wait()
	return os.WriteFile(filepath.Join(dataDir(), name+".pid"), []byte(strconv.Itoa(pid)), 0o600)
}

// lastLines returns the end of a background program's log, for when it did not start.
func lastLines(name string) string {
	b, _ := os.ReadFile(filepath.Join(dataDir(), name+".log"))
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	return strings.Join(lines[max(0, len(lines)-5):], "\n")
}

// up makes sure that a server and a worker are running, and that the folder the
// user is in is a project. It returns that project's name, or "" with the reason
// why the folder cannot be one.
func up(ctx context.Context, out io.Writer) (project, note string, err error) {
	if err := os.MkdirAll(dataDir(), 0o700); err != nil {
		return "", "", err
	}
	// Two terminals may do this at the same moment.
	lock, err := os.OpenFile(filepath.Join(dataDir(), "up.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return "", "", err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return "", "", err
	}
	st, ok := reachable(ctx)
	if !ok {
		fmt.Fprintln(out, "Starting Balto.")
		if err := background("serve", nil, "serve", "--listen", listenAddr()); err != nil {
			return "", "", err
		}
		for end := time.Now().Add(3 * time.Minute); !ok; st, ok = reachable(ctx) {
			if time.Now().After(end) || ctx.Err() != nil {
				return "", "", fmt.Errorf("the server did not start:\n%s", lastLines("serve"))
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	if err := ensureWorker(ctx, st); err != nil {
		return "", "", err
	}
	project, note, err = adopt(ctx)
	return
}

// ensureWorker starts a worker on this machine, unless one is connected already.
func ensureWorker(ctx context.Context, st server.Status) error {
	// The worker's name and token are kept, and made again if the server does not know them.
	kept := filepath.Join(dataDir(), "worker.token")
	name, token := "", ""
	if b, err := os.ReadFile(kept); err == nil {
		name, token, _ = strings.Cut(strings.TrimSpace(string(b)), "\n")
	}
	for _, w := range st.Workers {
		// This machine's own worker still counts as connected for a moment after it was stopped.
		if w.Live && (w.Name != name || running("worker") != 0) {
			return nil
		}
	}
	known := false
	for _, w := range st.Workers {
		known = known || (w.Name == name && !w.Revoked)
	}
	if !known || token == "" {
		host, _ := os.Hostname()
		name = strings.ToLower(fmt.Sprintf("%s-%s", host, rand.Text()[:4]))
		var r server.TokenReply
		if err := op(ctx, "/op/worker/add", server.NameRequest{Name: name}, &r); err != nil {
			return err
		}
		token = r.Token
		if err := os.WriteFile(kept, []byte(name+"\n"+token+"\n"), 0o600); err != nil {
			return err
		}
	}
	c := map[string]any{"server": "http://" + listenAddr(), "agent": "claude", "slots": 3, "models": []map[string]string{
		{"name": "claude-opus-5-5", "family": "claude", "strength": "strong"},
		{"name": "claude-sonnet-5-5", "family": "claude", "strength": "cheap"}}}
	if os.Getenv("BALTO_WORKER_AGENT") == "fake" { // scripted agents, for trying Balto out for free
		c["agent"], c["models"] = "fake", []map[string]string{
			{"name": "a-strong", "family": "a", "strength": "strong"}, {"name": "b-strong", "family": "b", "strength": "strong"},
			{"name": "a-cheap", "family": "a", "strength": "cheap"}}
	}
	b, _ := json.MarshalIndent(c, "", "  ")
	config := filepath.Join(dataDir(), "worker.json")
	if err := os.WriteFile(config, b, 0o600); err != nil {
		return err
	}
	if err := background("worker", []string{"BALTO_WORKER_TOKEN=" + token}, "worker", "--config", config); err != nil {
		return err
	}
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end) && ctx.Err() == nil; time.Sleep(200 * time.Millisecond) {
		if now, ok := reachable(ctx); ok {
			for _, w := range now.Workers {
				if w.Name == name && w.Live {
					return nil
				}
			}
		}
	}
	return fmt.Errorf("the worker did not connect:\n%s", lastLines("worker"))
}

func git(dir string, args ...string) (string, error) {
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).Output()
	return strings.TrimSpace(string(out)), err
}

// adopt makes the repository that the user is in a project, if it is not one yet.
func adopt(ctx context.Context) (project, note string, err error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", "", err
	}
	top, err := git(dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", "this folder is not a Git repository, so Balto cannot work in it; run git init and make a first commit", nil
	}
	if top, err = filepath.EvalSymlinks(top); err != nil {
		return "", "", err
	}
	if _, err := git(top, "rev-parse", "--verify", "--quiet", "HEAD^{commit}"); err != nil {
		return "", "this repository has no commit yet; make a first one, and Balto can work in it", nil
	}
	trunk, err := git(top, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		return "", "no branch is checked out here, so Balto does not know where to land work", nil
	}
	var o server.Overview
	if err := op(ctx, "/op/overview", server.Empty{}, &o); err != nil {
		return "", "", err
	}
	for _, p := range o.Projects {
		if p.Repo == top {
			return p.Name, "", nil
		}
	}
	name := filepath.Base(top)
	for n := 2; ; n++ {
		err := op(ctx, "/op/project/create", server.ProjectRequest{Name: name, Repo: top, Trunk: trunk}, &server.IDReply{})
		var refused *server.Error
		if errors.As(err, &refused) && refused.Code == "exists" && n < 50 {
			name = fmt.Sprintf("%s-%d", filepath.Base(top), n)
			continue
		}
		return name, "", err
	}
}

// running returns the process of the server or the worker that up started, or 0
// if it is gone.
func running(name string) int {
	b, err := os.ReadFile(filepath.Join(dataDir(), name+".pid"))
	if err != nil {
		return 0
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	// The number may belong to another program by now.
	line, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if pid > 0 && strings.Contains(string(line), "\x00"+name) {
		return pid
	}
	return 0
}

// down stops the server and the worker that up started.
func down(out io.Writer) error {
	for _, name := range []string{"worker", "serve"} {
		file := filepath.Join(dataDir(), name+".pid")
		if _, err := os.Stat(file); err != nil {
			continue
		}
		if pid := running(name); pid != 0 {
			syscall.Kill(pid, syscall.SIGINT)
			for end := time.Now().Add(40 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
				if syscall.Kill(pid, 0) != nil {
					break
				}
			}
			fmt.Fprintf(out, "stopped the %s\n", map[string]string{"worker": "worker", "serve": "server"}[name])
		}
		os.Remove(file)
	}
	return nil
}
