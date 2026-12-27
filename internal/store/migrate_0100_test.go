package store

import (
	"context"
	"path/filepath"
	"testing"
)

// 0100 keeps a fleet-scope grant made before it, with its one known write as both the first and the last.
func TestFleetScopeGrantUpdateMigration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "data")
	s, err := Open(ctx, Options{DataDir: dir, Migrations: embeddedUpTo(t, "0096")})
	if err != nil {
		t.Fatal(err)
	}
	mustExec(ctx, t, s, `INSERT INTO nodes (id, name, state, created_at, created_by, updated_at) VALUES ('nod_1', 'n1', 'active', 0, 't', 0)`)
	mustExec(ctx, t, s, `INSERT INTO spaces (id, slug, name, node_id, state, workdir, created_at, created_by, updated_at)
		VALUES ('spc_a', 'aaa', 'A', 'nod_1', 'active', 'a', 0, 't', 0)`)
	mustExec(ctx, t, s, `INSERT INTO event_fleet_scope_grants (space_id, reason, granted_at, granted_by) VALUES ('spc_a', 'ops', 7, 'usr_1')`)
	_ = s.Close()
	if s, err = Open(ctx, Options{DataDir: dir}); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if n := queryInt(ctx, t, s, `SELECT count(*) FROM event_fleet_scope_grants
		WHERE reason = 'ops' AND granted_at = 7 AND granted_by = 'usr_1' AND updated_at = 7 AND updated_by = 'usr_1'`); n != 1 {
		t.Fatal("the grant did not keep its time and administrator")
	}
}
