package store

import (
	"context"
	"path/filepath"
	"testing"
)

// 0093 gives a subscription the template of its pinned version, and none to a custom one.
func TestSubscriptionTemplateMigration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "data")
	s, err := Open(ctx, Options{DataDir: dir, Migrations: embeddedUpTo(t, "0092")})
	if err != nil {
		t.Fatal(err)
	}
	mustExec(ctx, t, s, `INSERT INTO nodes (id, name, state, created_at, created_by, updated_at) VALUES ('nod_1', 'n1', 'active', 0, 't', 0)`)
	mustExec(ctx, t, s, `INSERT INTO spaces (id, slug, name, node_id, state, workdir, created_at, created_by, updated_at)
		VALUES ('spc_a', 'aaa', 'A', 'nod_1', 'active', 'a', 0, 't', 0)`)
	mustExec(ctx, t, s, `INSERT INTO event_connections (id, name, kind, url, creds_enc, client_id, created_at, created_by, updated_at)
		VALUES ('con_1', 'c', 'pulse', 'nats://localhost', x'01', 'c', 0, 't', 0)`)
	for _, id := range []string{"one", "two"} {
		mustExec(ctx, t, s, `INSERT INTO event_templates (id, slug, name, created_at, created_by, updated_at) VALUES ('`+id+`', '`+id+`', 'n', 0, 't', 0)`)
		mustExec(ctx, t, s, `INSERT INTO event_template_versions (id, template_id, version, status, definition_json, created_at, created_by)
			VALUES ('v_`+id+`', '`+id+`', 1, 'published', '{}', 0, 't')`)
	}
	sub := func(id, version, custom string) {
		mustExec(ctx, t, s, `INSERT INTO event_subscriptions (id, space_id, name, connection_id, template_id, template_version_id, custom_json,
			effective_subject, durable, created_at, created_by, updated_at) VALUES ('`+id+`', 'spc_a', '`+id+`', 'con_1', 'one', `+version+`, `+
			custom+`, 'evt.x', '`+id+`', 0, 't', 0)`)
	}
	sub("switched", "'v_two'", "NULL")
	sub("same", "'v_one'", "NULL")
	sub("custom", "NULL", "'{}'")
	_ = s.Close()
	if s, err = Open(ctx, Options{DataDir: dir}); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if n := queryInt(ctx, t, s, `SELECT count(*) FROM event_subscriptions WHERE (id = 'switched' AND template_id = 'two')
		OR (id = 'same' AND template_id = 'one') OR (id = 'custom' AND template_id IS NULL)`); n != 3 {
		t.Fatalf("%d of 3 subscriptions have their template", n)
	}
}
