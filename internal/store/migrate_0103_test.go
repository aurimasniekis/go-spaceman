package store

import (
	"path/filepath"
	"strings"
	"testing"
)

// 0103 adds the hand-overs to a database with items, tasks and attachments: nothing existing changes, no file is handed
// over by it, and deleting the space, its tasks or an attachment deletes the hand-overs.
func TestMigration0103RequesterFiles(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "data")
	s, err := Open(ctx, Options{DataDir: dir, Migrations: embeddedUpTo(t, "0102")})
	if err != nil {
		t.Fatal(err)
	}
	exec := func(q string) {
		t.Helper()
		if _, err := s.wdb.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for _, q := range []string{
		`INSERT INTO nodes (id, name, state, created_at, created_by, updated_at) VALUES ('nod_1', 'n1', 'active', 0, 't', 0)`,
		`INSERT INTO spaces (id, slug, name, node_id, state, workdir, created_at, created_by, updated_at) VALUES ('spc_a', 'aaa', 'A', 'nod_1', 'active', 'a', 0, 't', 0)`,
		`INSERT INTO tasks (id, space_id, title, rank, status, created_at, created_by, updated_at) VALUES ('tsk_1', 'spc_a', 'T', 1, 'running', 0, 't', 0), ('tsk_2', 'spc_a', 'T', 2, 'done', 0, 't', 0)`,
		`INSERT INTO inbox_items (id, space_id, source_kind, source_id, source_token_id, title, content_type, linked_kind, linked_id, received_at, created_by, updated_at)
			VALUES ('inb_1', 'spc_a', 'operator', 'usr_1', 'atk_1', 'I', 'text/markdown', 'task', 'tsk_1', 0, 't', 0),
			('inb_2', 'spc_a', 'operator', 'usr_1', '', 'I', 'text/markdown', '', '', 0, 't', 0)`,
		`INSERT INTO attachments (id, space_id, sha256, size, mime, name, uploaded_by, created_at) VALUES ('att_1', 'spc_a', 's1', 1, 'text/plain', 'a', 't', 0), ('att_2', 'spc_a', 's2', 1, 'text/plain', 'b', 't', 0)`,
		`INSERT INTO attachment_refs (attachment_id, owner_kind, owner_id, created_at) VALUES ('att_1', 'inbox_item', 'inb_1', 0)`,
	} {
		exec(q)
	}
	_ = s.Close()
	if s, err = Open(ctx, Options{DataDir: dir}); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	count := func(q string) int { t.Helper(); return queryInt(ctx, t, s, q) }
	if count("SELECT count(*) FROM requester_files") != 0 || count("SELECT count(*) FROM inbox_items") != 2 || count("SELECT count(*) FROM tasks") != 2 ||
		count("SELECT count(*) FROM attachments") != 2 || count("SELECT count(*) FROM attachment_refs") != 1 {
		t.Fatal("the migration changed existing rows or handed a file over")
	}
	if n := count("SELECT count(*) FROM attachments WHERE uploaded_token_id IS NULL"); n != 2 {
		t.Fatalf("%d of 2 older uploads have no known token", n)
	}
	exec(`INSERT INTO requester_files (task_id, attachment_id, handed_over_by, handed_over_at) VALUES ('tsk_1', 'att_1', 'r', 1), ('tsk_1', 'att_2', 'r', 1), ('tsk_2', 'att_2', 'r', 1)`)
	if _, err := s.wdb.ExecContext(ctx, `INSERT INTO requester_files (task_id, attachment_id, handed_over_by, handed_over_at) VALUES ('tsk_1', 'att_1', 'r', 2)`); err == nil {
		t.Fatal("the same file twice for a task")
	}
	exec("DELETE FROM attachments WHERE id = 'att_1'")
	if n := count("SELECT count(*) FROM requester_files"); n != 2 {
		t.Fatalf("%d hand-overs after an attachment went, want 2", n)
	}
	exec("DELETE FROM spaces WHERE id = 'spc_a'")
	if n := count("SELECT count(*) FROM requester_files"); n != 0 {
		t.Fatalf("%d hand-overs of a purged space", n)
	}
}

// The items of a task are found through their index: every hand-over, and retention for each handed-over file, asks.
func TestItemsLinkedToTaskUseTheirIndex(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, err := Open(ctx, Options{DataDir: filepath.Join(t.TempDir(), "data")})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	plan := queryPlan(ctx, t, s, "SELECT id, version FROM inbox_items WHERE linked_kind = 'task' AND linked_id = 'x' AND space_id = 'y' ORDER BY id")
	if !strings.Contains(plan, "ix_inbox_linked_task") {
		t.Fatalf("plan:\n%s", plan)
	}
}
