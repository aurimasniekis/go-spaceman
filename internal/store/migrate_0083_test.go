package store

import (
	"context"
	"path/filepath"
	"testing"
)

// 0083 adds the drain to nodes (ADR-0127): a database at 0082 upgrades and keeps its nodes, which are not draining. Only
// the three modes are accepted, and a deadline only with park.
func TestNodeDrainMigrationFrom0082(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "data")
	s, err := Open(ctx, Options{DataDir: dir, Migrations: embeddedUpTo(t, "0082")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.wdb.ExecContext(ctx, `INSERT INTO nodes (id, name, state, capacity_override, created_at, created_by, updated_at)
		VALUES ('nod_1', 'n1', 'active', 7, 0, 't', 0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.wdb.ExecContext(ctx, `UPDATE nodes SET drain_mode = 'wait'`); err == nil {
		t.Fatal("0082 already has drain_mode")
	}
	_ = s.Close()

	s, err = Open(ctx, Options{DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var mode string
	var capacity int
	var started, deadline *int64
	if err := s.rdb.QueryRowContext(ctx, `SELECT drain_mode, drain_started_at, drain_deadline, capacity_override FROM nodes WHERE id = 'nod_1'`).
		Scan(&mode, &started, &deadline, &capacity); err != nil || mode != "" || started != nil || deadline != nil || capacity != 7 {
		t.Fatalf("after the upgrade: %q %v %v %d %v", mode, started, deadline, capacity, err)
	}
	for _, c := range []struct {
		mode     string
		deadline any
		ok       bool
	}{{"wait", nil, true}, {"stop", nil, true}, {"park", 5, true}, {"wait", 5, false}, {"stop", 5, false}, {"", 5, false}, {"pause", nil, false}, {"", nil, true}} {
		if _, err := s.wdb.ExecContext(ctx, `UPDATE nodes SET drain_mode = ?, drain_deadline = ?`, c.mode, c.deadline); (err == nil) != c.ok {
			t.Errorf("mode %q, deadline %v: %v", c.mode, c.deadline, err)
		}
	}
}
