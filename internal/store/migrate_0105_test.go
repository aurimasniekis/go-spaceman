package store

import (
	"path/filepath"
	"testing"
)

// 0105 marks no existing token as a connection and keeps every token and its grants.
func TestMigration0105MCPOAuth(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "data")
	s, err := Open(ctx, Options{DataDir: dir, Migrations: embeddedUpTo(t, "0104")})
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO users (id, email, display_name, enabled, provisioned_via, created_at, created_by, updated_at) VALUES ('usr_1', 'a@example.com', 'A', 1, 'admin', 0, 't', 0)`,
		`INSERT INTO api_tokens (id, user_id, name, mac, hint, created_at, expires_at) VALUES ('atk_1', 'usr_1', 'n', x'01', 'h', 0, 9)`,
	} {
		if _, err := s.wdb.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	_ = s.Close()
	if s, err = Open(ctx, Options{DataDir: dir}); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if n := queryInt(ctx, t, s, "SELECT count(*) FROM api_tokens WHERE id = 'atk_1' AND mcp_client_id = '' AND revoked_at IS NULL"); n != 1 {
		t.Fatalf("%d of 1 tokens unchanged", n)
	}
	if n := queryInt(ctx, t, s, "SELECT (SELECT count(*) FROM mcp_oauth_grants) + (SELECT count(*) FROM mcp_oauth_tokens)"); n != 0 {
		t.Fatalf("%d OAuth rows", n)
	}
}
