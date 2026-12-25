package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"
)

// ADR-0127 (`spaceman-agent check`): the rehearsal migrates a copy while the owner has the database open, sees what is only
// in the WAL, reports a failing or newer schema, and leaves the database and its folder as they were.
func TestRehearseMigrations(t *testing.T) {
	probe := &fstest.MapFile{Data: []byte("-- +goose Up\nCREATE TABLE store_space_probe (id INTEGER PRIMARY KEY, data BLOB);\nCREATE TABLE a (x INTEGER NOT NULL);\n")}
	v1 := fstest.MapFS{"0001_a.sql": probe}
	v2 := fstest.MapFS{"0001_a.sql": probe, "0002_b.sql": &fstest.MapFile{Data: []byte("-- +goose Up\nCREATE UNIQUE INDEX a_x ON a (x);\n")}}
	dir := filepath.Join(t.TempDir(), "journal")
	if from, to, err := RehearseMigrations(t.Context(), dir, v1); err != nil || from != 0 || to != 0 {
		t.Fatalf("no database: %d %d %v", from, to, err)
	}
	s, err := Open(t.Context(), Options{DataDir: dir, Migrations: v1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	entries := func() (names []string) {
		es, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range es {
			names = append(names, e.Name())
		}
		return names
	}
	before := len(entries())
	if from, to, err := RehearseMigrations(t.Context(), dir, v1); err != nil || from != 1 || to != 1 {
		t.Fatalf("current: %d %d %v", from, to, err)
	}
	if from, to, err := RehearseMigrations(t.Context(), dir, v2); err != nil || from != 1 || to != 2 {
		t.Fatalf("one behind: %d %d %v", from, to, err)
	}
	// Rows only in the WAL that the new index refuses: the migration would fail, and the rehearsal says so.
	if _, err := s.wdb.ExecContext(t.Context(), "INSERT INTO a (x) VALUES (1), (1)"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := RehearseMigrations(t.Context(), dir, v2); err == nil {
		t.Fatal("a failing migration passed")
	}
	if got := entries(); len(got) != before {
		t.Fatalf("the rehearsal left files behind: %v", got)
	}
	if cur, _, err := SchemaVersions(t.Context(), s.wdb, v1); err != nil || cur != 1 {
		t.Fatalf("the database moved to %d (%v)", cur, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	// Migrated by a newer binary, and with no owner running.
	dir2 := filepath.Join(t.TempDir(), "journal")
	s2, err := Open(t.Context(), Options{DataDir: dir2, Migrations: v2})
	if err != nil {
		t.Fatal(err)
	}
	if err := s2.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := RehearseMigrations(t.Context(), dir2, v1); !errors.Is(err, ErrSchemaTooNew) {
		t.Fatalf("newer: %v", err)
	}
	if err := os.Chmod(dir2, 0o755); err != nil { //nolint:gosec // the refused mode
		t.Fatal(err)
	}
	if _, _, err := RehearseMigrations(t.Context(), dir2, v2); err == nil {
		t.Fatal("a folder others can read passed")
	}
}
