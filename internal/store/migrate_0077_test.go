package store

import (
	"context"
	"path/filepath"
	"testing"
)

// 0077 adds the disk usage tables (ADR-0121): a database at 0076 keeps its nodes and gains empty tables that cascade
// with the node.
func TestDiskUsageMigrationFrom0076(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "data")
	s, err := Open(ctx, Options{DataDir: dir, Migrations: embeddedUpTo(t, "0076")})
	if err != nil {
		t.Fatal(err)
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
	if err != nil || cur != latest || latest < 77 {
		t.Fatalf("after the upgrade: version %d of %d, %v; want all applied, at least 0077", cur, latest, err)
	}
	for _, q := range []string{
		`INSERT INTO disk_usage (node_id, space_id, category, bytes, files, complete) VALUES ('nod_1', '', 'journal', 1, 1, 1)`,
		`INSERT INTO disk_usage_scans (node_id, scan_id, started_at, finished_at, reported_at, complete, interval_us, fs_total, fs_free) VALUES ('nod_1', 's', 0, 0, 0, 1, 0, 0, 0)`,
		`INSERT INTO disk_usage_daily (node_id, space_id, day, bytes) VALUES ('nod_1', 'spc_a', 0, 1)`,
		`DELETE FROM nodes WHERE id = 'nod_1'`,
	} {
		if _, err := s.wdb.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for _, tb := range []string{"disk_usage", "disk_usage_scans", "disk_usage_daily"} {
		var n int
		if err := s.rdb.QueryRowContext(ctx, `SELECT count(*) FROM `+tb).Scan(&n); err != nil || n != 0 {
			t.Errorf("%s: %d rows after the node was deleted (%v)", tb, n, err)
		}
	}
}
