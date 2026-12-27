package app_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/api"
	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/auth"
	"github.com/aurimasniekis/go-spaceman/internal/authz"
	"github.com/aurimasniekis/go-spaceman/internal/config"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	hns "github.com/aurimasniekis/go-spaceman/internal/harness"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// ADR-0130: an inquiry run on a real central. Its kind is set on a run the node already has, because nothing in central starts one.
//
// SM-INQ-004: the run's credential opens none of the tools central has, whatever is registered.
// SM-INQ-005: the API starts no such run, sends it nothing and takes over no terminal.
// SM-INQ-015: transcript, recording and live terminal open for a reviewer's web session only, and a live stream ends when
// that access does.
func TestInquiryRunIsClosed(t *testing.T) {
	// Not parallel: the stream must end within a wall-clock bound.
	e := newFleetEnv(t)
	e.cfg.Auth.StreamRevalidate = config.Duration(time.Second)
	e.restartCentral()
	ctx := context.Background()
	e.enroll()
	e.startAgent()
	nodes, _ := e.c.Fleet.ListNodes(ctx)
	eventually(t, "connected", func() bool { n, _ := e.c.Fleet.GetNode(ctx, nodes[0].ID); return n.Connected })
	sp, err := e.c.Fleet.CreateSpace(ctx, admin, fleet.CreateSpaceInput{Slug: "inq", Name: "Inq", NodeID: nodes[0].ID})
	if err != nil {
		t.Fatal(err)
	}
	bindStubAccounts(t, e.c, sp.ID)
	eventually(t, "lease", func() bool { s, _ := e.c.Fleet.GetSpace(ctx, sp.ID); return s.Lease != nil && s.Lease.Valid })
	r, err := e.c.Fleet.LaunchRun(ctx, admin, sp.ID, fleet.LaunchInput{Kind: "worker", Role: "implementor", Harness: hns.KindCodex})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "running", func() bool { return e.run1(r.ID).Observed == "running" })
	eventually(t, "recording shipped", func() bool {
		res, err := e.c.Fleet.Recordings().Read(ctx, r.ID, 0)
		return err == nil && len(res.Records) > 0
	})
	data := []byte("{\"the\":\"held answer\"}\n")
	sum := sha256.Sum256(data)
	if ack := e.c.Usage.Chunk(ctx, nodes[0].ID, proto.TranscriptChunk{RunID: r.ID, Data: data, Size: int64(len(data)), Final: true, SHA256: hex.EncodeToString(sum[:])}); !ack.Done || ack.Error != "" {
		t.Fatalf("transcript: %+v", ack)
	}
	tok := e.runToken(r.ID)
	setKind := func(kind, role string) {
		t.Helper()
		if err := e.c.Store.W().Tx(ctx, func(tx *store.Tx) error {
			_, err := tx.SQL.ExecContext(ctx, `UPDATE runs SET kind = ?, role = ? WHERE id = ?`, kind, role, r.ID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}

	sys := audit.System
	if _, err := e.c.Auth.Create(ctx, sys, auth.CreateInput{Email: "adm@example.com", DisplayName: "Admin", Grants: []auth.GrantInput{{Role: authz.RoleAdmin, Domain: authz.Global}}}); err != nil {
		t.Fatal(err)
	}
	operator := []auth.GrantInput{{Role: authz.RoleOperator, Domain: sp.ID}}
	op, err := e.c.Auth.Create(ctx, sys, auth.CreateInput{Email: "op@example.com", DisplayName: "Op", Grants: operator})
	if err != nil {
		t.Fatal(err)
	}
	_, token, err := e.c.Auth.CreateAPIToken(ctx, &auth.Principal{User: op}, "all", operator, 24*time.Hour, false)
	if err != nil {
		t.Fatal(err)
	}
	root, _, err := e.c.Auth.IssueRootToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var session string
	if err := e.c.Store.W().Tx(ctx, func(tx *store.Tx) error {
		var err error
		session, err = e.c.Auth.CreateSessionTx(ctx, tx, op.ID, auth.MethodOIDC, auth.SessionMeta{Provider: "porch"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	web, bearer, rootHdr := []string{"Cookie", api.SessionCookieName(false) + "=" + session}, []string{"Authorization", "Bearer " + token}, []string{"Authorization", "Bearer " + root}
	base := e.srv.URL + api.Prefix + "/spaces/" + sp.ID
	do := func(method, path string, body any, hdr []string) (int, string) {
		t.Helper()
		rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		b, _ := json.Marshal(body)
		req, _ := http.NewRequestWithContext(rctx, method, base+path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(hdr[0], hdr[1])
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.Header.Get("Content-Type") == "text/event-stream" {
			return res.StatusCode, ""
		}
		out, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(out)
	}
	outputs := []string{"/recording", "/recording?tail=100", "/recording/download", "/terminal", "/terminal?tail=100", "/transcript"}
	check := func(what string, hdr []string, want int) {
		t.Helper()
		for _, p := range outputs {
			if got, body := do(http.MethodGet, "/runs/"+r.ID+p, nil, hdr); got != want {
				t.Errorf("%s: GET %s: %d, want %d (%s)", what, p, got, want, body)
			}
		}
	}
	// As a worker everyone with recording:read and terminal:watch reads them.
	check("API token, worker run", bearer, 200)
	check("root token, worker run", rootHdr, 200)

	setKind(proto.KindInquiry, proto.RoleInquiry)
	check("API token", bearer, 403)
	check("root token", rootHdr, 403)
	check("web session", web, 200)

	ch := openSSE(t, http.DefaultClient, base+"/runs/"+r.ID+"/terminal", web...)
	// The viewer keeps the session and terminal:watch: only the right to review inquiries is gone.
	if err := e.c.Authz.WithholdForTest(authz.InquiryReview); err != nil {
		t.Fatal(err)
	}
	if got := waitEnd(t, ch, 10*time.Second); got != api.EndForbidden {
		t.Errorf("the open stream ended with %q", got)
	}
	check("web session without inquiry:review", web, 403)
	if err := e.c.Authz.Reload(ctx); err != nil {
		t.Fatal(err)
	}

	// Every tool central has, through the run's own credential.
	names := e.c.Tools.Names()
	if len(names) < 40 {
		t.Fatalf("only %d tools registered", len(names))
	}
	p := &fleet.RunPrincipal{RunID: r.ID, SpaceID: sp.ID, Kind: proto.KindInquiry, Role: proto.RoleInquiry, InstanceID: r.InstanceID}
	raw, err := e.c.Tools.Dispatch(ctx, p, proto.ToolCatalog, nil)
	var catalog []proto.AgentTool
	if err != nil || json.Unmarshal(raw, &catalog) != nil {
		t.Fatalf("catalog: %s, %v", raw, err)
	}
	for _, x := range catalog {
		if !proto.InquiryToolAllowed(x.Name) {
			t.Errorf("the catalog offers %s", x.Name)
		}
	}
	for _, name := range append(names, "some__upstream", "not_a_tool") {
		if proto.InquiryToolAllowed(name) {
			continue
		}
		if _, err := e.c.Tools.Dispatch(ctx, p, name, nil); apperr.CodeOf(err) != apperr.CodeForbidden {
			t.Errorf("%s: %v, want forbidden", name, err)
		}
	}
	if res := e.bridgeCall(r.ID, tok, proto.ToolCatalog, nil); !res.OK || strings.Contains(string(res.Result), "spaceman_") {
		t.Errorf("catalog over the node connection: %+v", res)
	}
	if res := e.bridgeCall(r.ID, tok, "spaceman_inbox_add", map[string]any{"body": "x"}); res.OK || res.Code != "forbidden" {
		t.Errorf("a tool over the node connection: %+v", res)
	}
	ctl := &fleet.RunPrincipal{RunID: "run_ctl", SpaceID: sp.ID, Kind: "control", Role: "control", InstanceID: "ins_ctl"}
	if _, err := e.c.Tools.Dispatch(ctx, ctl, "spaceman_worker_stop", json.RawMessage(fmt.Sprintf(`{"run_id":%q}`, r.ID))); apperr.CodeOf(err) != apperr.CodeForbidden {
		t.Errorf("control stops an inquiry run: %v", err)
	}

	// The API, as the root token: nothing starts, reaches or takes over such a run.
	for _, c := range []struct {
		what, path string
		body       any
		want       []int
	}{
		{"launch by kind", "/runs", map[string]any{"kind": "inquiry", "role": "x", "harness": "claude-code"}, []int{403, 422}},
		{"launch by the reserved name", "/runs", map[string]any{"kind": "worker", "role": "inquiry", "harness": "claude-code"}, []int{403}},
		{"launch into its instance", "/runs", map[string]any{"kind": "worker", "role": "implementor", "harness": "codex", "instance_id": r.InstanceID}, []int{403}},
		{"input", "/runs/" + r.ID + "/input", map[string]any{"text": "hi", "force": true}, []int{403}},
		{"message to the run", "/messages", map[string]any{"to": "run:" + r.ID, "subject": "s", "body": "b"}, []int{403}},
		{"message to the role", "/messages", map[string]any{"to": "role:inquiry", "subject": "s", "body": "b"}, []int{403}},
		{"restart", "/runs/" + r.ID + "/restart", map[string]any{"when": "now"}, []int{409, 412, 422}},
	} {
		if got, body := do(http.MethodPost, c.path, c.body, rootHdr); !slices.Contains(c.want, got) {
			t.Errorf("%s: %d, want one of %v (%s)", c.what, got, c.want, body)
		}
	}
	if _, err := e.c.Fleet.StartTakeover(ctx, admin, "me", r.ID); apperr.CodeOf(err) != apperr.CodeForbidden {
		t.Errorf("takeover: %v", err)
	}
	if n := len(e.run.LiveByLabel("spaceman.run", r.ID)); n != 1 {
		t.Errorf("%d terminals of the run", n)
	}
}
