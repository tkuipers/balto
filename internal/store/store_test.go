package store_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"balto/internal/pgtest"
	"balto/internal/store"
)

func TestMigrateTwice(t *testing.T) {
	db, _ := pgtest.DB(t)
	ctx := context.Background()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var n int
	db.Pool.QueryRow(ctx, "select count(*) from migrations").Scan(&n)
	if n != 10 {
		t.Fatalf("%d migrations", n)
	}
}

// A database made before Balto knew any project but Go keeps its projects.
func TestOldDatabaseMigrates(t *testing.T) {
	db, _ := pgtest.DB(t)
	ctx := context.Background()
	if _, err := db.Pool.Exec(ctx, "drop schema public cascade; create schema public; create table migrations (name text primary key)"); err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob("migrations/*.sql")
	for _, f := range files[:7] {
		b, err := os.ReadFile(f)
		if err == nil {
			_, err = db.Pool.Exec(ctx, string(b)+";\ninsert into migrations values ('"+filepath.ToSlash(f)+"')")
		}
		if err != nil {
			t.Fatal(f, err)
		}
	}
	if _, err := db.Pool.Exec(ctx, `
		insert into projects (name, created_at, kind, repo) values ('old', now(), 'go', '/somewhere'), ('toys', now(), 'toy', '');
		insert into workers (name, token_hash, created_at) values ('w', 'x', now());
		insert into worker_can values (1, 'go', '')`); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var kinds, can string
	db.Pool.QueryRow(ctx, "select string_agg(kind, ' ' order by id) from projects").Scan(&kinds)
	db.Pool.QueryRow(ctx, "select kind from worker_can").Scan(&can)
	var unchecked int
	db.Pool.QueryRow(ctx, "select count(*) from projects where trusted = ''").Scan(&unchecked)
	if kinds != "code toy" || can != "code" || unchecked != 2 {
		t.Fatalf("%q %q %d", kinds, can, unchecked)
	}
	if _, err := db.Pool.Exec(ctx, "update projects set kind = 'go'"); err == nil {
		t.Fatal("a project can still be about Go alone")
	}
}

func TestDatabaseRefusesBadRows(t *testing.T) {
	db, _ := pgtest.DB(t)
	ctx := context.Background()
	if _, err := db.Pool.Exec(ctx, `
		insert into projects (name, created_at) values ('p', now());
		insert into runs (project_id, status, created_at) values (1, 'active', now());
		insert into pieces (run_id, state, created_at) values (1, 'building', now());
		insert into runs (project_id, status, created_at) values (1, 'active', now());
		insert into workers (name, token_hash, created_at) values ('w', 'x', now());
		insert into jobs (piece_id, duty, created_at, ready_at) values (1, 'build', now(), now());
		insert into attempts (job_id, piece_id, duty, worker_id, model, family, strength, independence, token_hash, started_at, deadline)
			values (1, 1, 'build', 1, 'm', 'f', 'cheap', 0, 'y', now(), now());
		insert into results (piece_id, attempt_id, solution, created_at) values (1, 1, '{}', now());
		insert into transitions (piece_id, at, event, from_state, to_state) values (1, now(), 'created', '', 'designing');
		insert into tool_calls values (1, 'a', 'submit_result', '{}', now());`); err != nil {
		t.Fatal(err)
	}
	for name, sql := range map[string]string{
		"one_live_job":                  "insert into jobs (piece_id, duty, created_at, ready_at) values (1, 'build', now(), now())",
		"results rows never change":     "update results set solution = '1'",
		"results rows  never change":    "delete from results",
		"transitions rows never change": "update transitions set reason = 'x'",
		"tool_calls_pkey":               "insert into tool_calls values (1, 'a', 'x', '{}', now())",
		"accepted_has_result":           "update pieces set state = 'accepted'",
		"stuck_knows_where":             "update pieces set state = 'stuck'",
		"parent_in_run":                 "insert into pieces (run_id, kind, parent_id, position, depth, created_at) values (2, 'piece', 1, 1, 1, now())",
		"pieces_have_parents":           "insert into pieces (run_id, kind, created_at) values (1, 'piece', now())",
		"piece_after_check": `insert into pieces (run_id, kind, parent_id, position, depth, created_at) values (1, 'piece', 1, 1, 1, now());
			insert into piece_after values (1, 2)`,
		"one_live_attempt": `insert into attempts (job_id, piece_id, duty, worker_id, model, family, strength, independence, token_hash, started_at, deadline)
			values (1, 1, 'build', 1, 'm', 'f', 'cheap', 0, 'z', now(), now())`,
	} {
		_, err := db.Pool.Exec(ctx, sql)
		if err == nil || !strings.Contains(err.Error(), strings.ReplaceAll(name, "  ", " ")) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := db.Pool.Exec(ctx, "insert into jobs (piece_id, duty, slot, created_at, ready_at) values (1, 'judge', 2, now(), now()), (1, 'judge', 3, now(), now())"); err != nil {
		t.Errorf("two judges: %v", err)
	}
}

func TestOneServer(t *testing.T) {
	a, url := pgtest.DB(t)
	ctx := context.Background()
	if err := a.BecomeServer(ctx); err != nil {
		t.Fatal(err)
	}
	b, err := store.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err := b.BecomeServer(ctx); !errors.Is(err, store.ErrAnotherServer) {
		t.Fatalf("second server: %v", err)
	}
	// The first server's lock connection drops without it noticing.
	if _, err := b.Pool.Exec(ctx, "select pg_terminate_backend(pid) from pg_locks where locktype = 'advisory' and database = (select oid from pg_database where datname = current_database())"); err != nil {
		t.Fatal(err)
	}
	for err = store.ErrAnotherServer; errors.Is(err, store.ErrAnotherServer); {
		err = b.BecomeServer(ctx)
	}
	if err != nil {
		t.Fatal(err)
	}
	nothing := func(pgx.Tx) error { return nil }
	if err := a.Tx(ctx, "x", nothing); !errors.Is(err, store.ErrReplaced) {
		t.Fatalf("old server could still write: %v", err)
	}
	if err := b.Tx(ctx, "x", nothing); err != nil {
		t.Fatal(err)
	}
}
