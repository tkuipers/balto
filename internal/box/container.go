package box

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// Label marks every container and network that Balto makes, with the name of
// whoever made it, so that it can clean up after itself and nobody else.
const Label = "balto.owner"

// Spec is a container to start. It never has a way to the internet.
type Spec struct {
	Owner    string
	Image    string
	Dir      string // the job's files, at /work
	Writable bool
	Env      map[string]string
	Services []Service
	Volumes  []string          // folders of the image that can be written to, and are thrown away afterwards
	Kept     map[string]string // folders that can be written to and are kept, by the name of the volume that holds each
	Memory   string            // default 4g
	CPUs     string            // default 4
}

// Service runs beside a container, which can reach it by its name.
type Service struct {
	Name  string
	Image string
	Env   map[string]string
	Args  []string
	Ready []string // a command in it that succeeds once it is ready
}

type Container struct {
	mu       sync.Mutex // commands may run side by side, and one that takes too long closes the container
	id       string
	network  string
	services []string
}

func docker(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "docker", args...)
	var out, errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errs
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("docker %s: %s", args[0], strings.TrimSpace(errs.String()+" "+err.Error()))
	}
	return strings.TrimSpace(out.String()), nil
}

// harden is what every container that runs an agent's code gets.
func harden(s Spec) []string {
	if s.Memory == "" {
		s.Memory = "4g"
	}
	if s.CPUs == "" {
		s.CPUs = "4"
	}
	mount := "type=bind,source=" + s.Dir + ",target=/work"
	if !s.Writable {
		mount += ",readonly"
	}
	args := []string{"--label", Label + "=" + s.Owner, "--init", "--cap-drop", "ALL", "--security-opt", "no-new-privileges",
		"--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()), "--read-only", "--tmpfs", "/tmp:exec,size=4g,mode=1777",
		"--memory", s.Memory, "--memory-swap", s.Memory, "--cpus", s.CPUs, "--pids-limit", "1024",
		"--mount", mount, "--workdir", "/work", "--env", "HOME=/tmp", "--entrypoint", "sleep"}
	for k, v := range s.Env {
		args = append(args, "--env", k+"="+v)
	}
	for _, v := range s.Volumes {
		args = append(args, "--mount", "type=volume,target="+v)
	}
	for name, v := range s.Kept {
		args = append(args, "--mount", "type=volume,source="+name+",target="+v)
	}
	return args
}

// Start starts a container that waits for commands.
func Start(ctx context.Context, s Spec) (c *Container, err error) {
	c = &Container{}
	defer func() {
		if err != nil {
			c.Close()
			c = nil
		}
	}()
	net := []string{"--network", "none"}
	if len(s.Services) > 0 {
		name := "balto-" + strings.ToLower(rand.Text())[:12]
		if _, err = docker(ctx, "network", "create", "--internal", "--label", Label+"="+s.Owner, name); err != nil {
			return
		}
		c.network, net = name, []string{"--network", name}
		for _, v := range s.Services {
			args := []string{"run", "--detach", "--label", Label + "=" + s.Owner, "--network", name, "--network-alias", v.Name,
				"--security-opt", "no-new-privileges", "--memory", "2g", "--pids-limit", "1024"}
			for k, x := range v.Env {
				args = append(args, "--env", k+"="+x)
			}
			var id string
			if id, err = docker(ctx, append(append(args, v.Image), v.Args...)...); err != nil {
				return
			}
			c.services = append(c.services, id)
			if err = ready(ctx, id, v); err != nil {
				return
			}
		}
	}
	for name := range s.Kept {
		if err = keep(ctx, name, s.Image); err != nil {
			return
		}
	}
	args := append([]string{"run", "--detach"}, net...)
	args = append(append(args, harden(s)...), s.Image, "infinity")
	c.id, err = docker(ctx, args...)
	return
}

var keeping sync.Mutex

// keep makes a volume that is kept, if there is none by that name yet. A new
// volume belongs to root, and the commands run as somebody else, so it is opened
// to everybody once.
func keep(ctx context.Context, name, image string) error {
	keeping.Lock()
	defer keeping.Unlock()
	if _, err := docker(ctx, "volume", "inspect", name); err == nil {
		return nil
	}
	if _, err := docker(ctx, "volume", "create", "--label", "balto.kept=true", name); err != nil {
		return err
	}
	_, err := docker(ctx, "run", "--rm", "--user", "0", "--network", "none", "--entrypoint", "chmod",
		"--mount", "type=volume,source="+name+",target=/kept", image, "1777", "/kept")
	if err != nil {
		docker(ctx, "volume", "rm", name)
	}
	return err
}

func ready(ctx context.Context, id string, v Service) error {
	if len(v.Ready) == 0 {
		return nil
	}
	var err error
	for range 120 {
		if _, err = docker(ctx, append([]string{"exec", id}, v.Ready...)...); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return fmt.Errorf("%s did not become ready: %w", v.Name, err)
}

// Result is how a command in a container ended.
type Result struct {
	Output   string // both streams; the middle is left out if it is long
	Exit     int
	TimedOut bool
}

// Exec runs a command. After the limit, the whole container is stopped, since
// there is no other way to be sure that nothing it started goes on.
func (c *Container) Exec(ctx context.Context, limit time.Duration, maxOutput int, args ...string) (Result, error) {
	out := &middle{limit: maxOutput}
	r, err := c.Stream(ctx, limit, out, out, args...)
	r.Output = out.String()
	return r, err
}

// Stream is Exec for output that is read as it comes.
func (c *Container) Stream(ctx context.Context, limit time.Duration, out, errs io.Writer, args ...string) (r Result, err error) {
	run, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	c.mu.Lock()
	id := c.id
	c.mu.Unlock()
	cmd := exec.CommandContext(run, "docker", append([]string{"exec", id}, args...)...)
	cmd.WaitDelay = 5 * time.Second
	cmd.Stdout, cmd.Stderr = out, errs
	err = cmd.Run()
	if run.Err() != nil {
		c.Close()
		if ctx.Err() != nil {
			return r, ctx.Err()
		}
		r.TimedOut, r.Exit = true, -1
		return r, nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if r.Exit = exit.ExitCode(); r.Exit >= 125 && r.Exit <= 127 {
			if _, err := docker(ctx, "inspect", "--format", "{{.State.Running}}", id); err != nil {
				return r, err // Docker failed, not the command
			}
		}
		return r, nil
	}
	return r, err
}

// Close removes the container, its services and its network.
func (c *Container) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, id := range append(c.services, c.id) {
		if id != "" {
			docker(ctx, "rm", "--force", "--volumes", id)
		}
	}
	if c.network != "" {
		docker(ctx, "network", "rm", c.network)
	}
	c.id, c.services, c.network = "", nil, ""
}

// Clean removes whatever an owner left behind when it was killed.
func Clean(ctx context.Context, owner string) error {
	filter := "label=" + Label + "=" + owner
	left, err := docker(ctx, "ps", "--all", "--quiet", "--filter", filter)
	if err != nil {
		return err
	}
	if ids := strings.Fields(left); len(ids) > 0 {
		if _, err := docker(ctx, append([]string{"rm", "--force", "--volumes"}, ids...)...); err != nil {
			return err
		}
	}
	if left, err = docker(ctx, "network", "ls", "--quiet", "--filter", filter); err != nil {
		return err
	}
	for _, id := range strings.Fields(left) {
		if _, err := docker(ctx, "network", "rm", id); err != nil {
			return err
		}
	}
	return nil
}

// middle keeps the start and the end of what is written to it.
type middle struct {
	limit      int
	head, tail []byte
	lost       int
}

func (m *middle) Write(p []byte) (int, error) {
	n := len(p)
	if room := m.limit/2 - len(m.head); room > 0 {
		k := min(room, len(p))
		m.head = append(m.head, p[:k]...)
		p = p[k:]
	}
	m.tail = append(m.tail, p...)
	if over := len(m.tail) - m.limit/2; over > 0 {
		m.lost += over
		m.tail = append(m.tail[:0], m.tail[over:]...)
	}
	return n, nil
}

func (m *middle) String() string {
	if m.lost == 0 {
		return string(m.head) + string(m.tail)
	}
	return fmt.Sprintf("%s\n... %d bytes left out ...\n%s", m.head, m.lost, m.tail)
}
