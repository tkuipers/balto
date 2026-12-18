// Package pgtest gives each test its own migrated database.
package pgtest

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"balto/internal/store"
)

const container = "balto-test-postgres"

var base = sync.OnceValues(func() (string, error) {
	if u := os.Getenv("BALTO_TEST_DATABASE_URL"); u != "" {
		return u, nil
	}
	// Packages are tested in parallel, so losing the race to create it is fine.
	// Tests talk to it through a socket file where they can: thousands of small
	// queries cost far more over the container's network.
	socket := filepath.Join(os.TempDir(), container)
	os.MkdirAll(socket, 0o777)
	os.Chmod(socket, 0o777) // the database's user in the container writes here
	exec.Command("docker", "run", "-d", "--name", container, "-p", "127.0.0.1::5432", "-v", socket+":/var/run/postgresql",
		"-e", "POSTGRES_HOST_AUTH_METHOD=trust", "--tmpfs", "/var/lib/postgresql", "--shm-size=256m",
		"postgres:18", "-c", "fsync=off", "-c", "synchronous_commit=off", "-c", "full_page_writes=off",
		"-c", "max_connections=400").Run()
	exec.Command("docker", "start", container).Run()
	var last error
	for range 120 {
		// The container's own address is far quicker than a published port, but works only on Linux.
		out, err := exec.Command("docker", "inspect", "-f", "{{.NetworkSettings.Networks.bridge.IPAddress}}:5432", container).Output()
		if runtime.GOOS != "linux" {
			out, err = exec.Command("docker", "port", container, "5432/tcp").Output()
		}
		if err == nil {
			// While the image sets itself up it answers on the socket only, and then
			// starts again, so the database is ready when it answers on the network.
			try := []string{"postgres://postgres@" + strings.TrimSpace(strings.Split(string(out), "\n")[0]) + "/postgres"}
			if runtime.GOOS == "linux" {
				try = append(try, "postgres://postgres@/postgres?host="+url.QueryEscape(socket))
			}
			var works string
			for _, u := range try {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				c, err2 := pgx.Connect(ctx, u)
				cancel()
				if err2 != nil {
					if works == "" {
						err = err2
					}
					break
				}
				c.Close(context.Background())
				works = u
			}
			if works != "" {
				return works, nil
			}
		}
		last = err
		time.Sleep(500 * time.Millisecond)
	}
	return "", fmt.Errorf("no test database: %w", last)
})

// NeedsDocker skips a test where there is no Docker, as in the containers that
// agents work in.
func NeedsDocker(t testing.TB) {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("there is no docker here")
	}
}

// template is a migrated database that every test's own is copied from, which is
// far quicker than migrating each. Its name changes with the migrations.
var template = sync.OnceValues(func() (string, error) {
	b, err := base()
	if err != nil {
		return "", err
	}
	ctx := context.Background()
	c, err := pgx.Connect(ctx, b)
	if err != nil {
		return "", err
	}
	defer c.Close(ctx)
	name := "template_" + store.Version()
	// Packages are tested at the same time, so only one of them may make it.
	if _, err := c.Exec(ctx, "select pg_advisory_lock(7117003)"); err != nil {
		return "", err
	}
	var ready bool
	if err := c.QueryRow(ctx, "select exists (select from pg_database where datname = $1 and datistemplate)", name).Scan(&ready); err != nil || ready {
		return name, err
	}
	if _, err := c.Exec(ctx, "drop database if exists "+name+" with (force)"); err != nil {
		return "", err
	}
	if _, err := c.Exec(ctx, "create database "+name); err != nil {
		return "", err
	}
	u, _ := url.Parse(b)
	u.Path = "/" + name
	db, err := store.Open(ctx, u.String())
	if err != nil {
		return "", err
	}
	err = db.Migrate(ctx)
	db.Close()
	if err != nil {
		return "", err
	}
	// Only a finished one is marked, so that a half-made one is never copied.
	_, err = c.Exec(ctx, "alter database "+name+" is_template true")
	return name, err
})

// URL creates a migrated database and removes it when the test ends.
func URL(t testing.TB) string {
	t.Helper()
	b, err := base()
	if err != nil {
		t.Fatal(err)
	}
	from, err := template()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	c, err := pgx.Connect(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	name := "t_" + strings.ToLower(rand.Text())
	if _, err := c.Exec(ctx, "create database "+name+" template "+from); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c, err := pgx.Connect(ctx, b)
		if err == nil {
			c.Exec(ctx, "drop database if exists "+name+" with (force)")
			c.Close(ctx)
		}
	})
	u, _ := url.Parse(b)
	u.Path = "/" + name
	// Every connection to a new database starts cold, which costs the database far
	// more than the queries do. A test needs few.
	q := u.Query()
	q.Set("pool_max_conns", "4")
	u.RawQuery = q.Encode()
	return u.String()
}

// DB opens a new migrated database.
func DB(t testing.TB) (*store.DB, string) {
	t.Helper()
	u := URL(t)
	db, err := store.Open(context.Background(), u)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	return db, u
}

// Thorough reports whether the slow sweeps were asked for: every crash point, many
// random runs, many kills. They are for before a release, not for every change.
func Thorough() bool {
	return os.Getenv("BALTO_THOROUGH") != "" || os.Getenv("BALTO_RANDOM_RUNS") != ""
}
