package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"balto/internal/box"
	"balto/internal/claude"
	"balto/internal/client"
	"balto/internal/code"
	"balto/internal/kind"
	m "balto/internal/machine"
	"balto/internal/repo"
	"balto/internal/server"
	"balto/internal/store"
	"balto/internal/worker"
)

func dataDir() string {
	if d := os.Getenv("XDG_DATA_HOME"); d != "" {
		return filepath.Join(d, "balto")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "balto")
}

func socketPath() string {
	if p := os.Getenv("BALTO_SOCKET"); p != "" {
		return p
	}
	if d := os.Getenv("XDG_RUNTIME_DIR"); d != "" {
		return filepath.Join(d, "balto", "balto.sock")
	}
	return filepath.Join(dataDir(), "balto.sock")
}

// listenLocal refuses every address but this machine's own, because the worker
// protocol is not encrypted yet.
func listenLocal(addr string) (net.Listener, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return nil, fmt.Errorf("balto listens only on this machine for now; use 127.0.0.1, not %q", host)
	}
	return net.Listen("tcp", addr)
}

// listenSocket opens the operator's socket in a folder that only this user can enter.
func listenSocket(path string) (net.Listener, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	info, err := os.Stat(dir)
	if err != nil {
		return nil, err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s can be opened by other users; its folder must be private (mode 700)", path)
	}
	// Only one server runs per database, but two databases could share this path.
	if c, err := net.DialTimeout("unix", path, time.Second); err == nil {
		c.Close()
		return nil, fmt.Errorf("another server is already using %s", path)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	return l, os.Chmod(path, 0o600)
}

// mark turns a name into one that Docker accepts as a label.
func mark(name string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(name)))[:16]
}

func serve(ctx context.Context, addr string) error {
	dbURL := os.Getenv("BALTO_DATABASE_URL")
	if dbURL == "" {
		var err error
		if dbURL, err = localPostgres(ctx); err != nil {
			return err
		}
	}
	db, err := store.Open(ctx, dbURL)
	if err != nil {
		return err
	}
	defer db.Close()
	if err := db.Migrate(ctx); err != nil {
		return err
	}
	if err := db.BecomeServer(ctx); err != nil {
		return err
	}
	workers, err := listenLocal(addr)
	if err != nil {
		return err
	}
	defer workers.Close()
	operator, err := listenSocket(socketPath())
	if err != nil {
		return err
	}
	defer operator.Close()

	ctx, fail := context.WithCancelCause(ctx)
	defer fail(nil)
	repos := &repo.Store{Dir: filepath.Join(dataDir(), "repos")}
	owner := mark("server " + dataDir())
	if err := box.Clean(ctx, owner); err != nil {
		slog.Warn("cannot clean up old containers; code cannot be tested without Docker", "error", err)
	}
	s := server.New(db, server.Config{Repos: repos, JobLimit: time.Hour, RunLease: 2 * time.Hour,
		Kinds: map[string]kind.Kind{"code": &code.Kind{Repos: repos, Owner: owner, Dir: filepath.Join(dataDir(), "testing")}}})
	if err := s.Recover(ctx); err != nil {
		return err
	}
	if err := s.Fetch(ctx); err != nil {
		slog.Error("cannot fetch every repository", "error", err)
	}
	servers := []*http.Server{}
	for l, h := range map[net.Listener]http.Handler{workers: s.WorkerHandler(), operator: s.OperatorHandler()} {
		hs := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
		servers = append(servers, hs)
		go func() { fail(hs.Serve(l)) }()
	}
	go func() {
		if err := db.HoldLock(ctx); err != nil {
			fail(err)
		}
	}()
	slog.Info("balto is running", "workers", workers.Addr().String(), "socket", socketPath())
	s.Loop(ctx, time.Second, 200*time.Millisecond)

	end, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, hs := range servers {
		hs.Shutdown(end)
	}
	if err := context.Cause(ctx); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

// localPostgres starts Balto's own Postgres in Docker, or finds it running.
func localPostgres(ctx context.Context) (string, error) {
	// Each data folder has a database of its own, so that a second Balto, such as one
	// that is being worked on, never touches the first one's.
	name := "balto-postgres"
	if home, err := os.UserHomeDir(); err != nil || dataDir() != filepath.Join(home, ".local", "share", "balto") {
		name += "-" + mark(dataDir())
	}
	docker := func(args ...string) (string, error) {
		out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("docker %s: %s", args[0], strings.TrimSpace(string(out)))
		}
		return strings.TrimSpace(string(out)), nil
	}
	if err := os.MkdirAll(dataDir(), 0o700); err != nil {
		return "", err
	}
	// The password goes to Docker in a file, since a command line can be read by every user.
	envFile := filepath.Join(dataDir(), "postgres.env")
	b, err := os.ReadFile(envFile)
	if errors.Is(err, os.ErrNotExist) {
		b = []byte("POSTGRES_PASSWORD=" + rand.Text() + "\n")
		err = os.WriteFile(envFile, b, 0o600)
	}
	if err != nil {
		return "", err
	}
	password := strings.TrimSpace(strings.TrimPrefix(string(b), "POSTGRES_PASSWORD="))
	if _, err := docker("container", "inspect", name); err == nil {
		_, err = docker("start", name)
		if err != nil {
			return "", err
		}
	} else {
		slog.Info("starting Postgres in Docker", "container", name)
		if _, err := docker("run", "-d", "--name", name, "--env-file", envFile, "-p", "127.0.0.1::5432",
			"-v", name+"-data:/var/lib/postgresql", "postgres:18"); err != nil {
			return "", err
		}
	}
	port, err := docker("port", name, "5432/tcp")
	if err != nil {
		return "", err
	}
	host, _, _ := strings.Cut(port, "\n")
	u := (&url.URL{Scheme: "postgres", User: url.UserPassword("postgres", password), Host: host, Path: "/postgres"}).String()
	for range 60 {
		c, cancel := context.WithTimeout(ctx, 2*time.Second)
		var db *store.DB
		if db, err = store.Open(c, u); err == nil {
			db.Close()
			cancel()
			return u, nil
		}
		cancel()
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return "", fmt.Errorf("the Postgres in Docker did not become ready: %w", err)
}

type workerConfig struct {
	Server   string    `json:"server"`
	Token    string    `json:"token"`
	Slots    int       `json:"slots"`
	Models   []m.Model `json:"models"`
	Scenario string    `json:"scenario"` // rules that make the fake agent go wrong
	ThinkMS  int       `json:"think_ms"` // how long the fake agent pretends to think
	PollMS   int       `json:"poll_ms"`  // how often it asks for work; default 1000

	Agent  string `json:"agent"`               // fake, or claude for Claude Code
	Effort string `json:"effort"`              // for Claude Code: low, medium, high, xhigh or max
	Keep   *int   `json:"keep_for_me_percent"` // how much of each usage limit to leave alone; default 30
}

func runWorker(ctx context.Context, path string) error {
	c := workerConfig{Server: "http://127.0.0.1:7117", Slots: 4}
	if err := readJSON(path, &c); err != nil {
		return err
	}
	if t := os.Getenv("BALTO_WORKER_TOKEN"); t != "" {
		c.Token = t
	}
	if c.Scenario != "" && !filepath.IsAbs(c.Scenario) {
		c.Scenario = filepath.Join(filepath.Dir(path), c.Scenario)
	}
	var adapter worker.Adapter
	switch c.Agent {
	case "", "fake":
		c.Agent = "fake"
		fake, err := worker.LoadFake(c.Scenario)
		if err != nil {
			return err
		}
		fake.Think, fake.Retry = time.Duration(c.ThinkMS)*time.Millisecond, 200*time.Millisecond
		adapter = fake
	case "claude":
		self, err := os.Executable()
		if err != nil {
			return err
		}
		keep := 30
		if c.Keep != nil {
			keep = *c.Keep
		}
		if keep < 0 || keep > 100 {
			return fmt.Errorf("%s: keep_for_me_percent is from 0 to 100", path)
		}
		a := &claude.Adapter{Self: self, Owner: mark("worker " + c.Token), Dir: filepath.Join(dataDir(), "claude"), Effort: c.Effort, Keep: float64(keep) / 100}
		if err := a.Prepare(ctx); err != nil {
			return err
		}
		adapter = a
	default:
		return fmt.Errorf("%s: an agent is fake or claude, not %q", path, c.Agent)
	}
	w := &worker.Worker{Client: &client.Client{Base: c.Server, Token: c.Token, HTTP: &http.Client{}}, Models: c.Models, Adapter: adapter, Slots: c.Slots, Poll: time.Duration(c.PollMS) * time.Millisecond}
	slog.Info("worker starting", "server", c.Server, "agent", c.Agent, "slots", c.Slots)
	return w.Run(ctx)
}
