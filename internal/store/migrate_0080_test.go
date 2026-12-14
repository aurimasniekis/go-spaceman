package store

import (
	"context"
	"path/filepath"
	"testing"
)

// 0080 rebuilds messages for event-wait results (ADR-0123 §6.2, §9.3): a database at 0079 upgrades and keeps its messages
// with every column, to_kind instance is accepted and an unknown one still refused, routed_from and route_reason start
// empty, the indexes are back (the dedup index still unique), and messages still go with their space.
func TestMessagesInstanceMigrationFrom0079(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "data")
	s, err := Open(ctx, Options{DataDir: dir, Migrations: embeddedUpTo(t, "0079")})
	if err != nil {
		t.Fatal(err)
	}
	ins := `INSERT INTO messages (id, space_id, from_kind, from_id, from_label, to_kind, to_id, kind, subject, body, correlation_id, reply_to, dedup_key, state,
		available_at, delivered_via, notice_command, noticed_at, acknowledged_at, acknowledged_by, resolved_at, resolution, created_at, version, deliver_at)
		VALUES (?, 'spc_a', 'run', 'run_1', 'w (worker)', ?, 'ins_1', 'request', 'subj', 'body', 'cor', 'msg_0', ?, 'available', 2, 'mcp_fetch', 'cmd_1', 3, 4,
		'run_2', 5, 'res', 6, 7, 8)`
	for _, q := range []string{
		`INSERT INTO nodes (id, name, state, created_at, created_by, updated_at) VALUES ('nod_1', 'n1', 'active', 0, 't', 0)`,
		`INSERT INTO spaces (id, slug, name, node_id, state, workdir, created_at, created_by, updated_at) VALUES ('spc_a', 'aaa', 'A', 'nod_1', 'active', 'a', 0, 't', 0)`,
	} {
		if _, err := s.wdb.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if _, err := s.wdb.ExecContext(ctx, ins, "msg_1", "run", "k1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.wdb.ExecContext(ctx, ins, "msg_2", "instance", "k2"); err == nil {
		t.Fatal("0079 already accepts to_kind instance")
	}
	_ = s.Close()

	s, err = Open(ctx, Options{DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	cur, latest, err := SchemaVersions(ctx, s.rdb, EmbeddedMigrations())
	if err != nil || cur != latest || latest < 80 {
		t.Fatalf("after the upgrade: version %d of %d, %v; want all applied, at least 0080", cur, latest, err)
	}
	var (
		fromKind, fromID, label, toKind, toID, kind, subject, body, corr, reply, dedup, state, via, cmd, by, res, routedFrom, reason string
		avail, noticed, acked, resolved, created, version, deliver                                                                   int64
	)
	if err := s.rdb.QueryRowContext(ctx, `SELECT from_kind, from_id, from_label, to_kind, to_id, kind, subject, body, correlation_id, reply_to, dedup_key, state,
		available_at, delivered_via, notice_command, noticed_at, acknowledged_at, acknowledged_by, resolved_at, resolution, created_at, version, deliver_at,
		routed_from, route_reason FROM messages WHERE id = 'msg_1'`).Scan(&fromKind, &fromID, &label, &toKind, &toID, &kind, &subject, &body, &corr, &reply,
		&dedup, &state, &avail, &via, &cmd, &noticed, &acked, &by, &resolved, &res, &created, &version, &deliver, &routedFrom, &reason); err != nil {
		t.Fatal(err)
	}
	if fromKind != "run" || fromID != "run_1" || label != "w (worker)" || toKind != "run" || toID != "ins_1" || kind != "request" || subject != "subj" ||
		body != "body" || corr != "cor" || reply != "msg_0" || dedup != "k1" || state != "available" || avail != 2 || via != "mcp_fetch" || cmd != "cmd_1" ||
		noticed != 3 || acked != 4 || by != "run_2" || resolved != 5 || res != "res" || created != 6 || version != 7 || deliver != 8 || routedFrom != "" || reason != "" {
		t.Fatalf("msg_1 after the upgrade: %s %s %s %s %s %s %s %s %s %s %s %s %d %s %s %d %d %s %d %s %d %d %d %q %q", fromKind, fromID, label, toKind, toID,
			kind, subject, body, corr, reply, dedup, state, avail, via, cmd, noticed, acked, by, resolved, res, created, version, deliver, routedFrom, reason)
	}
	if _, err := s.wdb.ExecContext(ctx, ins, "msg_2", "instance", "k2"); err != nil {
		t.Fatalf("to_kind instance refused: %v", err)
	}
	if _, err := s.wdb.ExecContext(ctx, ins, "msg_3", "moon", "k3"); err == nil {
		t.Error("an unknown to_kind was accepted")
	}
	if _, err := s.wdb.ExecContext(ctx, ins, "msg_4", "run", "k1"); err == nil {
		t.Error("a repeated dedup key of one sender was accepted")
	}
	var n int
	for _, ix := range []string{"ix_messages_inbox", "ix_messages_notice", "ux_messages_dedup", "ix_messages_scheduled", "ix_messages_from"} {
		if err := s.rdb.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = ?`, ix).Scan(&n); err != nil || n != 1 {
			t.Errorf("index %s: %d %v", ix, n, err)
		}
	}
	if _, err := s.wdb.ExecContext(ctx, `DELETE FROM spaces WHERE id = 'spc_a'`); err != nil {
		t.Fatal(err)
	}
	if err := s.rdb.QueryRowContext(ctx, `SELECT count(*) FROM messages`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("messages left after the space was deleted: %d, %v", n, err)
	}
}
