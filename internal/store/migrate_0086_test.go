package store

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// The nodes, spaces and Pulse connections of the 0086 tests. Every column of ecn_2 differs from its default.
var webhookBaseRows = []string{
	`INSERT INTO nodes (id, name, state, created_at, created_by, updated_at) VALUES ('nod_1', 'n1', 'active', 0, 't', 0)`,
	`INSERT INTO spaces (id, slug, name, node_id, state, workdir, created_at, created_by, updated_at) VALUES
		('spc_a', 'aaa', 'A', 'nod_1', 'archived', 'a', 0, 't', 0), ('spc_b', 'bbb', 'B', 'nod_1', 'active', 'b', 0, 't', 0)`,
	`INSERT INTO event_connections (id, name, kind, url, creds_enc, client_id, created_at, created_by, updated_at)
		VALUES ('ecn_1', 'main', 'pulse', 'nats://x', x'00', 'spaceman', 1, 't', 2)`,
	`INSERT INTO event_connections (id, name, kind, url, creds_enc, client_id, ca_pem, stream, enabled, version, created_at, created_by, updated_at)
		VALUES ('ecn_2', 'other', 'pulse', 'tls://y', x'0102ff', 'second', 'PEM', 'OTHER', 0, 7, 3, 'u', 4)`,
}

// Subscriptions of both connections, with a row in every table that hangs on them.
var webhookEventRows = []string{
	`INSERT INTO event_templates (id, slug, name, created_at, created_by, updated_at) VALUES ('etp_1', 'tpl', 'T', 0, 't', 0)`,
	`INSERT INTO event_template_versions (id, template_id, version, status, definition_json, created_at, created_by) VALUES ('etv_1', 'etp_1', 1, 'published', '{}', 0, 't')`,
	`INSERT INTO event_subscriptions (id, space_id, name, connection_id, template_id, template_version_id, follow, vars_json, effective_subject, durable, enabled,
			cursor_generation, applied_generation, start_policy, start_time, start_seq, replay, last_event_at, version, created_at, created_by, updated_at, delivery,
			while_paused, ingest_own, ingest_own_scope)
			VALUES ('sub_1', 'spc_a', 'prs', 'ecn_1', 'etp_1', 'etv_1', 'latest', '{"a":1}', 'evt.github.x', 'sm-1', 1, 3, 2, 'seq', 5, 6, 1, 7, 8, 9, 't', 10,
			'durable', 'stop', 1, 'fleet')`,
	`INSERT INTO event_subscriptions (id, space_id, name, connection_id, custom_json, effective_subject, durable, created_at, created_by, updated_at, delivery)
			VALUES ('sub_2', 'spc_b', 'core', 'ecn_2', '{}', 'evt.x', 'sm-2', 0, 't', 0, 'core')`,
	`INSERT INTO event_deliveries (subscription_id, event_id, subject, type, stream_seq, outcome, inbox_item_id, detail, at, origin, attempt, replay_id)
			VALUES ('sub_1', 'e1', 'evt.github.x', 'x', 11, 'accepted', 'inb_1', '', 1, 'live', 1, ''), ('sub_1', 'e1', 'evt.github.x', 'x', 11, 'duplicate', '', 'd', 2, 'redelivery', 2, ''),
			('sub_2', 'e2', 'evt.x', '', 0, 'quarantined', '', 'bad', 3, 'live', 1, '')`,
	`INSERT INTO event_quarantine (id, subscription_id, event_id, subject, event_time, payload, error, status, created_at, depth)
			VALUES ('qrn_1', 'sub_2', 'e2', 'evt.x', 1, x'7b7d', 'bad', 'open', 2, 1), ('qrn_2', 'sub_1', 'e3', 'evt.github.x', 1, x'7b', 'bad', 'discarded', 2, 0)`,
	`INSERT INTO subscription_replays (id, subscription_id, space_id, generation, policy, reason, requested_by, requested_at) VALUES ('rpl_1', 'sub_1', 'spc_a', 2, 'all', 'r', 't', 1)`,
	`INSERT INTO event_fleet_scope_grants (space_id, reason, granted_at, granted_by) VALUES ('spc_a', 'ops', 1, 't')`,
	`INSERT INTO event_facts (space_id, repository, kind, object_key, head_sha, subscription_id, event_id, received_at) VALUES ('spc_a', 'o/r', 'workflow_run', '1', 'abc', 'sub_1', 'e1', 1)`,
	`INSERT INTO event_wait_coverage (space_id, subscription_id, repository, seen_at) VALUES ('spc_a', 'sub_1', 'o/r', 1)`,
	`INSERT INTO event_waits (id, space_id, instance_id, created_run_id, run_kind, kind, repository, matcher_json, matcher_hash, covered_by, lookback, deadline, created_by, created_at)
			VALUES ('ewt_1', 'spc_a', 'ins_1', 'run_1', 'worker', 'workflow_run', 'o/r', '{}', 'h', '["sub_1"]', 1, 9, 't', 1)`,
	`INSERT INTO inbox_items (id, space_id, source_kind, source_id, title, content_type, subscription_id, received_at, created_by, updated_at)
			VALUES ('inb_1', 'spc_a', 'event', 'e1', 'PR', 'text/markdown', 'sub_1', 1, 't', 1)`,
}

// 0086 rebuilds event_connections, which event_subscriptions references (ADR-0129): on a filled database at 0085 every row
// of every table stays as it was, nothing cascades, no foreign key is violated and foreign keys are enforced again.
func TestWebhookSourcesMigrationKeepsData(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "data")
	s, err := Open(ctx, Options{DataDir: dir, Migrations: embeddedUpTo(t, "0085")})
	if err != nil {
		t.Fatal(err)
	}
	mustExec(ctx, t, s, webhookBaseRows...)
	mustExec(ctx, t, s, webhookEventRows...)
	before := dumpRows(ctx, t, s, nil)
	if len(before) < 14 {
		t.Fatalf("only %d tables have rows: %v", len(before), before)
	}
	_ = s.Close()

	if s, err = Open(ctx, Options{DataDir: dir}); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	checkMigrated(ctx, t, s, before)
	if n := queryInt(ctx, t, s, `SELECT count(*) FROM pragma_foreign_key_list('event_subscriptions') WHERE "table" = 'event_connections'`); n != 1 {
		t.Errorf("event_subscriptions has %d foreign keys to event_connections, want 1", n)
	}
	if n := queryInt(ctx, t, s, `SELECT count(*) FROM event_connections WHERE space_id IS NOT NULL`); n != 0 {
		t.Errorf("%d existing connections got an owning space", n)
	}
	if n := queryInt(ctx, t, s, `SELECT count(*) FROM event_subscriptions WHERE include_confidential <> 0`); n != 0 {
		t.Errorf("%d existing subscriptions include confidential events", n)
	}
	if n := queryInt(ctx, t, s, `SELECT count(*) FROM sqlite_master WHERE name = 'event_connections_new'`); n != 0 {
		t.Error("event_connections_new is left over")
	}

	// The existing connection queries and constraints behave as before.
	q := db.New(s.wdb)
	if c, err := q.GetEventConnection(ctx, "ecn_2"); err != nil || c.Name != "other" || c.Kind != "pulse" || c.Stream != "OTHER" || c.Version != 7 || c.SpaceID.Valid {
		t.Errorf("ecn_2: %+v, %v", c, err)
	}
	upd := db.UpdateEventConnectionParams{Name: "renamed", Url: "tls://z", CredsEnc: []byte{9}, ClientID: "c", Stream: "S", Enabled: 1, Now: 5, ID: "ecn_2", Version: 7}
	if n, err := q.UpdateEventConnection(ctx, upd); err != nil || n != 1 {
		t.Errorf("update: %d, %v", n, err)
	}
	if n, err := q.UpdateEventConnection(ctx, upd); err != nil || n != 0 {
		t.Errorf("update with an old version: %d, %v", n, err)
	}
	if n, err := q.DeleteEventConnection(ctx, "ecn_1"); err != nil || n != 0 {
		t.Errorf("delete of a connection in use: %d, %v", n, err)
	}
	mustFail(ctx, t, s, "FOREIGN KEY", `DELETE FROM event_connections WHERE id = 'ecn_1'`)
	mustFail(ctx, t, s, "FOREIGN KEY", `UPDATE event_subscriptions SET connection_id = 'ecn_missing' WHERE id = 'sub_1'`)
	mustFail(ctx, t, s, "UNIQUE", `UPDATE event_connections SET name = 'main' WHERE id = 'ecn_2'`)
	mustFail(ctx, t, s, "CHECK", `UPDATE event_connections SET kind = 'other' WHERE id = 'ecn_2'`)
	mustFail(ctx, t, s, "CHECK", `UPDATE event_connections SET space_id = 'spc_a' WHERE id = 'ecn_2'`)
	mustFail(ctx, t, s, "CHECK", `UPDATE event_subscriptions SET include_confidential = 2 WHERE id = 'sub_1'`)
	if n, err := q.DeleteEventSubscription(ctx, "sub_1"); err != nil || n != 1 {
		t.Fatalf("delete sub_1: %d, %v", n, err)
	}
	if n := queryInt(ctx, t, s, `SELECT (SELECT count(*) FROM event_deliveries) * 10 + (SELECT count(*) FROM event_quarantine)`); n != 11 {
		t.Errorf("deliveries and quarantine after sub_1 went: %d, want 11 (one each, sub_2's)", n)
	}
	if n, err := q.DeleteEventConnection(ctx, "ecn_1"); err != nil || n != 1 {
		t.Errorf("delete of an unused connection: %d, %v", n, err)
	}
}

// openAt opens the database in dir, a second later than the call before, so that every pre-migration snapshot has its own
// name.
func openAt(ctx context.Context, dir string, c *clock.Fake, migrations fs.FS) (*Store, error) {
	c.Advance(time.Second)
	return Open(ctx, Options{DataDir: dir, Migrations: migrations, Clock: c})
}

// Goose records 0086, which has no transaction of goose's, only after its COMMIT. When that record is lost, the next start
// runs 0086 again, on the new schema, and goes on to 0087; no row changes.
func TestWebhookConnectionsMigrationRunsTwice(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir, c := filepath.Join(t.TempDir(), "data"), clock.NewFake(time.Unix(1_800_000_000, 0))
	s, err := openAt(ctx, dir, c, embeddedUpTo(t, "0085"))
	if err != nil {
		t.Fatal(err)
	}
	mustExec(ctx, t, s, webhookBaseRows...)
	mustExec(ctx, t, s, webhookEventRows...)
	before := dumpRows(ctx, t, s, nil)
	_ = s.Close()

	if s, err = openAt(ctx, dir, c, embeddedUpTo(t, "0086")); err != nil {
		t.Fatal(err)
	}
	schema := queryStrings(ctx, t, s, schemaSQL)
	mustExec(ctx, t, s, `DELETE FROM goose_db_version WHERE version_id = 86`)
	_ = s.Close()

	if s, err = openAt(ctx, dir, c, embeddedUpTo(t, "0086")); err != nil {
		t.Fatalf("0086 a second time: %v", err)
	}
	if got := queryStrings(ctx, t, s, schemaSQL); !slices.Equal(got, schema) {
		t.Errorf("schema after the second run:\n got %q\nwant %q", got, schema)
	}
	mustExec(ctx, t, s, `DELETE FROM goose_db_version WHERE version_id = 86`)
	_ = s.Close()

	if s, err = openAt(ctx, dir, c, nil); err != nil {
		t.Fatalf("0086 a third time, then the rest: %v", err)
	}
	defer s.Close()
	checkMigrated(ctx, t, s, before)
}

// A failure anywhere in 0086 leaves the database as it was at 0085, and a later start with a working 0086 succeeds.
func TestWebhookConnectionsMigrationFailure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const name = "0086_webhook_connections.sql"
	good, err := fs.ReadFile(EmbeddedMigrations(), name)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ what, before string }{
		{"before the drop", "DROP TABLE event_connections;"},
		{"after the drop", "ALTER TABLE event_connections_new RENAME"},
		{"after the rename", "CREATE INDEX ix_event_connections_space"},
		{"before the commit", "COMMIT;\n\nPRAGMA"},
	} {
		t.Run(c.what, func(t *testing.T) {
			t.Parallel()
			dir, clk := filepath.Join(t.TempDir(), "data"), clock.NewFake(time.Unix(1_800_000_000, 0))
			s, err := openAt(ctx, dir, clk, embeddedUpTo(t, "0085"))
			if err != nil {
				t.Fatal(err)
			}
			mustExec(ctx, t, s, webhookBaseRows...)
			mustExec(ctx, t, s, webhookEventRows...)
			before, schema := dumpRows(ctx, t, s, nil), queryStrings(ctx, t, s, schemaSQL)
			_ = s.Close()

			if n := strings.Count(string(good), c.before); n != 1 {
				t.Fatalf("%q is %d times in the migration, want once", c.before, n)
			}
			broken := embeddedUpTo(t, "0086").(fstest.MapFS)
			broken[name] = &fstest.MapFile{Data: []byte(strings.Replace(string(good), c.before, "INSERT INTO no_such_table VALUES (1);\n"+c.before, 1))}
			for range 2 {
				if _, err := openAt(ctx, dir, clk, broken); err == nil || !strings.Contains(err.Error(), "no_such_table") {
					t.Fatalf("a broken 0086: %v, want the injected error", err)
				}
			}

			if s, err = openAt(ctx, dir, clk, embeddedUpTo(t, "0085")); err != nil {
				t.Fatal(err)
			}
			if got := queryStrings(ctx, t, s, schemaSQL); !slices.Equal(got, schema) {
				t.Errorf("schema after the failure:\n got %q\nwant %q", got, schema)
			}
			checkRows(ctx, t, s, before)
			_ = s.Close()

			if s, err = openAt(ctx, dir, clk, nil); err != nil {
				t.Fatalf("the migration after a failed one: %v", err)
			}
			defer s.Close()
			checkMigrated(ctx, t, s, before)
		})
	}
}

// openWebhookStore opens a new database with an installation source (ecn_i, granted to both spaces), a source of each
// space (ecn_a, ecn_b) and a subscription of each space to its own source, the installation's and Pulse.
func openWebhookStore(ctx context.Context, t *testing.T) (*Store, *db.Queries) {
	t.Helper()
	s, err := Open(ctx, Options{DataDir: filepath.Join(t.TempDir(), "data")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	mustExec(ctx, t, s, webhookBaseRows...)
	q := db.New(s.wdb)
	for _, c := range []struct{ key, space string }{{"i", ""}, {"a", "spc_a"}, {"b", "spc_b"}} {
		if err := q.InsertWebhookConnection(ctx, db.InsertWebhookConnectionParams{ID: "ecn_" + c.key, Name: "gitlab-" + c.key, Url: "https://gitlab.example.com",
			Enabled: 1, SpaceID: sql.NullString{String: c.space, Valid: c.space != ""}, Now: 1, CreatedBy: "t"}); err != nil {
			t.Fatal(err)
		}
		if err := q.InsertWebhookSource(ctx, db.InsertWebhookSourceParams{ConnectionID: "ecn_" + c.key, HookID: strings.Repeat(c.key, 22), SourceKey: "key-" + c.key,
			AuthMode: "secret_token", SecretEnc: []byte("s1"), SecretSetAt: 1, AllowedProjectsJson: "[]", AllowedAddressesJson: "[]"}); err != nil {
			t.Fatal(err)
		}
		mustExec(ctx, t, s, fmt.Sprintf(`INSERT INTO webhook_deliveries (id, connection_id, id_kind, message_id, subject, event, received_at, body_bytes, body)
			VALUES ('dlv_%[1]s', 'ecn_%[1]s', 'webhook_id', 'm1', 'evt.gitlab.key-%[1]s.webhook.push.push', 'push', 1, 2, x'7b7d')`, c.key))
	}
	for _, sp := range []string{"a", "b"} {
		if n, err := q.InsertWebhookGrant(ctx, db.InsertWebhookGrantParams{ID: "grt_" + sp, SpaceID: "spc_" + sp, Path: "Group/", Now: 1, CreatedBy: "t", ConnectionID: "ecn_i"}); err != nil || n != 1 {
			t.Fatalf("grant: %d, %v", n, err)
		}
		for _, c := range []string{sp, "i", "1"} {
			mustExec(ctx, t, s, fmt.Sprintf(`INSERT INTO event_subscriptions (id, space_id, name, connection_id, custom_json, effective_subject, durable, created_at, created_by, updated_at)
				VALUES ('sub_%[1]s%[2]s', 'spc_%[1]s', 'on-%[2]s', 'ecn_%[2]s', '{}', 'evt.>', 'sm-%[1]s%[2]s', 0, 't', 0)`, sp, c))
			if c != "1" {
				mustExec(ctx, t, s, fmt.Sprintf(`INSERT INTO webhook_delivery_targets (delivery_id, subscription_id, connection_id, space_id, queued_at, body_bytes)
					VALUES ('dlv_%[2]s', 'sub_%[1]s%[2]s', 'ecn_%[2]s', 'spc_%[1]s', 1, 2)`, sp, c))
			}
		}
	}
	return s, q
}

// Deleting a space removes its own source with all that belongs to it, and its grants and targets of the installation's
// source; the other sources, their messages and the other space's rows stay.
func TestSpaceDeleteRemovesItsWebhookSource(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, q := openWebhookStore(ctx, t)
	if n, err := q.DeleteSpace(ctx, "spc_a"); err != nil || n != 1 {
		t.Fatalf("delete the space: %d, %v", n, err)
	}
	for _, c := range []struct{ table, column, want string }{
		{"event_connections", "id", "ecn_1 ecn_2 ecn_b ecn_i"},
		{"webhook_sources", "connection_id", "ecn_b ecn_i"},
		{"webhook_grants", "id", "grt_b"},
		{"webhook_deliveries", "id", "dlv_b dlv_i"},
		{"webhook_delivery_targets", "delivery_id || '>' || subscription_id", "dlv_b>sub_bb dlv_i>sub_bi"},
		{"event_subscriptions", "id", "sub_b1 sub_bb sub_bi"},
	} {
		var got string
		if err := s.wdb.QueryRowContext(ctx, `SELECT coalesce(group_concat(v, ' '), '') FROM (SELECT `+c.column+` AS v FROM `+c.table+` ORDER BY v)`).Scan(&got); err != nil || got != c.want {
			t.Errorf("%s: %q, %v; want %q", c.table, got, err, c.want)
		}
	}
	if n := queryInt(ctx, t, s, `SELECT count(*) FROM pragma_foreign_key_check`); n != 0 {
		t.Errorf("%d foreign key violations", n)
	}
}

// A header ID is unique per source, kind and value; a body hash never is.
func TestWebhookDeliveryKeys(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _ := openWebhookStore(ctx, t)
	header := func(id, conn, kind, value string) string {
		return fmt.Sprintf(`INSERT INTO webhook_deliveries (id, connection_id, id_kind, message_id, subject, event, received_at) VALUES ('%s', '%s', '%s', '%s', 's', 'push', 1)`, id, conn, kind, value)
	}
	hash := func(id, conn string) string {
		return fmt.Sprintf(`INSERT INTO webhook_deliveries (id, connection_id, id_kind, body_hash, subject, event, received_at) VALUES ('%s', '%s', 'body_hash', zeroblob(32), 's', 'push', 1)`, id, conn)
	}
	mustFail(ctx, t, s, "UNIQUE", header("d1", "ecn_i", "webhook_id", "m1")) // openWebhookStore's
	mustExec(ctx, t, s, header("d2", "ecn_i", "idempotency_key", "m1"), header("d3", "ecn_i", "webhook_id", "M1"), hash("d4", "ecn_i"), hash("d5", "ecn_i"), hash("d6", "ecn_a"))
	mustFail(ctx, t, s, "UNIQUE", header("d2", "ecn_i", "webhook_id", "m2"))
	mustFail(ctx, t, s, "CHECK", header("d7", "ecn_i", "body_hash", "m3"))
	mustFail(ctx, t, s, "CHECK", header("d7", "ecn_i", "webhook_id", strings.Repeat("x", 129)))
	mustFail(ctx, t, s, "CHECK", header("d7", "ecn_i", "webhook_id", ""))
	mustFail(ctx, t, s, "CHECK", `INSERT INTO webhook_deliveries (id, connection_id, id_kind, subject, event, received_at) VALUES ('d7', 'ecn_i', 'webhook_id', 's', 'push', 1)`)
	mustFail(ctx, t, s, "FOREIGN KEY", header("d7", "ecn_1", "webhook_id", "m4")) // a Pulse connection
	mustFail(ctx, t, s, "CHECK", `UPDATE webhook_delivery_targets SET state = 'done' WHERE subscription_id = 'sub_ai'`)
	mustExec(ctx, t, s, `UPDATE webhook_delivery_targets SET state = 'done', finished_at = 2 WHERE subscription_id = 'sub_ai'`)
}

// The totals behind the budgets follow every way a target or a body comes and goes, cascades included.
func TestWebhookBacklogTotals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, q := openWebhookStore(ctx, t) // a waiting target of 2 bytes for each of sub_aa, sub_ai, sub_bb, sub_bi
	check := func(what string) {
		t.Helper()
		const waiting = `SELECT subscription_id || ' ' || connection_id || ' ' || space_id || ' ' || count(*) || ' ' || sum(body_bytes) AS v
			FROM webhook_delivery_targets WHERE state = 'waiting' GROUP BY subscription_id ORDER BY v`
		const totals = `SELECT subscription_id || ' ' || connection_id || ' ' || space_id || ' ' || events || ' ' || body_bytes AS v
			FROM webhook_backlogs WHERE events <> 0 OR body_bytes <> 0 ORDER BY v`
		if got, want := queryStrings(ctx, t, s, totals), queryStrings(ctx, t, s, waiting); !slices.Equal(got, want) {
			t.Errorf("%s: backlogs %q, want %q", what, got, want)
		}
		if n := queryInt(ctx, t, s, `SELECT count(*) FROM webhook_sources w WHERE stored_bytes <>
			(SELECT coalesce(sum(length(body)), 0) FROM webhook_deliveries d WHERE d.connection_id = w.connection_id)`); n != 0 {
			t.Errorf("%s: stored_bytes is wrong for %d sources", what, n)
		}
	}
	check("new")
	for i := range 3 {
		mustExec(ctx, t, s,
			fmt.Sprintf(`INSERT INTO webhook_deliveries (id, connection_id, id_kind, message_id, subject, event, received_at, body_bytes, body)
				VALUES ('x%[1]d', 'ecn_i', 'webhook_id', 'x%[1]d', 's', 'push', 2, 10, zeroblob(10))`, i),
			fmt.Sprintf(`INSERT INTO webhook_delivery_targets (delivery_id, subscription_id, connection_id, space_id, queued_at, body_bytes)
				VALUES ('x%[1]d', 'sub_ai', 'ecn_i', 'spc_a', 2, 10), ('x%[1]d', 'sub_bi', 'ecn_i', 'spc_b', 2, 10)`, i))
	}
	check("three more messages")
	if r, err := q.GetWebhookBacklog(ctx, "sub_ai"); err != nil || r.Events != 4 || r.BodyBytes != 32 {
		t.Errorf("subscription: %+v, %v; want 4 events, 32 bytes", r, err)
	}
	if r, err := q.GetWebhookBacklogOfSpace(ctx, "spc_a"); err != nil || r.Events != 5 || r.BodyBytes != 34 {
		t.Errorf("space: %+v, %v; want 5 events, 34 bytes", r, err)
	}
	if r, err := q.GetWebhookBacklogOfSource(ctx, "ecn_i"); err != nil || r.Events != 8 || r.BodyBytes != 64 {
		t.Errorf("source: %+v, %v; want 8 events, 64 bytes", r, err)
	}
	if n, err := q.GetWebhookStoredBytes(ctx); err != nil || n != 36 {
		t.Errorf("stored: %d, %v; want 36", n, err)
	}
	if r, err := q.GetWebhookBacklog(ctx, "sub_a1"); err != nil || r.Events != 0 || r.BodyBytes != 0 {
		t.Errorf("a subscription without targets: %+v, %v", r, err)
	}

	mustExec(ctx, t, s, `UPDATE webhook_delivery_targets SET attempts = 1, next_attempt_at = 5 WHERE subscription_id = 'sub_ai'`)
	check("a retry")
	mustExec(ctx, t, s, `UPDATE webhook_delivery_targets SET state = 'done', finished_at = 3 WHERE delivery_id = 'x0'`,
		`UPDATE webhook_deliveries SET body = NULL, body_bytes = 0 WHERE id = 'x0'`,
		`UPDATE webhook_delivery_targets SET state = 'expired', finished_at = 3 WHERE delivery_id = 'x1' AND subscription_id = 'sub_ai'`)
	check("done and expired")
	mustFail(ctx, t, s, "CHECK", `UPDATE webhook_deliveries SET body = NULL WHERE id = 'x1'`)
	// A repeat makes an expired target wait again, and adds one that isn't there.
	mustExec(ctx, t, s, `INSERT INTO webhook_delivery_targets (delivery_id, subscription_id, connection_id, space_id, queued_at, body_bytes)
		VALUES ('x1', 'sub_ai', 'ecn_i', 'spc_a', 4, 7), ('x1', 'sub_bi', 'ecn_i', 'spc_b', 4, 7)
		ON CONFLICT (delivery_id, subscription_id) DO UPDATE SET state = 'waiting', finished_at = NULL, queued_at = excluded.queued_at, body_bytes = excluded.body_bytes
		WHERE state = 'expired'`)
	check("a repeat")
	mustExec(ctx, t, s, `DELETE FROM webhook_delivery_targets WHERE delivery_id = 'x1' AND subscription_id = 'sub_bi'`)
	check("a target dropped")
	mustExec(ctx, t, s, `DELETE FROM webhook_deliveries WHERE id = 'x2'`)
	check("a message deleted")

	// The space with the most of the source goes first, not the largest subscription of all.
	mustExec(ctx, t, s, `INSERT INTO event_subscriptions (id, space_id, name, connection_id, custom_json, effective_subject, durable, created_at, created_by, updated_at)
			VALUES ('sub_ai2', 'spc_a', 'second', 'ecn_i', '{}', 'evt.>', 'sm-ai2', 0, 't', 0)`,
		`INSERT INTO webhook_delivery_targets (delivery_id, subscription_id, connection_id, space_id, queued_at, body_bytes)
			VALUES ('x1', 'sub_ai2', 'ecn_i', 'spc_a', 5, 8), ('x1', 'sub_bi', 'ecn_i', 'spc_b', 5, 10)`)
	check("a second subscription")
	if r, err := q.GetLargestWebhookBacklogOfSource(ctx, "ecn_i"); err != nil || r.SubscriptionID != "sub_ai" || r.SpaceID != "spc_a" || r.BodyBytes != 9 {
		t.Errorf("largest: %+v, %v; want sub_ai of spc_a with 9 bytes (spc_a 17, spc_b 12 in one)", r, err)
	}

	if _, err := q.DeleteEventSubscription(ctx, "sub_ai"); err != nil {
		t.Fatal(err)
	}
	check("a subscription deleted")
	if _, err := q.DeleteSpace(ctx, "spc_a"); err != nil {
		t.Fatal(err)
	}
	check("a space deleted")
	if got := queryStrings(ctx, t, s, `SELECT subscription_id AS v FROM webhook_backlogs ORDER BY v`); !slices.Equal(got, []string{"sub_bb", "sub_bi"}) {
		t.Errorf("backlogs after the space went: %q", got)
	}
}

// The reads that run while a source or space has a long history use an index in time order, without sorting.
func TestWebhookIndexesServeTimeOrder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _ := openWebhookStore(ctx, t)
	for _, c := range []struct{ index, query string }{
		{"ix_webhook_targets_space", `SELECT delivery_id, subscription_id FROM webhook_delivery_targets WHERE space_id = 'spc_a' AND state = 'waiting' ORDER BY queued_at LIMIT 10`},
		{"ix_webhook_targets_sub", `SELECT delivery_id FROM webhook_delivery_targets WHERE subscription_id = 'sub_ai' AND state = 'waiting' ORDER BY queued_at LIMIT 10`},
		{"ix_webhook_deliveries_unmatched", `SELECT id, event, project_path FROM webhook_deliveries WHERE connection_id = 'ecn_i' AND unmatched = 1 ORDER BY received_at DESC LIMIT 50`},
		{"ix_webhook_deliveries_stored", `SELECT id FROM webhook_deliveries WHERE body IS NOT NULL ORDER BY received_at LIMIT 10`},
	} {
		if p := queryPlan(ctx, t, s, c.query); !strings.Contains(p, c.index) || strings.Contains(p, "TEMP B-TREE") {
			t.Errorf("%s: plan %q", c.index, p)
		}
	}
}

// The queries of the source service: versions, the two secret slots, grants and deletion.
func TestWebhookSourceQueries(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, q := openWebhookStore(ctx, t)
	secrets := func(want string) {
		t.Helper()
		r, err := q.GetWebhookSourceSecrets(ctx, "ecn_i")
		if got := fmt.Sprintf("%s %s %s %d", r.AuthMode, r.SecretEnc, r.PreviousSecretEnc, r.PreviousSecretUntil.Int64); err != nil || got != want {
			t.Errorf("secrets: %q, %v; want %q", got, err, want)
		}
	}
	one := func(what string, n int64, err error, want int64) {
		t.Helper()
		if err != nil || n != want {
			t.Errorf("%s: %d rows, %v; want %d", what, n, err, want)
		}
	}
	rotate := func(secret string, until int64) {
		t.Helper()
		n, err := q.RotateWebhookSecret(ctx, db.RotateWebhookSecretParams{PreviousUntil: until, SecretEnc: []byte(secret), Now: 2, ConnectionID: "ecn_i"})
		one("rotate", n, err, 1)
	}
	secrets("secret_token s1  0")
	rotate("s2", 10)
	secrets("secret_token s2 s1 10")
	rotate("s3", 20)
	secrets("secret_token s3 s2 20")
	n, err := q.DropExpiredWebhookSecrets(ctx, 19)
	one("drop expired, too early", n, err, 0)
	n, err = q.DropExpiredWebhookSecrets(ctx, 20)
	one("drop expired", n, err, 1)
	secrets("secret_token s3  0")
	rotate("s4", 30)
	n, err = q.DropPreviousWebhookSecret(ctx, "ecn_i")
	one("drop previous", n, err, 1)
	secrets("secret_token s4  0")
	rotate("s5", 40)
	n, err = q.ReplaceWebhookSecret(ctx, db.ReplaceWebhookSecretParams{AuthMode: "signing", SecretEnc: []byte("w1"), Now: 3, ConnectionID: "ecn_i"})
	one("change of mode", n, err, 1)
	secrets("signing w1  0")
	mustFail(ctx, t, s, "CHECK", `UPDATE webhook_sources SET previous_secret_enc = x'01'`)

	upd := db.UpdateWebhookConnectionParams{Name: "renamed", Url: "https://gitlab.example.org", Enabled: 0, Now: 5, ID: "ecn_i", Version: 1}
	n, err = q.UpdateWebhookConnection(ctx, upd)
	one("update", n, err, 1)
	n, err = q.UpdateWebhookConnection(ctx, upd)
	one("update with an old version", n, err, 0)
	upd.ID = "ecn_1"
	n, err = q.UpdateWebhookConnection(ctx, upd)
	one("update of a Pulse connection", n, err, 0)
	n, err = q.UpdateWebhookSourceLists(ctx, db.UpdateWebhookSourceListsParams{AllowedProjectsJson: `["g/p"]`, AllowedAddressesJson: "[]", ConnectionID: "ecn_i"})
	one("lists", n, err, 1)
	if r, err := q.GetWebhookSource(ctx, "ecn_i"); err != nil || r.Name != "renamed" || r.Version != 2 || r.Enabled != 0 || r.SpaceID.Valid || r.SourceKey != "key-i" ||
		r.AuthMode != "signing" || r.SecretSetAt != 3 || r.AllowedProjectsJson != `["g/p"]` || r.LastEventAt.Valid {
		t.Errorf("source: %+v, %v", r, err)
	}
	if r, err := q.GetWebhookSource(ctx, "ecn_1"); err == nil {
		t.Errorf("a Pulse connection read as a webhook source: %+v", r)
	}
	if rs, err := q.ListWebhookSources(ctx); err != nil || len(rs) != 3 {
		t.Errorf("sources: %d, %v", len(rs), err)
	}
	if rs, err := q.ListWebhookSourcesOfSpace(ctx, sql.NullString{String: "spc_a", Valid: true}); err != nil || len(rs) != 1 || rs[0].ID != "ecn_a" {
		t.Errorf("sources of spc_a: %+v, %v", rs, err)
	}

	grant := db.InsertWebhookGrantParams{ID: "grt_1", SpaceID: "spc_a", Path: "group/", Now: 1, CreatedBy: "t", ConnectionID: "ecn_i"}
	if _, err := q.InsertWebhookGrant(ctx, grant); err == nil || !strings.Contains(err.Error(), "UNIQUE") {
		t.Errorf("the same path in another case: %v", err)
	}
	grant.Path, grant.ProjectID = "group/p", sql.NullInt64{Int64: 42, Valid: true}
	n, err = q.InsertWebhookGrant(ctx, grant)
	one("project grant", n, err, 1)
	grant.ID, grant.Path = "grt_2", "other/"
	if _, err := q.InsertWebhookGrant(ctx, grant); err == nil || !strings.Contains(err.Error(), "CHECK") {
		t.Errorf("a group grant with a project ID: %v", err)
	}
	grant.ProjectID = sql.NullInt64{}
	for _, conn := range []string{"ecn_b", "ecn_1", "ecn_missing"} {
		grant.ConnectionID = conn
		n, err = q.InsertWebhookGrant(ctx, grant)
		one("grant on "+conn, n, err, 0)
	}
	if gs, err := q.ListWebhookGrantsOfSpace(ctx, db.ListWebhookGrantsOfSpaceParams{ConnectionID: "ecn_i", SpaceID: "spc_a"}); err != nil || len(gs) != 2 || gs[1].ProjectID.Int64 != 42 {
		t.Errorf("grants of spc_a: %+v, %v", gs, err)
	}
	n, err = q.DeleteWebhookGrant(ctx, db.DeleteWebhookGrantParams{ID: "grt_1", ConnectionID: "ecn_b"})
	one("delete a grant through another source", n, err, 0)
	n, err = q.DeleteWebhookGrant(ctx, db.DeleteWebhookGrantParams{ID: "grt_1", ConnectionID: "ecn_i"})
	one("delete a grant", n, err, 1)
	if gs, err := q.ListWebhookGrants(ctx, "ecn_i"); err != nil || len(gs) != 2 {
		t.Errorf("grants: %+v, %v", gs, err)
	}

	del := db.DeleteWebhookConnectionParams{ID: "ecn_i", Version: 2}
	n, err = q.DeleteWebhookConnection(ctx, del)
	one("delete a source in use", n, err, 0)
	mustExec(ctx, t, s, `DELETE FROM event_subscriptions WHERE connection_id = 'ecn_i'`)
	n, err = q.DeleteWebhookConnection(ctx, db.DeleteWebhookConnectionParams{ID: "ecn_i", Version: 1})
	one("delete with an old version", n, err, 0)
	n, err = q.DeleteWebhookConnection(ctx, del)
	one("delete", n, err, 1)
	n, err = q.DeleteWebhookConnection(ctx, db.DeleteWebhookConnectionParams{ID: "ecn_2", Version: 7})
	one("delete a Pulse connection", n, err, 0)
	if n := queryInt(ctx, t, s, `SELECT (SELECT count(*) FROM webhook_grants) + (SELECT count(*) FROM webhook_deliveries WHERE connection_id = 'ecn_i')`); n != 0 {
		t.Errorf("%d grants and deliveries left of a deleted source", n)
	}
}

// schemaSQL reads the whole schema, for a comparison.
const schemaSQL = `SELECT type || ' ' || name || ' ' || coalesce(sql, '') AS v FROM sqlite_master WHERE name <> 'goose_db_version' ORDER BY v`

// checkMigrated checks that every migration is applied, that the rows of before are unchanged, and the foreign keys.
func checkMigrated(ctx context.Context, t *testing.T, s *Store, before map[string]tableRows) {
	t.Helper()
	cur, latest, err := SchemaVersions(ctx, s.rdb, EmbeddedMigrations())
	if err != nil || cur != latest || latest < 87 {
		t.Fatalf("after the upgrade: version %d of %d, %v; want all applied, at least 0087", cur, latest, err)
	}
	checkRows(ctx, t, s, before)
}

// checkRows checks that the rows of before are unchanged, that no foreign key is violated and that they are enforced.
func checkRows(ctx context.Context, t *testing.T, s *Store, before map[string]tableRows) {
	t.Helper()
	after := dumpRows(ctx, t, s, before)
	for table, want := range before {
		if got := after[table]; !slices.Equal(got.rows, want.rows) {
			t.Errorf("%s after the upgrade:\n got %q\nwant %q", table, got.rows, want.rows)
		}
	}
	if n := queryInt(ctx, t, s, `SELECT count(*) FROM pragma_foreign_key_check`); n != 0 {
		t.Errorf("%d foreign key violations", n)
	}
	if n := queryInt(ctx, t, s, `SELECT foreign_keys FROM pragma_foreign_keys`); n != 1 {
		t.Error("foreign keys are off after the migration")
	}
}

func mustExec(ctx context.Context, t *testing.T, s *Store, stmts ...string) {
	t.Helper()
	for _, q := range stmts {
		if _, err := s.wdb.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

func mustFail(ctx context.Context, t *testing.T, s *Store, want, q string) {
	t.Helper()
	if _, err := s.wdb.ExecContext(ctx, q); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("%s: %v, want a %s error", q, err, want)
	}
}

func queryInt(ctx context.Context, t *testing.T, s *Store, q string) (n int) {
	t.Helper()
	if err := s.wdb.QueryRowContext(ctx, q).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

type tableRows struct {
	columns string
	rows    []string
}

// dumpRows returns the rows of every table that has any, except goose's own. With like, it reads like's tables and
// columns instead, so that columns added since don't count.
func dumpRows(ctx context.Context, t *testing.T, s *Store, like map[string]tableRows) map[string]tableRows {
	t.Helper()
	out := map[string]tableRows{}
	if like == nil {
		for _, name := range queryStrings(ctx, t, s, `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' AND name <> 'goose_db_version'`) {
			columns := strings.Join(queryStrings(ctx, t, s, `SELECT 'quote("' || name || '")' FROM pragma_table_info('`+name+`')`), " || ',' || ")
			if rows := queryStrings(ctx, t, s, `SELECT `+columns+` AS v FROM "`+name+`" ORDER BY v`); len(rows) > 0 {
				out[name] = tableRows{columns: columns, rows: rows}
			}
		}
		return out
	}
	for name, r := range like {
		out[name] = tableRows{columns: r.columns, rows: queryStrings(ctx, t, s, `SELECT `+r.columns+` AS v FROM "`+name+`" ORDER BY v`)}
	}
	return out
}

func queryStrings(ctx context.Context, t *testing.T, s *Store, q string) []string {
	t.Helper()
	rs, err := s.wdb.QueryContext(ctx, q)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer rs.Close()
	var out []string
	for rs.Next() {
		var v string
		if err := rs.Scan(&v); err != nil {
			t.Fatal(err)
		}
		out = append(out, v)
	}
	if err := rs.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}
