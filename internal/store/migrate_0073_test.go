package store

import (
	"context"
	"path/filepath"
	"testing"
)

// 0073 adds nodes.offline_reported_at (ADR-0108): a database at 0072 keeps its nodes, none of them reported offline
// (a node down across the upgrade is reported once, after the grace, by the first central that runs 0073).
func TestNodeOfflineReportedMigrationFrom0072(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "data")
	s, err := Open(ctx, Options{DataDir: dir, Migrations: embeddedUpTo(t, "0072")})
	if err != nil {
		t.Fatal(err)
	}
	if hasColumn(ctx, t, s, "nodes", "offline_reported_at") {
		t.Fatal("0072 already has nodes.offline_reported_at")
	}
	if _, err := s.wdb.ExecContext(ctx, `INSERT INTO nodes (id, name, state, created_at, created_by, updated_at) VALUES ('nod_1', 'n1', 'active', 0, 't', 0)`); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()

	s, err = Open(ctx, Options{DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	cur, latest, err := SchemaVersions(ctx, s.rdb, EmbeddedMigrations())
	if err != nil || cur != latest || latest < 73 {
		t.Fatalf("after the upgrade: version %d of %d, %v; want all applied, at least 0073", cur, latest, err)
	}
	var reported *int64
	if err := s.rdb.QueryRowContext(ctx, `SELECT offline_reported_at FROM nodes WHERE id = 'nod_1'`).Scan(&reported); err != nil {
		t.Fatal(err)
	}
	if reported != nil {
		t.Errorf("existing node: offline_reported_at %d, want NULL", *reported)
	}
}
