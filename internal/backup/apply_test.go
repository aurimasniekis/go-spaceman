package backup_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/attachments"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/backup"
	"github.com/aurimasniekis/go-spaceman/internal/changefeed"
	"github.com/aurimasniekis/go-spaceman/internal/keyring"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
	"github.com/aurimasniekis/go-spaceman/internal/store/storetest"
)

// SM-STORE-006: the first start after a restore comes up paused with new execution authority, keeps unresolved human
// actions and pending approvals, revokes approvals whose later use is unknown, and does all of it exactly once.
func TestApplyPendingRestore(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	// An upload URL was open when the backup was taken (ADR-0134).
	up, secret, err := attachments.New(f.st, nil, f.aw, attachments.Options{}).OpenUploadURL(f.ctx, audit.System,
		attachments.UploadGrant{SpaceID: f.spaceID, UserID: "usr_1", TokenID: "tok_1", Name: "report.txt", Size: 1})
	must(t, err)
	out := filepath.Join(t.TempDir(), "b")
	m := f.create(out).Manifest
	must(t, f.st.Close())
	target := filepath.Join(t.TempDir(), "restored")
	_, err = backup.Restore(f.ctx, out, backup.RestoreOptions{DataDir: target, KEK: f.kek, Git: f.git})
	must(t, err)

	st := storetest.Open(t, storetest.WithDir(target))
	uploads := attachments.New(st, nil, nil, attachments.Options{})
	if _, err := uploads.FindUploadURL(f.ctx, up.ID, secret); err != nil {
		t.Fatalf("the backup does not hold the upload URL: %v", err)
	}
	// Inquiries were on and one was queued when the backup was taken (ADR-0130).
	must(t, st.W().TxNamed(f.ctx, "test.inquiries", func(tx *store.Tx) error {
		if _, err := tx.SQL.ExecContext(f.ctx, `INSERT INTO inquiry_settings (space_id, enabled, max_level, review_mode, running_max, unfinished_max,
			held_max, held_token_max, hourly_token_max, daily_max, run_minutes, open_minutes, review_hours, reads_max, read_bytes_max, updated_at, updated_by)
			VALUES (?, 1, 'documentation', 'held', 1, 10, 5, 2, 10, 30, 10, 60, 72, 80, 1000, 0, 't')`, f.spaceID); err != nil {
			return err
		}
		// The space waited for a worker slot and has one reserved (ADR-0131).
		for _, q := range []string{`INSERT INTO node_slot_requests (space_id, id, since, control_asked) VALUES (?, 'nsr_1', 0, 1)`,
			`INSERT INTO node_slot_reservations SELECT node_id, id, 1, 0, 't', 0, 't' FROM spaces WHERE id = ?`} {
			if _, err := tx.SQL.ExecContext(f.ctx, q, f.spaceID); err != nil {
				return err
			}
		}
		// An MCP client was connected with OAuth, next to an API token (ADR-0135).
		for _, q := range []string{`INSERT INTO users (id, email, display_name, enabled, provisioned_via, created_at, created_by, updated_at) VALUES ('usr_mcp', 'mcp@example.com', 'M', 1, 'admin', 0, 't', 0)`,
			`INSERT INTO api_tokens (id, user_id, name, mac, hint, created_at, expires_at, mcp_client_id) VALUES ('atk_mcp', 'usr_mcp', 'app', x'0a', '', 0, 9, 'app'), ('atk_api', 'usr_mcp', 'api', x'0b', '', 0, 9, '')`,
			`INSERT INTO mcp_oauth_grants (id, client_id, client_name, user_id, resource, scopes, no_refresh, created_at) VALUES ('atk_mcp', 'app', 'App', 'usr_mcp', 'r', 's', 0, 0)`,
			`INSERT INTO mcp_oauth_codes (digest, grant_id, client_id, redirect_uri, code_challenge, created_at, expires_at) VALUES (x'01', 'atk_mcp', 'app', 'u', 'c', 0, 9)`,
			`INSERT INTO mcp_oauth_tokens (digest, id, kind, grant_id, created_at, expires_at) VALUES (x'02', 't1', 'refresh', 'atk_mcp', 0, 9)`,
			`INSERT INTO mcp_oauth_requests (digest, client_id, client_name, client_uri, client_source, no_refresh, redirect_uri, state, code_challenge, scopes, resource, created_at, expires_at)
				VALUES (x'03', 'app', 'App', '', 'static', 0, 'u', '', 'c', 's', 'r', 0, 9)`,
			`INSERT INTO role_grants (subject, role, domain, source, created_at, created_by) SELECT 'token:' || id, 'viewer', '*', 'token', 0, 't' FROM api_tokens WHERE user_id = 'usr_mcp'`} {
			if _, err := tx.SQL.ExecContext(f.ctx, q); err != nil {
				return err
			}
		}
		// It was moving to another node (ADR-0037).
		for _, q := range []string{`INSERT INTO nodes (id, name, state, created_at, created_by, updated_at) VALUES ('nod_dest', 'dest', 'active', 0, 't', 0)`,
			`UPDATE spaces SET desired_node_id = 'nod_dest'`,
			`INSERT INTO relocations (id, space_id, source_node_id, dest_node_id, mode, state, recovery, step_command_id, created_at, created_by, updated_at)
				SELECT 'rel_1', id, node_id, 'nod_dest', 'clean', 'preparing_destination', 'delete', 'cmd_1', 0, 't', 0 FROM spaces`} {
			if _, err := tx.SQL.ExecContext(f.ctx, q); err != nil {
				return err
			}
		}
		_, err := tx.SQL.ExecContext(f.ctx, `INSERT INTO inquiries (id, space_id, user_id, key_hash, request_hash, question, asked_level, level, state,
			expires_at, created_at, updated_at) VALUES ('inq_1', ?, 'usr_1', zeroblob(32), zeroblob(32), 'q', 'documentation', 'documentation',
			'queued', 0, 0, 0)`, f.spaceID)
		return err
	}))
	kr, err := keyring.Load(f.ctx, st, f.kek)
	must(t, err)
	aw := audit.NewWriter(kr)
	ch := changefeed.New(nil)
	rs, err := backup.ApplyPendingRestore(f.ctx, st, aw, ch)
	must(t, err)
	if rs == nil || rs.BackupID != m.ID || len(rs.PausedSpaces) != 1 || rs.PausedSpaces[0] != f.spaceID || rs.LeasesRenewed != 1 || rs.RunsUnknown != 1 ||
		rs.CommandsCancelled != 1 || rs.RunCredentialsRevoked != 1 || rs.ApprovalsRevoked != 1 || rs.PendingApprovals != 1 ||
		rs.RelocationsEnded != 1 || rs.MCPConnectionsEnded != 1 {
		t.Fatalf("restore state: %+v", rs)
	}
	if _, err := uploads.FindUploadURL(f.ctx, up.ID, secret); !errors.Is(err, attachments.ErrUploadURL) {
		t.Errorf("upload URL after the restore: %v, want refused", err)
	}
	var open int
	must(t, st.ReadDB().QueryRowContext(f.ctx, `SELECT count(*) FROM attachment_uploads`).Scan(&open))
	if open != 0 {
		t.Errorf("%d upload URLs left after the restore", open)
	}
	var oauthRows, connGrants, tokGrants int
	var revokedIDs string
	must(t, st.ReadDB().QueryRowContext(f.ctx, `SELECT (SELECT count(*) FROM mcp_oauth_grants) + (SELECT count(*) FROM mcp_oauth_codes) + (SELECT count(*) FROM mcp_oauth_tokens)
		+ (SELECT count(*) FROM mcp_oauth_requests), (SELECT count(*) FROM role_grants WHERE subject = 'token:atk_mcp'), (SELECT count(*) FROM role_grants WHERE subject = 'token:atk_api'),
		(SELECT group_concat(id) FROM api_tokens WHERE revoked_at IS NOT NULL)`).Scan(&oauthRows, &connGrants, &tokGrants, &revokedIDs))
	if oauthRows != 0 || connGrants != 0 || tokGrants != 1 || revokedIDs != "atk_mcp" {
		t.Errorf("after the restore: %d OAuth rows, %d grants of the connection, %d of the API token, revoked %s", oauthRows, connGrants, tokGrants, revokedIDs)
	}
	var state, mode string
	must(t, st.ReadDB().QueryRowContext(f.ctx, `SELECT state, pause_mode FROM spaces WHERE id = ?`, f.spaceID).Scan(&state, &mode))
	if state != "paused" || mode != "hold" {
		t.Errorf("space %s/%s, want paused/hold", state, mode)
	}
	var gen int64
	var lstate string
	must(t, st.ReadDB().QueryRowContext(f.ctx, `SELECT generation, state FROM execution_leases WHERE space_id = ?`, f.spaceID).Scan(&gen, &lstate))
	if gen != 3+backup.LeaseGenerationStep || lstate != "revoked" {
		t.Errorf("lease generation %d %s", gen, lstate)
	}
	var enabled int
	var inquiry string
	must(t, st.ReadDB().QueryRowContext(f.ctx, `SELECT enabled FROM inquiry_settings`).Scan(&enabled))
	must(t, st.ReadDB().QueryRowContext(f.ctx, `SELECT state || '/' || failure_code FROM inquiries`).Scan(&inquiry))
	if enabled != 0 || inquiry != "failed/withdrawn" {
		t.Errorf("inquiries enabled %d, %s", enabled, inquiry)
	}
	var reloc, step, source, moving string
	must(t, st.ReadDB().QueryRowContext(f.ctx, `SELECT r.state, r.step_command_id, r.source_state, coalesce(s.desired_node_id, '') FROM relocations r
		JOIN spaces s ON s.id = r.space_id`).Scan(&reloc, &step, &source, &moving))
	if reloc != "cancelled" || step != "" || source != "kept" || moving != "" {
		t.Errorf("relocation %s, step %q, source folder %q, space moving to %q", reloc, step, source, moving)
	}
	var backupGen int64
	must(t, st.ReadDB().QueryRowContext(f.ctx, `SELECT generation FROM restored_spaces WHERE space_id = ?`, f.spaceID).Scan(&backupGen))
	if backupGen != 3 {
		t.Errorf("lease generation in the backup recorded as %d", backupGen)
	}
	var requests, reservations int
	must(t, st.ReadDB().QueryRowContext(f.ctx, `SELECT (SELECT count(*) FROM node_slot_requests), (SELECT count(*) FROM node_slot_reservations)`).Scan(&requests, &reservations))
	if requests != 0 || reservations != 1 {
		t.Errorf("%d slot requests and %d reservations after the restore, want 0 and 1", requests, reservations)
	}
	var observed, desired string
	must(t, st.ReadDB().QueryRowContext(f.ctx, `SELECT observed, desired FROM runs WHERE id = ?`, f.runID).Scan(&observed, &desired))
	if observed != "unknown" || desired != "stopped" {
		t.Errorf("run %s/%s", observed, desired)
	}
	var cmdState string
	must(t, st.ReadDB().QueryRowContext(f.ctx, `SELECT state FROM node_commands WHERE id = 'cmd_1'`).Scan(&cmdState))
	var revoked sql.NullInt64
	must(t, st.ReadDB().QueryRowContext(f.ctx, `SELECT revoked_at FROM run_credentials WHERE run_id = ?`, f.runID).Scan(&revoked))
	if cmdState != "cancelled" || !revoked.Valid {
		t.Errorf("command %s, credential revoked %v", cmdState, revoked.Valid)
	}
	for id, want := range map[string]string{"apv_used": "revoked", "apv_wait": "pending"} {
		var s string
		must(t, st.ReadDB().QueryRowContext(f.ctx, `SELECT state FROM approvals WHERE id = ?`, id).Scan(&s))
		if s != want {
			t.Errorf("approval %s is %s, want %s", id, s, want)
		}
	}
	var n int64
	must(t, st.ReadDB().QueryRowContext(f.ctx, `SELECT count(*) FROM audit_events WHERE action = 'backup.restored'`).Scan(&n))
	if n != 1 {
		t.Errorf("restore audited %d times", n)
	}
	if res, err := audit.Verify(f.ctx, st.R()); err != nil || !res.OK {
		t.Errorf("audit chain after restore: %+v %v", res, err)
	}

	// Exactly once.
	again, err := backup.ApplyPendingRestore(f.ctx, st, aw, ch)
	if err != nil || again != nil {
		t.Fatalf("second apply: %+v %v", again, err)
	}
	loaded, err := backup.LoadRestoreState(f.ctx, st.R())
	if err != nil || loaded == nil || loaded.BackupID != m.ID || loaded.AcknowledgedAt != nil {
		t.Fatalf("stored state: %+v %v", loaded, err)
	}
	ack, err := backup.AcknowledgeRestore(f.ctx, st, aw, ch, audit.Actor{Type: audit.ActorUser, ID: "usr_admin"})
	if err != nil || ack == nil || ack.AcknowledgedAt == nil || ack.AcknowledgedBy != "usr_admin" {
		t.Fatalf("acknowledge: %+v %v", ack, err)
	}
	// The acknowledgement is audited.
	var acks int
	must(t, st.ReadDB().QueryRowContext(f.ctx, `SELECT count(*) FROM audit_events WHERE action = 'backup.restore_acknowledged'`).Scan(&acks))
	if acks != 1 {
		t.Errorf("restore_acknowledged audit events = %d, want 1", acks)
	}
	// A new restore replaces the notice: it is not acknowledged, so the banner shows again.
	pend, err := json.Marshal(backup.PendingRestore{BackupID: "bkp_second", BackupCreatedAt: time.Now().UTC(), RestoredAt: time.Now().UTC()})
	must(t, err)
	must(t, st.W().TxNamed(f.ctx, "test.pending", func(tx *store.Tx) error {
		return tx.Q.UpsertSetting(f.ctx, db.UpsertSettingParams{Key: backup.SettingRestorePending, Value: string(pend), UpdatedAt: tx.NowMicros()})
	}))
	again2, err := backup.ApplyPendingRestore(f.ctx, st, aw, ch)
	if err != nil || again2 == nil || again2.BackupID != "bkp_second" || again2.AcknowledgedAt != nil || again2.AcknowledgedBy != "" {
		t.Fatalf("second restore notice: %+v %v", again2, err)
	}
	// Nothing pending on a fresh installation.
	fresh := storetest.Open(t)
	if rs, err := backup.ApplyPendingRestore(f.ctx, fresh, aw, ch); err != nil || rs != nil {
		t.Fatalf("fresh store: %+v %v", rs, err)
	}
	if rs, err := backup.LoadRestoreState(f.ctx, fresh.R()); err != nil || rs != nil {
		t.Fatalf("fresh store state: %+v %v", rs, err)
	}
	if rs, err := backup.AcknowledgeRestore(f.ctx, fresh, aw, ch, audit.System); err != nil || rs != nil {
		t.Fatalf("fresh acknowledge: %+v %v", rs, err)
	}
}

// A notice written before resumed_spaces existed loads with [] (never nil), so it serialises as [] not null.
func TestLoadRestoreStateNormalisesNilLists(t *testing.T) {
	ctx := context.Background()
	st := storetest.Open(t)
	if err := st.W().TxNamed(ctx, "test.seed", func(tx *store.Tx) error {
		return tx.Q.UpsertSetting(ctx, db.UpsertSettingParams{Key: backup.SettingRestored, Value: `{"backup_id":"bkp_old"}`, UpdatedAt: tx.NowMicros()})
	}); err != nil {
		t.Fatal(err)
	}
	rs, err := backup.LoadRestoreState(ctx, st.R())
	if err != nil || rs == nil || rs.ResumedSpaces == nil || rs.PausedSpaces == nil {
		t.Fatalf("loaded %+v %v", rs, err)
	}
}
