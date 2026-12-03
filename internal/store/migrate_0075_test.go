package store

import (
	"context"
	"path/filepath"
	"testing"
)

// 0075 adds role_grants.permissions and inbox_items.source_token_id (ADR-0117): a database at 0074 keeps its grants as
// whole roles (an empty list) and its inbox items as filed without a token (an empty token ID), so nothing an own-item
// read returns predates it.
func TestScopedGrantsMigrationFrom0074(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "data")
	s, err := Open(ctx, Options{DataDir: dir, Migrations: embeddedUpTo(t, "0074")})
	if err != nil {
		t.Fatal(err)
	}
	if hasColumn(ctx, t, s, "role_grants", "permissions") || hasColumn(ctx, t, s, "inbox_items", "source_token_id") {
		t.Fatal("0074 already has the 0075 columns")
	}
	for _, q := range []string{
		`INSERT INTO role_grants (subject, role, domain, source, created_at, created_by) VALUES ('token:atk_1', 'operator', '*', 'token', 0, 't')`,
		`INSERT INTO nodes (id, name, state, created_at, created_by, updated_at) VALUES ('nod_1', 'n1', 'active', 0, 't', 0)`,
		`INSERT INTO spaces (id, slug, name, node_id, state, workdir, created_at, created_by, updated_at) VALUES ('spc_1', 'sss', 'S', 'nod_1', 'active', 's', 0, 't', 0)`,
	} {
		if _, err := s.wdb.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if _, err := s.wdb.ExecContext(ctx, `INSERT INTO inbox_items (id, space_id, source_kind, source_id, title, content_type, received_at, created_by, updated_at)
		VALUES ('inb_1', 'spc_1', 'operator', 'usr_1', 'x', 'text/markdown', 0, 'usr_1', 0)`); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()

	s, err = Open(ctx, Options{DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	cur, latest, err := SchemaVersions(ctx, s.rdb, EmbeddedMigrations())
	if err != nil || cur != latest || latest < 75 {
		t.Fatalf("after the upgrade: version %d of %d, %v; want all applied, at least 0075", cur, latest, err)
	}
	var perms, tok string
	if err := s.rdb.QueryRowContext(ctx, `SELECT permissions FROM role_grants WHERE subject = 'token:atk_1'`).Scan(&perms); err != nil || perms != "" {
		t.Fatalf("existing grant: permissions %q, %v; want '' (the whole role)", perms, err)
	}
	if err := s.rdb.QueryRowContext(ctx, `SELECT source_token_id FROM inbox_items WHERE id = 'inb_1'`).Scan(&tok); err != nil || tok != "" {
		t.Fatalf("existing item: source_token_id %q, %v; want ''", tok, err)
	}
}
