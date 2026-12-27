package store

import (
	"context"
	"path/filepath"
	"testing"
)

// 0097 rebuilds the relocations (ADR-0037): every row keeps its values, nothing was asked, a source folder can be kept, and
// the table's rules still hold.
func TestRelocationKeptMigration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "data")
	s, err := Open(ctx, Options{DataDir: dir, Migrations: embeddedUpTo(t, "0096")})
	if err != nil {
		t.Fatal(err)
	}
	const insert = `INSERT INTO relocations (id, space_id, source_node_id, dest_node_id, mode, state, blocked_step, dirty_policy, stop_runs, recovery, retain_days,
		acknowledgement, repos_json, report_json, issues_json, loss_json, export_json, prepare_json, step_command_id, release_command_id, generation_before,
		generation_after, paused_space, error, source_state, retain_until, version, created_at, created_by, updated_at, finished_at) VALUES `
	for _, q := range []string{
		`INSERT INTO nodes (id, name, state, created_at, created_by, updated_at) VALUES ('nod_1', 'n1', 'active', 0, 't', 0), ('nod_2', 'n2', 'active', 0, 't', 0)`,
		`INSERT INTO spaces (id, slug, name, node_id, state, workdir, created_at, created_by, updated_at) VALUES ('spc_a', 'a', 'A', 'nod_1', 'active', 'a', 0, 't', 0)`,
		insert + `('rlc_1', 'spc_a', 'nod_1', 'nod_2', 'clean', 'done', 'check', 'export', 1, 'retain', 7, 'ack', '[1]', 'rep', '[2]', 'loss', 'exp', 'prep', 'c1', 'c2',
			3, 4, 1, 'err', 'retained', 99, 5, 11, 'who', 12, 13)`,
	} {
		if _, err := s.wdb.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	// Every column but the new one, as one text.
	const row = `SELECT concat_ws('|', id, space_id, source_node_id, dest_node_id, mode, state, blocked_step, dirty_policy, stop_runs, recovery, retain_days,
		acknowledgement, repos_json, report_json, issues_json, loss_json, export_json, prepare_json, step_command_id, release_command_id, generation_before,
		generation_after, paused_space, error, source_state, retain_until, version, created_at, created_by, updated_at, finished_at) FROM relocations`
	var before, after, asked string
	if err := s.rdb.QueryRowContext(ctx, row).Scan(&before); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()

	s, err = Open(ctx, Options{DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.rdb.QueryRowContext(ctx, row).Scan(&after); err != nil || after != before {
		t.Fatalf("the row changed\n%s\n%s\n%v", before, after, err)
	}
	if err := s.rdb.QueryRowContext(ctx, `SELECT ignored_asked FROM relocations`).Scan(&asked); err != nil || asked != "" {
		t.Fatalf("asked %q %v", asked, err)
	}
	const short = `INSERT INTO relocations (id, space_id, source_node_id, dest_node_id, mode, state, created_at, created_by, updated_at) VALUES `
	for _, c := range []struct {
		q  string
		ok bool
	}{
		{`UPDATE relocations SET source_state = 'kept'`, true},
		{`UPDATE relocations SET source_state = 'other'`, false},
		{short + `('rlc_2', 'spc_a', 'nod_1', 'nod_2', 'clean', 'draining', 0, 't', 0)`, true},
		{short + `('rlc_3', 'spc_a', 'nod_1', 'nod_2', 'clean', 'draining', 0, 't', 0)`, false},
		{short + `('rlc_4', 'spc_none', 'nod_1', 'nod_2', 'clean', 'done', 0, 't', 0)`, false},
		{`DELETE FROM spaces`, true},
	} {
		if _, err := s.wdb.ExecContext(ctx, c.q); (err == nil) != c.ok {
			t.Errorf("%s: %v", c.q, err)
		}
	}
	var n int
	if err := s.rdb.QueryRowContext(ctx, `SELECT count(*) FROM relocations`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d relocations outlived their space (%v)", n, err)
	}
}
