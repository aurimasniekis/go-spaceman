package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
)

// RehearseMigrations checks that this binary can open and migrate the database in dir, without changing it and while
// another process has it open: it copies the database, then opens and migrates the copy, which it deletes afterwards. It
// returns the database's version and the one it migrates to; from is 0 when there is no database yet. A database of a newer
// binary fails with ErrSchemaTooNew.
func RehearseMigrations(ctx context.Context, dir string, migrations fs.FS) (from, to int64, err error) {
	fi, err := os.Stat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, err
	}
	// Another user's run would leave files the owner can't open (SQLite creates -wal and -shm even to read).
	if err := CheckPrivate(dir, fi); err != nil {
		return 0, 0, err
	}
	path := filepath.Join(dir, DBFile)
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return 0, 0, nil
	} else if err != nil {
		return 0, 0, err
	}
	tmp, err := os.MkdirTemp(dir, "rehearse-") // 0700, on the same filesystem
	if err != nil {
		return 0, 0, err
	}
	defer func() {
		if rerr := os.RemoveAll(tmp); err == nil && rerr != nil {
			err = fmt.Errorf("remove the copy: %w", rerr)
		}
	}()
	if err := copyDatabase(ctx, path, filepath.Join(tmp, DBFile)); err != nil {
		return 0, 0, err
	}
	s, err := Open(ctx, Options{DataDir: tmp, Migrations: migrations, SkipMigrate: true})
	if err != nil {
		return 0, 0, err
	}
	from, to, err = SchemaVersions(ctx, s.wdb, migrations)
	if cerr := s.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return 0, 0, err
	}
	s, err = Open(ctx, Options{DataDir: tmp, Migrations: migrations, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		return from, to, err
	}
	return from, to, s.Close()
}

// copyDatabase writes a consistent copy of the database at path to dest through a read-only connection.
func copyDatabase(ctx context.Context, path, dest string) error {
	q := baseDSN(DefaultBusyTimeout)
	q.Set("mode", "ro")
	d, err := sql.Open("sqlite", "file:"+path+"?"+q.Encode())
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	d.SetMaxOpenConns(1)
	return snapshot(ctx, func(ctx context.Context, q string, args ...any) error {
		_, err := d.ExecContext(ctx, q, args...)
		return classify(err)
	}, dest)
}
