// Package store opens the database, migrates it and runs transactions.
package store

import (
	"context"
	"crypto/sha256"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Any bigints will do, as long as nothing else in the database uses them.
const (
	migrateLock = 7117001
	serverLock  = 7117002
)

var (
	ErrAnotherServer = errors.New("another Balto server is already using this database")
	ErrReplaced      = errors.New("another server has taken over this database")
	ErrCrashed       = errors.New("crashed by a test")
)

type DB struct {
	Pool  *pgxpool.Pool
	epoch int64
	lock  *pgx.Conn

	// Hook lets a test crash the server around a commit. stage is "before" or "after".
	Hook    func(stage, name string) error
	crashed atomic.Bool
}

// Version names the migrations as they are now. It changes whenever one of them does.
func Version() string {
	h := sha256.New()
	files, _ := fs.Glob(migrations, "migrations/*.sql")
	for _, f := range files {
		b, _ := migrations.ReadFile(f)
		fmt.Fprintf(h, "%s %d\n", f, len(b))
		h.Write(b)
	}
	return fmt.Sprintf("%x", h.Sum(nil))[:16]
}

func Open(ctx context.Context, url string) (*DB, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return &DB{Pool: pool}, nil
}

func (d *DB) Close() {
	if d.lock != nil {
		c, cancel := context.WithTimeout(context.Background(), time.Second)
		d.lock.Close(c)
		cancel()
	}
	d.Pool.Close()
}

// Migrate applies the migrations that this database has not had yet.
func (d *DB) Migrate(ctx context.Context) error {
	return pgx.BeginFunc(ctx, d.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "select pg_advisory_xact_lock($1)", migrateLock); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "create table if not exists migrations (name text primary key)"); err != nil {
			return err
		}
		files, err := fs.Glob(migrations, "migrations/*.sql")
		if err != nil {
			return err
		}
		for _, f := range files {
			tag, err := tx.Exec(ctx, "insert into migrations values ($1) on conflict do nothing", f)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				continue
			}
			sql, err := migrations.ReadFile(f)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, string(sql)); err != nil {
				return fmt.Errorf("%s: %w", f, err)
			}
		}
		return nil
	})
}

// BecomeServer makes this process the only one that may change state. The
// advisory lock keeps a second server from starting. The epoch catches the
// moment between losing that lock and noticing it: every transaction checks it.
func (d *DB) BecomeServer(ctx context.Context) error {
	conn, err := pgx.ConnectConfig(ctx, d.Pool.Config().ConnConfig.Copy())
	if err != nil {
		return err
	}
	var got bool
	if err := conn.QueryRow(ctx, "select pg_try_advisory_lock($1)", serverLock).Scan(&got); err != nil || !got {
		conn.Close(ctx)
		if err == nil {
			err = ErrAnotherServer
		}
		return err
	}
	d.lock = conn
	return d.Pool.QueryRow(ctx, "update server_epoch set epoch = epoch + 1 returning epoch").Scan(&d.epoch)
}

// HoldLock returns when the server lock's connection is lost or ctx ends.
func (d *DB) HoldLock(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(2 * time.Second):
		}
		c, cancel := context.WithTimeout(ctx, 5*time.Second)
		_, err := d.lock.Exec(c, "select 1")
		cancel()
		if err != nil && ctx.Err() == nil {
			return fmt.Errorf("lost the server lock: %w", err)
		}
	}
}

// Tx runs fn in one transaction. name identifies the commit to tests.
func (d *DB) Tx(ctx context.Context, name string, fn func(pgx.Tx) error) error {
	if d.crashed.Load() {
		return ErrCrashed
	}
	var opts pgx.TxOptions
	if d.epoch != 0 {
		// One message begins the transaction and makes sure that this is still the server.
		opts.BeginQuery = fmt.Sprintf("begin; select fenced(%d)", d.epoch)
	}
	err := pgx.BeginTxFunc(ctx, d.Pool, opts, func(tx pgx.Tx) error {
		if err := fn(tx); err != nil {
			return err
		}
		return d.hook("before", name)
	})
	var refused *pgconn.PgError
	if errors.As(err, &refused) && refused.Code == "BT001" {
		return ErrReplaced
	}
	if err != nil {
		return err
	}
	return d.hook("after", name)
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
