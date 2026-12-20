package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"
)

var ctx = context.Background()

func memory(t testing.TB) *DB {
	t.Helper()
	d, err := Open(Memory)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	return d
}

func onDisk(t testing.TB) *DB {
	t.Helper()
	d, err := Open(filepath.Join(t.TempDir(), "balto.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	return d
}

// The schema goes in once, and opening the database again changes nothing.
func TestOpenTwice(t *testing.T) {
	path := filepath.Join(t.TempDir(), "balto.db")
	for range 2 {
		d, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		var v, tables int
		err = d.Read(ctx, func(tx *Tx) error {
			if err := tx.one("pragma user_version", nil, &v); err != nil {
				return err
			}
			return tx.one("select count(*) from sqlite_master where type = 'table' and name not like 'sqlite_%'", nil, &tables)
		})
		d.Close()
		if err != nil || v != schemaVersion || tables != 31 {
			t.Fatalf("version %d, %d tables, %v", v, tables, err)
		}
	}
}

// The file is in WAL mode, with foreign keys on, and a reader cannot write.
func TestSettings(t *testing.T) {
	d := onDisk(t)
	var mode string
	var keys int
	if err := d.Read(ctx, func(tx *Tx) error {
		if err := tx.one("pragma journal_mode", nil, &mode); err != nil {
			return err
		}
		return tx.one("pragma foreign_keys", nil, &keys)
	}); err != nil || mode != "wal" || keys != 1 {
		t.Fatalf("%q %d %v", mode, keys, err)
	}
	if err := d.Read(ctx, func(tx *Tx) error { return Add(tx, &Project{Name: "p", CreatedAt: time.Now()}) }); err == nil {
		t.Fatal("a reading transaction wrote")
	}
}

// Every model has the columns of its table, in the same order, since some
// queries read whole rows into them.
func TestModelsMatchSchema(t *testing.T) {
	d := memory(t)
	for _, model := range []any{&Project{}, &Run{}, &Piece{}, &Spec{}, &Requirement{}, &Worker{}, &WorkerModel{}, &WorkerCan{},
		&Job{}, &Attempt{}, &Plan{}, &Result{}, &Test{}, &WrongAnswer{}, &Description{}, &TestRun{}, &TestResult{}, &Verdict{},
		&Objection{}, &Transition{}, &ToolCall{}, &Ruling{}, &Conversation{}, &Message{}, &SpecCheck{}, &ChangeList{}, &Landing{},
		&Step{}, &PieceAfter{}, &Concern{}} {
		st := &gorm.Statement{DB: d.w}
		if err := st.Parse(model); err != nil {
			t.Fatal(err)
		}
		var cols []string
		if err := d.Read(ctx, func(tx *Tx) (err error) {
			cols, err = list[string](tx, "select name from pragma_table_info(?) order by cid", st.Schema.Table)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if got, want := strings.Join(st.Schema.DBNames, " "), strings.Join(cols, " "); got != want {
			t.Errorf("%s:\n model %s\n table %s", st.Schema.Table, got, want)
		}
	}
}

// add puts in rows for the rules below to refuse: a project, two runs, a piece
// that is building, a worker, a job, an attempt, a result and a transition.
func add(t *testing.T, tx *Tx) {
	t.Helper()
	for _, q := range []string{
		"insert into projects (name, created_at) values ('p', '2027-01-01 00:00:00+00:00')",
		"insert into runs (project_id, status, created_at) values (1, 'active', '2027-01-01 00:00:00+00:00')",
		"insert into pieces (run_id, state, created_at) values (1, 'building', '2027-01-01 00:00:00+00:00')",
		"insert into runs (project_id, status, created_at) values (1, 'active', '2027-01-01 00:00:00+00:00')",
		"insert into workers (name, token_hash, created_at) values ('w', 'x', '2027-01-01 00:00:00+00:00')",
		"insert into jobs (piece_id, duty, created_at, ready_at) values (1, 'build', '2027-01-01 00:00:00+00:00', '2027-01-01 00:00:00+00:00')",
		`insert into attempts (job_id, piece_id, duty, worker_id, model, family, strength, independence, token_hash, started_at, deadline)
			values (1, 1, 'build', 1, 'm', 'f', 'cheap', 0, 'y', '2027-01-01 00:00:00+00:00', '2027-01-01 00:00:00+00:00')`,
		"insert into results (piece_id, attempt_id, solution, created_at) values (1, 1, '{}', '2027-01-01 00:00:00+00:00')",
		"insert into transitions (piece_id, at, event, from_state, to_state) values (1, '2027-01-01 00:00:00+00:00', 'created', '', 'designing')",
		"insert into tool_calls values (1, 'a', 'submit_result', '{}', '2027-01-01 00:00:00+00:00')",
		"insert into specs (piece_id, version, title, signed_at) values (1, 1, 't', '2027-01-01 00:00:00+00:00')",
		"insert into messages (piece_id, author, body, at) values (1, 'user', 'hello', '2027-01-01 00:00:00+00:00')",
	} {
		if _, err := tx.exec(q); err != nil {
			t.Fatal(q, err)
		}
	}
}

// Each rule refuses a bad row, so that a bug in the code cannot break it. A
// rule's error names it where SQLite can: a check names its constraint, and a
// unique index or a foreign key names only its kind.
func TestDatabaseRefusesBadRows(t *testing.T) {
	d := memory(t)
	for name, c := range map[string]struct{ sql, says string }{
		"a wrong state":                  {"update pieces set state = 'nowhere'", "CHECK constraint failed"},
		"a wrong run status":             {"update runs set status = 'resting'", "CHECK constraint failed"},
		"a wrong job status":             {"update jobs set status = 'gone'", "CHECK constraint failed"},
		"a project about one language":   {"update projects set kind = 'go'", "CHECK constraint failed"},
		"one live job":                   {"insert into jobs (piece_id, duty, created_at, ready_at) values (1, 'build', '2027-01-01', '2027-01-01')", "UNIQUE constraint failed: jobs.piece_id, jobs.duty, jobs.slot"},
		"a changed result":               {"update results set solution = '1'", "results rows never change"},
		"a deleted result":               {"delete from results", "results rows never change"},
		"a changed transition":           {"update transitions set reason = 'x'", "transitions rows never change"},
		"a deleted transition":           {"delete from transitions", "transitions rows never change"},
		"a changed message":              {"update messages set body = 'x'", "messages rows never change"},
		"a changed signed spec":          {"update specs set title = 'x'", "a signed spec never changes"},
		"a requirement of a signed spec": {"insert into requirements values (1, 1, 'x', false)", "a signed spec never changes"},
		"one answer per call":            {"insert into tool_calls values (1, 'a', 'x', '{}', '2027-01-01')", "UNIQUE constraint failed: tool_calls.attempt_id, tool_calls.call_id"},
		"accepted without a result":      {"update pieces set state = 'accepted'", "CHECK constraint failed: accepted_has_result"},
		"stuck from nowhere":             {"update pieces set state = 'stuck'", "CHECK constraint failed: stuck_knows_where"},
		"a parent in another run":        {"insert into pieces (run_id, kind, parent_id, position, depth, created_at) values (2, 'piece', 1, 1, 1, '2027-01-01')", "FOREIGN KEY constraint failed"},
		"a piece with no parent":         {"insert into pieces (run_id, kind, created_at) values (1, 'piece', '2027-01-01')", "CHECK constraint failed: pieces_have_parents"},
		"a goal below another":           {"update pieces set depth = 3", "CHECK constraint failed: placed"},
		"waiting for a later piece": {`insert into pieces (run_id, kind, parent_id, position, depth, created_at) values (1, 'piece', 1, 1, 1, '2027-01-01');
			insert into piece_after values (1, 2)`, "CHECK constraint failed"},
		"one live attempt": {`insert into attempts (job_id, piece_id, duty, worker_id, model, family, strength, independence, token_hash, started_at, deadline)
			values (1, 1, 'build', 1, 'm', 'f', 'cheap', 0, 'z', '2027-01-01', '2027-01-01')`, "UNIQUE constraint failed: attempts.job_id"},
		"an unknown run": {"insert into pieces (run_id, created_at) values (9, '2027-01-01')", "FOREIGN KEY constraint failed"},
	} {
		undo := errors.New("undo")
		err := d.Write(ctx, "x", func(tx *Tx) error {
			add(t, tx)
			_, err := tx.exec(c.sql)
			if err == nil || !strings.Contains(err.Error(), c.says) {
				t.Errorf("%s: %v", name, err)
			}
			return undo
		})
		if !errors.Is(err, undo) {
			t.Fatal(err)
		}
	}
	// Two judges of one requirement are two live jobs of one duty.
	if err := d.Write(ctx, "x", func(tx *Tx) error {
		add(t, tx)
		_, err := tx.exec("insert into jobs (piece_id, duty, slot, created_at, ready_at) values (1, 'judge', 2, '2027-01-01', '2027-01-01'), (1, 'judge', 3, '2027-01-01', '2027-01-01')")
		return err
	}); err != nil {
		t.Errorf("two judges: %v", err)
	}
}

// Two writers at the same moment: the second waits for the first, and neither
// loses its change.
func TestTwoWriters(t *testing.T) {
	for name, d := range map[string]*DB{"memory": memory(t), "file": onDisk(t)} {
		t.Run(name, func(t *testing.T) {
			if err := d.Write(ctx, "x", func(tx *Tx) error { return Add(tx, &Worker{Name: "w", TokenHash: []byte("x"), CreatedAt: time.Now()}) }); err != nil {
				t.Fatal(err)
			}
			first, done := make(chan struct{}), make(chan struct{})
			var order []string
			var mu sync.Mutex
			note := func(s string) { mu.Lock(); order = append(order, s); mu.Unlock() }
			var wg sync.WaitGroup
			wg.Go(func() {
				err := d.Write(ctx, "first", func(tx *Tx) error {
					w, err := Get[Worker](tx, 1)
					if err != nil {
						return err
					}
					close(first)
					time.Sleep(100 * time.Millisecond) // the second tries to write meanwhile
					note("first commits")
					return Set[Worker](tx, 1, Fields{"free": w.Free + 1})
				})
				if err != nil {
					t.Error(err)
				}
			})
			wg.Go(func() {
				<-first
				err := d.Write(ctx, "second", func(tx *Tx) error {
					note("second begins")
					w, err := Get[Worker](tx, 1)
					if err != nil {
						return err
					}
					return Set[Worker](tx, 1, Fields{"free": w.Free + 1})
				})
				if err != nil {
					t.Error(err)
				}
				close(done)
			})
			wg.Wait()
			<-done
			var w *Worker
			if err := d.Read(ctx, func(tx *Tx) (err error) { w, err = Get[Worker](tx, 1); return }); err != nil {
				t.Fatal(err)
			}
			if w.Free != 2 || strings.Join(order, ", ") != "first commits, second begins" {
				t.Fatalf("free %d, %v", w.Free, order)
			}
		})
	}
}

// A writing transaction holds the write lock from its start: another
// connection cannot begin writing while it is open, even before it has written
// anything. This is what _txlock=immediate does.
func TestWriteLockFromTheStart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "balto.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	other, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(0)")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	err = d.Write(ctx, "x", func(tx *Tx) error {
		_, err := other.Exec("begin immediate")
		if err == nil {
			other.Exec("rollback")
			t.Error("another connection began writing")
		} else if !strings.Contains(err.Error(), "locked") && !strings.Contains(err.Error(), "busy") {
			t.Error(err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Exec("begin immediate; rollback"); err != nil {
		t.Fatalf("the lock outlived its transaction: %v", err)
	}
}

// A reader is not held up by a writer, and sees what was there before it. This
// holds for the file, in WAL mode. A database in memory, which only tests use,
// makes its readers wait for the writer to commit.
func TestReaderBesideWriter(t *testing.T) {
	for name, d := range map[string]*DB{"file": onDisk(t)} {
		t.Run(name, func(t *testing.T) {
			if err := d.Write(ctx, "x", func(tx *Tx) error { return Add(tx, &Project{Name: "before", CreatedAt: time.Now()}) }); err != nil {
				t.Fatal(err)
			}
			writing, read := make(chan struct{}), make(chan struct{})
			go d.Write(ctx, "slow", func(tx *Tx) error {
				Add(tx, &Project{Name: "after", CreatedAt: time.Now()})
				close(writing)
				<-read
				return nil
			})
			<-writing
			start := time.Now()
			var n int
			err := d.Read(ctx, func(tx *Tx) (err error) { n, err = Count[Project](tx, Where{}); return })
			close(read)
			if err != nil || n != 1 || time.Since(start) > time.Second {
				t.Fatalf("%d projects after %v: %v", n, time.Since(start), err)
			}
		})
	}
}

// A second server on the same database is refused. A server that was replaced
// all the same cannot commit, and finds out.
func TestOneServer(t *testing.T) {
	holdEvery = 10 * time.Millisecond
	for name, path := range map[string]string{"file": filepath.Join(t.TempDir(), "balto.db"), "memory": memory(t).Path()} {
		t.Run(name, func(t *testing.T) {
			a, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer a.Close()
			if err := a.BecomeServer(ctx); err != nil {
				t.Fatal(err)
			}
			b, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close()
			if err := b.BecomeServer(ctx); !errors.Is(err, ErrAnotherServer) {
				t.Fatalf("second server: %v", err)
			}
			a.unlock() // as if the lock were lost without the first server noticing
			if err := b.BecomeServer(ctx); err != nil {
				t.Fatal(err)
			}
			nothing := func(*Tx) error { return nil }
			if err := a.Write(ctx, "x", nothing); !errors.Is(err, ErrReplaced) {
				t.Fatalf("old server could still write: %v", err)
			}
			if err := b.Write(ctx, "x", nothing); err != nil {
				t.Fatal(err)
			}
			held, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			if err := a.HoldLock(held); !errors.Is(err, ErrReplaced) {
				t.Fatalf("the old server did not notice: %v", err)
			}
		})
	}
}

// The lock goes with the server, so the next one can start.
func TestServerAfterServer(t *testing.T) {
	path := filepath.Join(t.TempDir(), "balto.db")
	for range 2 {
		d, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := d.BecomeServer(ctx); err != nil {
			t.Fatal(err)
		}
		d.Close()
	}
}

// Hooks fire before and after each named commit, and a crash stops every later transaction.
func TestHooks(t *testing.T) {
	d := memory(t)
	var seen []string
	d.Hook = func(stage, name string) error {
		seen = append(seen, stage+" "+name)
		if name == "crash" && stage == "after" {
			return errors.New("crash")
		}
		return nil
	}
	write := func(name string) error {
		return d.Write(ctx, name, func(tx *Tx) error { return Add(tx, &Project{Name: name, CreatedAt: time.Now()}) })
	}
	if err := write("one"); err != nil {
		t.Fatal(err)
	}
	if err := write("crash"); !errors.Is(err, ErrCrashed) {
		t.Fatal(err)
	}
	if err := write("two"); !errors.Is(err, ErrCrashed) {
		t.Fatal(err)
	}
	if err := d.Read(ctx, func(*Tx) error { return nil }); !errors.Is(err, ErrCrashed) {
		t.Fatal(err)
	}
	if got := strings.Join(seen, ", "); got != "before one, after one, before crash, after crash" {
		t.Fatal(got)
	}
}

// A crash before the commit loses the transaction; a crash after keeps it.
func TestCrashBeforeAndAfter(t *testing.T) {
	for stage, kept := range map[string]int{"before": 0, "after": 1} {
		path := memory(t).Path()
		d, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		d.Hook = func(s, name string) error {
			if s == stage {
				return errors.New("crash")
			}
			return nil
		}
		d.Write(ctx, "x", func(tx *Tx) error { return Add(tx, &Project{Name: "p", CreatedAt: time.Now()}) })
		d.Close()
		look, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		var n int
		look.Read(ctx, func(tx *Tx) (err error) { n, err = Count[Project](tx, Where{}); return })
		look.Close()
		if n != kept {
			t.Errorf("crash %s the commit: %d rows", stage, n)
		}
	}
}

// What fails in a nested part is undone alone.
func TestNested(t *testing.T) {
	d := memory(t)
	err := d.Write(ctx, "x", func(tx *Tx) error {
		if err := Add(tx, &Project{Name: "kept", CreatedAt: time.Now()}); err != nil {
			return err
		}
		if err := tx.Nested(func(tx *Tx) error {
			Add(tx, &Project{Name: "undone", CreatedAt: time.Now()})
			return errors.New("refused")
		}); err == nil {
			t.Error("the failure was lost")
		}
		names, err := Find[Project](tx, Where{})
		if len(names) != 1 || names[0].Name != "kept" {
			t.Errorf("%+v", names)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Times are kept to the microsecond, come back in UTC, and compare as text
// whatever zone they were given in.
func TestTimes(t *testing.T) {
	d := memory(t)
	at := time.Date(2027, 1, 1, 12, 0, 0, 123456000, time.FixedZone("x", -6*3600))
	err := d.Write(ctx, "x", func(tx *Tx) error {
		if err := Add(tx, &Project{Name: "p", CreatedAt: at.UTC()}); err != nil {
			return err
		}
		p, err := Get[Project](tx, 1)
		if err != nil || !p.CreatedAt.Equal(at) || p.CreatedAt.Location() != time.UTC {
			t.Errorf("%v %v", p.CreatedAt, err)
		}
		// In another zone, the same moment and the moments around it.
		for _, c := range []struct {
			at   time.Time
			want bool
		}{{at, true}, {at.Add(-time.Microsecond), false}, {at.Add(time.Microsecond), true}, {at.Add(time.Hour), true}} {
			got, err := value[bool](tx, "select created_at <= ? from projects", c.at)
			if err != nil || got != c.want {
				t.Errorf("%v: %v %v", c.at, got, err)
			}
		}
		latest, err := value[time.Time](tx, "select max(created_at) from projects")
		if err != nil || !latest.Equal(at) {
			t.Errorf("%v %v", latest, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// A transaction whose context ends takes its connection with it, but a database
// in memory stays as it was.
func TestMemoryOutlivesItsConnection(t *testing.T) {
	d := memory(t)
	if err := d.Write(ctx, "x", func(tx *Tx) error { return Add(tx, &Project{Name: "p", CreatedAt: time.Now()}) }); err != nil {
		t.Fatal(err)
	}
	c, cancel := context.WithCancel(ctx)
	d.Write(c, "x", func(tx *Tx) error {
		cancel()
		time.Sleep(50 * time.Millisecond) // database/sql drops the connection meanwhile
		return nil
	})
	var n int
	if err := d.Read(ctx, func(tx *Tx) (err error) { n, err = Count[Project](tx, Where{}); return }); err != nil || n != 1 {
		t.Fatal(n, err)
	}
}
