// Package testkit holds what tests of several packages share.
package testkit

import (
	"os"
	"os/exec"
	"testing"

	"balto/internal/store"
)

// DB opens a new database in memory, which goes when the test ends.
func DB(t testing.TB) *store.DB {
	t.Helper()
	db, err := store.Open(store.Memory)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	return db
}

// NeedsDocker skips a test where there is no Docker, as in the containers that
// agents work in.
func NeedsDocker(t testing.TB) {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("there is no docker here")
	}
}

// Thorough reports whether the slow sweeps were asked for: every crash point, many
// random runs, many kills. They are for before a release, not for every change.
func Thorough() bool {
	return os.Getenv("BALTO_THOROUGH") != "" || os.Getenv("BALTO_RANDOM_RUNS") != ""
}
