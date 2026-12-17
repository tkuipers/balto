// Package pgtest gives each test its own migrated database.
package pgtest

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/url"
	"os"
	"os/exec"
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
	exec.Command("docker", "run", "-d", "--name", container, "-p", "127.0.0.1::5432",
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
			u := "postgres://postgres@" + strings.TrimSpace(strings.Split(string(out), "\n")[0]) + "/postgres"
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			c, err2 := pgx.Connect(ctx, u)
			if err2 == nil {
				c.Close(ctx)
				cancel()
				return u, nil
			}
			cancel()
			err = err2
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

// URL creates an empty database and removes it when the test ends.
func URL(t testing.TB) string {
	t.Helper()
	b, err := base()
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
	if _, err := c.Exec(ctx, "create database "+name); err != nil {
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
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return db, u
}
