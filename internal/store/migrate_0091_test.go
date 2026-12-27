package store

import (
	"context"
	"path/filepath"
	"testing"
)

// 0091 rebuilds event_waits for two more kinds: the waits and their indexes stay.
func TestGitLabWaitsMigrationKeepsWaits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "data")
	s, err := Open(ctx, Options{DataDir: dir, Migrations: embeddedUpTo(t, "0087")})
	if err != nil {
		t.Fatal(err)
	}
	wait := func(id, kind, hash string) string {
		return `INSERT INTO event_waits (id, space_id, instance_id, created_run_id, run_kind, kind, repository, matcher_json, matcher_hash,
			lookback, deadline, created_by, created_at) VALUES ('` + id + `', 'spc_a', 'ins', 'run', 'worker', '` + kind + `', 'o/r', '{}', '` + hash + `', 0, 5, 't', 1)`
	}
	mustExec(ctx, t, s, `INSERT INTO nodes (id, name, state, created_at, created_by, updated_at) VALUES ('nod_1', 'n1', 'active', 0, 't', 0)`)
	mustExec(ctx, t, s, `INSERT INTO spaces (id, slug, name, node_id, state, workdir, created_at, created_by, updated_at)
		VALUES ('spc_a', 'aaa', 'A', 'nod_1', 'active', 'a', 0, 't', 0)`)
	mustExec(ctx, t, s, wait("ewt_1", "workflow_run", "h1"))
	const schema = `SELECT count(*) FROM sqlite_master WHERE tbl_name = 'event_waits' AND type = 'index' AND name LIKE '%event_waits_%'`
	indexes := queryInt(ctx, t, s, schema)
	if _, err := s.wdb.ExecContext(ctx, wait("ewt_2", "gitlab_pipeline", "h2")); err == nil {
		t.Fatal("the old table takes the new kind: the test shows nothing")
	}
	_ = s.Close()
	if s, err = Open(ctx, Options{DataDir: dir}); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	mustExec(ctx, t, s, wait("ewt_2", "gitlab_pipeline", "h2"))
	mustExec(ctx, t, s, wait("ewt_3", "gitlab_merge_request", "h3"))
	if n := queryInt(ctx, t, s, "SELECT count(*) FROM event_waits WHERE id = 'ewt_1' AND matcher_hash = 'h1' AND state = 'open' AND version = 1"); n != 1 {
		t.Fatalf("%d of the earlier waits", n)
	}
	if n := queryInt(ctx, t, s, schema); n != indexes || n != 6 { // five named ones and the primary key's
		t.Fatalf("%d indexes, %d before", n, indexes)
	}
	if _, err := s.wdb.ExecContext(ctx, wait("ewt_4", "workflow_run", "h1")); err == nil {
		t.Fatal("the unique index on open waits is gone")
	}
}
