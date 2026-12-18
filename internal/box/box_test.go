package box

import (
	"archive/tar"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"balto/internal/pgtest"
)

var ctx = context.Background()

// Any small image with a shell will do, and the other tests need this one anyway.
const image = "postgres:18"

func folder(t *testing.T) *Folder {
	t.Helper()
	f, err := OpenFolder(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func start(t *testing.T, s Spec) *Container {
	t.Helper()
	if s.Owner == "" {
		s.Owner = "box-test-" + filepath.Base(t.TempDir()) + t.Name()
	}
	s.Image = image
	if s.Dir == "" {
		s.Dir = t.TempDir()
	}
	c, err := Start(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

func sh(t *testing.T, c *Container, script string) Result {
	t.Helper()
	r, err := c.Exec(ctx, time.Minute, 10_000, "sh", "-c", script)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestSealed(t *testing.T) {
	pgtest.NeedsDocker(t)
	t.Parallel()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "mine"), []byte("hello"), 0o644)
	c := start(t, Spec{Dir: dir, Writable: true})
	for name, script := range map[string]string{
		"a network card":       "ls /sys/class/net | grep -v '^lo$' | grep .",
		"a name looked up":     "getent hosts example.com",
		"an address reached":   "timeout 3 bash -c 'echo > /dev/tcp/1.1.1.1/443'",
		"the host reached":     "timeout 3 bash -c 'echo > /dev/tcp/172.17.0.1/22'",
		"Docker's socket":      "ls /var/run/docker.sock",
		"the user's home":      "ls /home/*/.claude",
		"root":                 "test $(id -u) = 0",
		"writing to the image": "touch /usr/bin/x",
		"a way to root":        "grep -q 'CapBnd:.*[1-9a-f]' /proc/self/status",
	} {
		if r := sh(t, c, script); r.Exit == 0 {
			t.Errorf("an agent has %s: %s", name, r.Output)
		}
	}
	if r := sh(t, c, "cat mine && echo made > new && echo x > /tmp/y"); r.Exit != 0 || !strings.Contains(r.Output, "hello") {
		t.Fatalf("%+v", r)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "new")); err != nil || string(b) != "made\n" {
		t.Fatalf("%q %v", b, err)
	}
	c = start(t, Spec{Dir: dir})
	if r := sh(t, c, "echo x > mine"); r.Exit == 0 {
		t.Error("a folder to read could be written to")
	}
}

func TestStopsWhatNeverEnds(t *testing.T) {
	pgtest.NeedsDocker(t)
	t.Parallel()
	c := start(t, Spec{})
	id := c.id
	began := time.Now()
	r, err := c.Exec(ctx, 2*time.Second, 1000, "sh", "-c", "echo begun; trap '' TERM; (sleep 600 &) ; while :; do sleep 1; done")
	if err != nil || !r.TimedOut || !strings.Contains(r.Output, "begun") || time.Since(began) > 30*time.Second {
		t.Fatalf("%+v %v after %s", r, err, time.Since(began))
	}
	if _, err := docker(ctx, "inspect", id); err == nil {
		t.Error("its container goes on")
	}
}

func TestLongOutput(t *testing.T) {
	pgtest.NeedsDocker(t)
	t.Parallel()
	c := start(t, Spec{})
	r, err := c.Exec(ctx, time.Minute, 1000, "sh", "-c", "echo first; seq 100000; echo last")
	if err != nil || len(r.Output) > 1100 || !strings.HasPrefix(r.Output, "first") || !strings.HasSuffix(r.Output, "last\n") || !strings.Contains(r.Output, "left out") {
		t.Fatalf("%d bytes, %v", len(r.Output), err)
	}
	if r = sh(t, c, "exit 3"); r.Exit != 3 {
		t.Fatalf("%+v", r)
	}
}

// listen answers every connection on port 5432 with what the service was given in ANSWER.
const listen = `$s = IO::Socket::INET->new(LocalPort => 5432, Listen => 5, ReuseAddr => 1) or die $!;
while ($c = $s->accept) { print $c "$ENV{ANSWER}\n"; close $c }`

// A service can be reached by name, and still nothing beyond it. One job cannot reach another's.
func TestServices(t *testing.T) {
	pgtest.NeedsDocker(t)
	t.Parallel()
	// A real database would take seconds to set itself up; anything that listens will do.
	db := Service{Name: "db", Image: image, Env: map[string]string{"ANSWER": "42"},
		Args:  []string{"perl", "-MIO::Socket::INET", "-e", listen},
		Ready: []string{"bash", "-c", "echo > /dev/tcp/127.0.0.1/5432"}}
	c := start(t, Spec{Services: []Service{db}})
	if r := sh(t, c, "timeout 5 bash -c 'cat < /dev/tcp/db/5432'"); !strings.Contains(r.Output, "42") {
		t.Fatalf("%+v", r)
	}
	if r := sh(t, c, "timeout 3 bash -c 'echo > /dev/tcp/1.1.1.1/443'"); r.Exit == 0 {
		t.Error("a job with a service reached the internet")
	}
	address, err := docker(ctx, "inspect", "--format", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", c.services[0])
	if err != nil {
		t.Fatal(err)
	}
	other := start(t, Spec{Services: []Service{db}})
	if r := sh(t, other, "timeout 3 bash -c 'echo > /dev/tcp/"+address+"/5432'"); r.Exit == 0 {
		t.Error("one job reached another's service")
	}
}

func TestClean(t *testing.T) {
	pgtest.NeedsDocker(t)
	t.Parallel()
	owner := "box-test-clean-" + filepath.Base(t.TempDir())
	mine := start(t, Spec{Owner: owner, Services: []Service{{Name: "db", Image: image, Args: []string{"sleep", "infinity"}}}})
	other := start(t, Spec{Owner: owner + "x"})
	if err := Clean(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := docker(ctx, "inspect", mine.id); err == nil {
		t.Error("a container was left behind")
	}
	if _, err := docker(ctx, "network", "inspect", mine.network); err == nil {
		t.Error("a network was left behind")
	}
	if r := sh(t, other, "true"); r.Exit != 0 {
		t.Error("somebody else's container was removed")
	}
}

func TestFolder(t *testing.T) {
	f := folder(t)
	secret := filepath.Join(t.TempDir(), "secret")
	os.WriteFile(secret, []byte("TOPSECRET"), 0o644)
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	add := func(h tar.Header, body string) {
		h.Size = int64(len(body))
		if err := w.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(body))
	}
	add(tar.Header{Name: "a/b/c.go", Typeflag: tar.TypeReg, Mode: 0o644}, "package b\n\nfunc Hello() {}\n")
	add(tar.Header{Name: "a/c_test.go", Typeflag: tar.TypeReg, Mode: 0o644}, "package a\n")
	add(tar.Header{Name: "README.md", Typeflag: tar.TypeReg, Mode: 0o644}, "Hello there\n")
	add(tar.Header{Name: "binary", Typeflag: tar.TypeReg, Mode: 0o644}, "Hello\x00")
	add(tar.Header{Name: ".git/config", Typeflag: tar.TypeReg, Mode: 0o644}, "Hello\n")
	add(tar.Header{Name: "out", Typeflag: tar.TypeSymlink, Linkname: secret}, "")
	add(tar.Header{Name: "up", Typeflag: tar.TypeSymlink, Linkname: "../.."}, "")
	w.Close()
	if err := f.Unpack(&b); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"out", "up/etc/passwd", "../../../etc/passwd", secret} {
		if s, err := f.Read(p, 0, 0); err == nil {
			t.Errorf("read %s: %q", p, s)
		}
	}
	if s, err := f.Read("/a/b/c.go", 3, 1); err != nil || s != "3\tfunc Hello() {}\n" {
		t.Errorf("%q %v", s, err)
	}
	if s, err := f.Read("a/b/c.go", 1, 1); err != nil || s != "1\tpackage b\n... more from line 2\n" {
		t.Errorf("%q %v", s, err)
	}
	if _, err := f.Read("binary", 0, 0); err == nil {
		t.Error("read a binary file")
	}
	for _, c := range []struct{ under, pattern, want string }{
		{"", "", "README.md a/b/c.go a/c_test.go binary"}, {"a", "", "a/b/c.go a/c_test.go"}, {"", "*.go", "a/b/c.go a/c_test.go"},
		{"", "a/*.go", "a/c_test.go"}, {"", "a/**/*.go", "a/b/c.go a/c_test.go"}, {"..", "README.*", "README.md"},
	} {
		s, err := f.List(c.under, c.pattern)
		var names []string
		for _, l := range strings.Split(strings.TrimSpace(s), "\n") {
			names = append(names, strings.Split(l, " (")[0])
		}
		if got := strings.Join(names, " "); err != nil || got != c.want {
			t.Errorf("%q %q: %q %v", c.under, c.pattern, got, err)
		}
	}
	if s, err := f.Search("Hello", "", ""); err != nil || s != "README.md:1: Hello there\na/b/c.go:3: func Hello() {}\n" {
		t.Errorf("%q %v", s, err)
	}
	if s, _ := f.Search("TOPSECRET", "", ""); s != "no matches" {
		t.Errorf("%q", s)
	}
	if _, err := f.Search("(", "", ""); err == nil {
		t.Error("took a broken expression")
	}

	b.Reset()
	w = tar.NewWriter(&b)
	add(tar.Header{Name: "up/evil", Typeflag: tar.TypeReg, Mode: 0o644}, "x")
	w.Close()
	if err := f.Unpack(&b); err == nil {
		t.Error("an archive wrote outside the folder")
	}
}
