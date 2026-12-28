package app_test

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/api"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/auth"
	"github.com/aurimasniekis/go-spaceman/internal/authz"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/messages"
	"github.com/aurimasniekis/go-spaceman/internal/requesterfiles"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// ADR-0132: a token without attachment:read may reference its own uploads and the files handed over for its items, on every
// operation that takes attachment_ids. Any other file is refused exactly like an unknown ID.
func TestAttachmentReferencesWithoutRead(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	actor := audit.Actor{Type: audit.ActorUser, ID: "usr_test"}
	en, err := h.c.Fleet.CreateNode(ctx, actor, fleet.CreateNodeInput{Name: "node-a"})
	if err != nil {
		t.Fatal(err)
	}
	space := func(slug string) string {
		sp, err := h.c.Fleet.CreateSpace(ctx, actor, fleet.CreateSpaceInput{Slug: slug, Name: slug, NodeID: en.Node.ID})
		if err != nil {
			t.Fatal(err)
		}
		return sp.ID
	}
	alpha, beta := space("alpha"), space("beta")
	base := "/spaces/" + alpha
	user := func(email string) *client {
		c := h.client()
		c.bearer = userToken(t, h.c.Auth, email, []auth.GrantInput{{Role: authz.RoleOperator, Domain: authz.Global}})
		return c
	}
	full, other := user("olga@example.com"), user("omar@example.com")
	issue := func(name string, perms ...string) *client {
		t.Helper()
		r := full.do("POST", "/tokens", map[string]any{"name": name, "expires_in_days": 30,
			"grants": []map[string]any{{"role": "operator", "domain": "*", "permissions": perms}}})
		expect(t, r, 201)
		var out struct {
			Secret string `json:"secret"`
		}
		r.json(t, &out)
		c := h.client()
		c.bearer = out.Secret
		return c
	}
	writes := []string{"inbox:write", "inbox:read_own", "queue:read_own", "queue:write", "message:write", "human_action:read", "human_action:respond", "attachment:write"}
	a, b := issue("a", append(slices.Clone(writes), "attachment:read_own")...), issue("b", writes...)
	upload := func(c *client, space, name string) string {
		t.Helper()
		r := c.upload("/spaces/"+space+"/attachments", name, []byte("content of "+name))
		expect(t, r, 201)
		var out api.AttachmentOut
		r.json(t, &out)
		return out.ID
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if err := h.c.Store.W().TxNamed(ctx, "test.exec", func(tx *store.Tx) error {
			_, err := tx.SQL.ExecContext(ctx, q, args...)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}

	run := ids.New(ids.Run)
	exec(`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, desired, observed, launch_json, created_at, created_by, updated_at, observed_at)
		VALUES (?, ?, ?, 1, 'control', 'control', 'claude-code', 'ins_c', 'running', 'running', '{}', 0, 't', 0, 0)`, run, alpha, en.Node.ID)
	msg, _, err := h.c.Messages.Send(ctx, audit.System, alpha, messages.From{Kind: "run", ID: run, Label: "control"},
		messages.SendInput{To: "operators", Kind: "message", Subject: "s", Body: "b"})
	if err != nil {
		t.Fatal(err)
	}
	agents, err := h.c.Attachments.Upload(ctx, audit.Actor{Type: audit.ActorAgent, ID: run}, alpha, "agent.txt", strings.NewReader("agent"))
	if err != nil {
		t.Fatal(err)
	}
	before := upload(a, alpha, "before.txt")
	exec("UPDATE attachments SET uploaded_token_id = NULL WHERE id = ?", before)
	mine := upload(a, alpha, "mine.txt")
	foreign := map[string]string{
		"an agent's file": agents.ID, "another user's file": upload(other, alpha, "omar.txt"), "another token's file": upload(b, alpha, "b.txt"),
		"the user's file by a token with every permission": upload(full, alpha, "olga.txt"), "a file of another space": upload(a, beta, "beta.txt"),
		"an upload from before the token was recorded": before,
	}

	type op struct {
		name, path string
		body       map[string]any
	}
	ops := []op{
		{"inbox item", "/inbox", map[string]any{"body": "x"}},
		{"task", "/tasks", map[string]any{"title": "x"}},
		{"message", "/messages", map[string]any{"to": "control", "subject": "x", "body": "x"}},
		{"reply", "/messages/" + msg.ID + "/reply", map[string]any{"body": "x"}},
	}
	send := func(c *client, o op, att ...string) resp {
		t.Helper()
		body := maps.Clone(o.body)
		body["attachment_ids"] = att
		return c.do("POST", base+o.path, body)
	}
	refused := func(c *client, o op, why, id string) {
		t.Helper()
		got, unknown := send(c, o, id), send(c, o, "att_unknown")
		norm := func(r resp, id string) string { return strings.ReplaceAll(string(r.body), id, "ID") }
		if got.status != 422 || unknown.status != 422 || norm(got, id) != norm(unknown, "att_unknown") {
			t.Fatalf("%s with %s: %d %s\nunknown: %d %s", o.name, why, got.status, got.body, unknown.status, unknown.body)
		}
	}
	count := func(id string) (n int) {
		t.Helper()
		if err := h.c.Store.ReadDB().QueryRowContext(ctx, "SELECT count(*) FROM attachment_refs WHERE attachment_id = ?", id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for _, o := range ops {
		for why, id := range foreign {
			refused(a, o, why, id)
			if r := send(a, o, mine, id); r.status != 422 {
				t.Fatalf("%s with an own file and %s: %d", o.name, why, r.status)
			}
			if count(id) != 0 {
				t.Fatalf("%s references %s", o.name, why)
			}
		}
		refused(b, o, "a sibling token's file", mine)
		expect(t, send(a, o, mine), 201)
		// With attachment:read every file of the space passes, as before.
		if r := send(full, o, mine, agents.ID); r.status != 201 {
			t.Fatalf("%s with attachment:read: %d %s", o.name, r.status, r.body)
		}
		exec("DELETE FROM attachment_refs WHERE attachment_id = ?", agents.ID)
	}

	// A file handed over for the token's item may be attached again, until it is taken back; attachment:read_own is needed.
	file := func(c *client) (task string) {
		t.Helper()
		r := c.do("POST", base+"/inbox", map[string]any{"body": "please"})
		expect(t, r, 201)
		var it, tk struct {
			ID string `json:"id"`
		}
		r.json(t, &it)
		r = full.do("POST", base+"/tasks", map[string]any{"title": "t", "from_inbox_item": it.ID})
		expect(t, r, 201)
		r.json(t, &tk)
		if _, err := h.c.RequesterFiles.Share(ctx, actor, alpha, requesterfiles.ShareInput{TaskID: tk.ID, AttachmentID: agents.ID}); err != nil {
			t.Fatal(err)
		}
		return tk.ID
	}
	taskA := file(a)
	file(b)
	for _, o := range ops {
		if r := send(a, o, agents.ID); r.status != 201 {
			t.Fatalf("%s with a handed-over file: %d %s", o.name, r.status, r.body)
		}
		refused(b, o, "a handed-over file without attachment:read_own", agents.ID)
	}
	expect(t, full.do("DELETE", base+"/tasks/"+taskA+"/requester-files/"+agents.ID, nil), 204)
	for _, o := range ops {
		refused(a, o, "a file that was taken back", agents.ID)
	}

	// Human actions need a whole role, so a narrowed token is refused before any attachment is looked at.
	r := full.do("POST", base+"/human-actions", map[string]any{"type": "question", "title": "Which?", "attachment_ids": []string{agents.ID}})
	expect(t, r, 201)
	var act struct {
		ID string `json:"id"`
	}
	r.json(t, &act)
	for _, id := range []string{agents.ID, "att_unknown"} {
		for _, o := range []op{{"ask", "/human-actions", map[string]any{"type": "question", "title": "x"}},
			{"comment", "/human-actions/" + act.ID + "/comments", map[string]any{"body": "x"}}, {"clarify", "/human-actions/" + act.ID + "/clarify", map[string]any{"body": "x"}}} {
			if r := send(a, o, id); r.status != 403 {
				t.Fatalf("%s: %d %s", o.name, r.status, r.body)
			}
		}
	}
	expect(t, send(full, op{"comment", "/human-actions/" + act.ID + "/comments", map[string]any{"body": "x"}}, agents.ID), 201)
}
