package store

import (
	"context"
	"path/filepath"
	"testing"
)

// 0096 adds the slot requests and reservations (ADR-0131): a database at the version before it upgrades, its waits are
// not fresh retries and claim nothing, nobody waits, a space has one request and both go with their space.
func TestNodeSlotsMigration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "data")
	s, err := Open(ctx, Options{DataDir: dir, Migrations: embeddedUpTo(t, "0095")})
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO nodes (id, name, state, created_at, created_by, updated_at) VALUES ('nod_1', 'n1', 'active', 0, 't', 0)`,
		`INSERT INTO spaces (id, slug, name, node_id, state, workdir, created_at, created_by, updated_at) VALUES ('spc_a', 'a', 'A', 'nod_1', 'active', 'a', 0, 't', 0)`,
		`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, desired, observed, launch_json, created_at, created_by, updated_at)
			VALUES ('run_1', 'spc_a', 'nod_1', 1, 'worker', 'w', 'claude-code', 'ins_1', 'stopped', 'exited', '{}', 0, 't', 0)`,
		`INSERT INTO limit_waits (id, space_id, run_id, run_kind, role, node_id, instance_id, harness, launch_json, resume_at, created_at, updated_at)
			VALUES ('lwt_1', 'spc_a', 'run_1', 'worker', 'w', 'nod_1', 'ins_1', 'claude-code', '{}', 5, 0, 0)`,
	} {
		if _, err := s.wdb.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	_ = s.Close()

	s, err = Open(ctx, Options{DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var fresh, requests int
	var claim *int64
	if err := s.rdb.QueryRowContext(ctx, `SELECT fresh_retry, slot_claim_from, (SELECT count(*) FROM node_slot_requests) FROM limit_waits WHERE id = 'lwt_1'`).
		Scan(&fresh, &claim, &requests); err != nil || fresh != 0 || claim != nil || requests != 0 {
		t.Fatalf("after the upgrade: %d %v %d %v", fresh, claim, requests, err)
	}
	for _, c := range []struct {
		q  string
		ok bool
	}{
		{`INSERT INTO node_slot_requests (space_id, id, since, control_asked) VALUES ('spc_a', 'nsr_1', 1, 1)`, true},
		{`INSERT INTO node_slot_requests (space_id, id, since, control_asked) VALUES ('spc_a', 'nsr_2', 2, 1)`, false},
		{`UPDATE node_slot_requests SET hold_wait_id = 'lwt_1'`, false},
		{`UPDATE node_slot_requests SET hold_wait_id = 'lwt_1', hold_until = 9`, true},
		{`INSERT INTO node_slot_reservations VALUES ('nod_1', 'spc_a', 0, 0, 't', 0, 't')`, false},
		{`INSERT INTO node_slot_reservations VALUES ('nod_1', 'spc_a', 256, 0, 't', 0, 't')`, true},
		{`DELETE FROM runs`, true},
		{`DELETE FROM spaces`, true},
	} {
		if _, err := s.wdb.ExecContext(ctx, c.q); (err == nil) != c.ok {
			t.Errorf("%s: %v", c.q, err)
		}
	}
	if err := s.rdb.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM node_slot_requests) + (SELECT count(*) FROM node_slot_reservations)`).Scan(&requests); err != nil || requests != 0 {
		t.Fatalf("%d rows outlived their space (%v)", requests, err)
	}
}
