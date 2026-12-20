// Package store holds all of Balto's state, in one SQLite file, and is the only
// package that knows how it is stored. Everything else reads and writes through
// the models and the named functions here.
package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

//go:embed schema.sql
var schema string

// schemaVersion is stored in the database's user_version once the schema is in it.
const schemaVersion = 1

var (
	ErrAnotherServer = errors.New("another Balto server is already using this database")
	ErrReplaced      = errors.New("another server has taken over this database")
	ErrCrashed       = errors.New("crashed by a test")
	ErrNotFound      = errors.New("not found")
)

// Memory is the path that opens a new database in memory, for a test. Path
// names it, so that it can be opened again while it is open.
const Memory = ":memory:"

// Path is what opens this database again.
func (d *DB) Path() string {
	if d.mem != "" {
		return Memory + d.mem
	}
	return d.path
}

type DB struct {
	w, r  *gorm.DB // one connection writes; a few read beside it
	path  string
	epoch int64
	lock  *os.File // held while this process is the server
	mem   string   // the name of a database in memory

	// Hook lets a test crash the server around a commit. stage is "before" or "after".
	Hook    func(stage, name string) error
	crashed atomic.Bool
}

// Open opens the database at path, or a new one in memory for Memory, and puts
// the schema in it if it is new.
func Open(path string) (*DB, error) {
	d := &DB{path: path}
	pragmas := "_pragma=foreign_keys(1)&_pragma=busy_timeout(10000)"
	if strings.HasPrefix(path, Memory) {
		if d.mem = strings.TrimPrefix(path, Memory); d.mem == "" {
			d.mem = "/balto-" + rand.Text()
		}
		return d, d.openMemory("file:" + d.mem + "?vfs=memdb&" + pragmas)
	}
	dsn := "file:" + path + "?" + pragmas + "&_pragma=journal_mode(wal)&_pragma=synchronous(normal)"
	var err error
	if d.w, err = writer(dsn); err != nil {
		return nil, err
	}
	if err := d.migrate(); err != nil {
		d.closeAll()
		return nil, err
	}
	if d.r, err = gorm.Open(sqlite.Open(dsn+"&_pragma=query_only(1)"), config()); err != nil {
		d.closeAll()
		return nil, err
	}
	r, err := d.r.DB()
	if err != nil {
		d.closeAll()
		return nil, err
	}
	r.SetMaxOpenConns(4)
	r.SetMaxIdleConns(4)
	return d, nil
}

func config() *gorm.Config {
	return &gorm.Config{Logger: logger.Discard, SkipDefaultTransaction: true,
		NowFunc: func() time.Time { return time.Now().UTC() }}
}

// writer opens the one connection that writes.
func writer(dsn string) (*gorm.DB, error) {
	// A writing transaction takes the write lock as it begins, so two never deadlock.
	g, err := gorm.Open(sqlite.Open(dsn+"&_txlock=immediate"), config())
	if err != nil {
		return nil, err
	}
	w, err := g.DB()
	if err != nil {
		return nil, err
	}
	w.SetMaxOpenConns(1)
	w.SetMaxIdleConns(1)
	w.SetConnMaxIdleTime(0)
	w.SetConnMaxLifetime(0)
	return g, nil
}

// memories holds the databases in memory that are open. Every DB that opens one
// shares its single connection, for reading and writing alike: SQLite lets
// readers of a database in memory wait for a writer, and a writer for readers, so
// one connection that everything takes in turn is simpler and never starves.
var memories = struct {
	sync.Mutex
	open map[string]*memoryDB
}{open: map[string]*memoryDB{}}

type memoryDB struct {
	g    *gorm.DB
	keep *sql.DB // a connection of its own, so that the database outlives one that is dropped
	refs int
}

func (d *DB) openMemory(dsn string) error {
	memories.Lock()
	if m := memories.open[d.mem]; m != nil {
		m.refs++
		d.w, d.r = m.g, m.g
		memories.Unlock()
		return nil
	}
	memories.Unlock()
	// A new one is made outside the lock, so that tests can make theirs side by side.
	g, err := writer(dsn)
	if err != nil {
		return err
	}
	d.w = g
	if err := d.migrate(); err != nil {
		d.closeAll()
		return err
	}
	// database/sql drops a connection whose transaction's context ends, and the
	// database in memory would go with the last one.
	keep, err := sql.Open(sqlite.DriverName, dsn)
	if err == nil {
		keep.SetMaxIdleConns(1)
		keep.SetConnMaxIdleTime(0)
		err = keep.Ping()
	}
	if err != nil {
		d.closeAll()
		return err
	}
	memories.Lock()
	defer memories.Unlock()
	if m := memories.open[d.mem]; m != nil { // opened by another meanwhile
		d.closeAll()
		keep.Close()
		m.refs++
		d.w, d.r = m.g, m.g
		return nil
	}
	memories.open[d.mem] = &memoryDB{g: g, keep: keep, refs: 1}
	d.r = g
	return nil
}

func (d *DB) closeAll() {
	for _, g := range []*gorm.DB{d.r, d.w} {
		if g == nil {
			continue
		}
		if c, err := g.DB(); err == nil {
			c.Close()
		}
	}
}

// migrate puts the schema into a new database. An older schema is refused: there
// is only one so far.
func (d *DB) migrate() error {
	w, err := d.w.DB()
	if err != nil {
		return err
	}
	tx, err := w.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var v int
	if err := tx.QueryRow("pragma user_version").Scan(&v); err != nil {
		return err
	}
	switch v {
	case schemaVersion:
		return nil
	case 0:
	default:
		return fmt.Errorf("the database has schema %d, and this Balto knows only %d", v, schemaVersion)
	}
	if _, err := tx.Exec(schema); err != nil {
		return fmt.Errorf("schema: %w", err)
	}
	if _, err := tx.Exec(fmt.Sprintf("pragma user_version = %d", schemaVersion)); err != nil {
		return err
	}
	return tx.Commit()
}

func (d *DB) Close() {
	d.unlock()
	if d.mem == "" {
		d.closeAll()
		return
	}
	memories.Lock()
	defer memories.Unlock()
	if m := memories.open[d.mem]; m != nil {
		if m.refs--; m.refs == 0 {
			delete(memories.open, d.mem)
			d.closeAll()
			m.keep.Close()
		}
	}
}

// Tx is one transaction. Every function of this package that reads or writes takes one.
type Tx struct {
	g   *gorm.DB
	ctx context.Context
}

// Context is the context the transaction runs in.
func (tx *Tx) Context() context.Context { return tx.ctx }

// Write runs fn in one writing transaction, which holds the database's write lock
// from its start, and makes sure first that this is still the server. name
// identifies the commit to tests.
func (d *DB) Write(ctx context.Context, name string, fn func(*Tx) error) error {
	if d.crashed.Load() {
		return ErrCrashed
	}
	err := d.w.WithContext(ctx).Transaction(func(g *gorm.DB) error {
		tx := &Tx{g: g, ctx: ctx}
		if d.epoch != 0 {
			var now int64
			if err := g.Raw("select epoch from server_epoch").Row().Scan(&now); err != nil {
				return err
			}
			if now != d.epoch {
				return ErrReplaced
			}
		}
		if err := fn(tx); err != nil {
			return err
		}
		return d.hook("before", name)
	})
	if err != nil {
		return err
	}
	return d.hook("after", name)
}

// Read runs fn in a transaction that only reads. It does not wait for writers.
func (d *DB) Read(ctx context.Context, fn func(*Tx) error) error {
	if d.crashed.Load() {
		return ErrCrashed
	}
	return d.r.WithContext(ctx).Transaction(func(g *gorm.DB) error {
		return fn(&Tx{g: g, ctx: ctx})
	})
}

// Nested runs fn in a part of tx that is undone alone if fn fails.
func (tx *Tx) Nested(fn func(*Tx) error) error {
	return tx.g.Transaction(func(g *gorm.DB) error { return fn(&Tx{g: g, ctx: tx.ctx}) })
}

func (d *DB) hook(stage, name string) error {
	if d.crashed.Load() {
		return ErrCrashed
	}
	if d.Hook == nil {
		return nil
	}
	if err := d.Hook(stage, name); err != nil {
		d.crashed.Store(true)
		return ErrCrashed
	}
	return nil
}

// servers holds the databases in memory that have a server, since they have no
// folder to lock.
var servers sync.Map

// BecomeServer makes this process the only one that may change state. A lock on
// a file beside the database keeps a second server from starting. The epoch
// catches a server that was replaced all the same: every writing transaction
// checks it.
func (d *DB) BecomeServer(ctx context.Context) error {
	if d.mem != "" {
		if _, taken := servers.LoadOrStore(d.mem, d); taken {
			return ErrAnotherServer
		}
	} else {
		f, err := os.OpenFile(d.path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return err
		}
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			f.Close()
			if errors.Is(err, syscall.EWOULDBLOCK) {
				return ErrAnotherServer
			}
			return err
		}
		d.lock = f
	}
	d.epoch = 0
	var epoch int64
	err := d.Write(ctx, "become server", func(tx *Tx) error {
		return tx.g.Raw("update server_epoch set epoch = epoch + 1 returning epoch").Row().Scan(&epoch)
	})
	if err != nil {
		d.unlock()
		return err
	}
	d.epoch = epoch
	return nil
}

// unlock lets another server start.
func (d *DB) unlock() {
	if d.mem != "" {
		servers.CompareAndDelete(d.mem, d)
	}
	if d.lock != nil {
		d.lock.Close()
		d.lock = nil
	}
}

// holdEvery is how often HoldLock looks.
var holdEvery = 2 * time.Second

// HoldLock returns when another server has taken over, or ctx ends.
func (d *DB) HoldLock(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(holdEvery):
		}
		var now int64
		err := d.Read(ctx, func(tx *Tx) error { return tx.g.Raw("select epoch from server_epoch").Row().Scan(&now) })
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return fmt.Errorf("cannot read the server's count: %w", err)
		}
		if now != d.epoch {
			return ErrReplaced
		}
	}
}
