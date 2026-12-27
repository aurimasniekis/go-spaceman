package agenttools

import (
	"fmt"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/events/template"
	"github.com/aurimasniekis/go-spaceman/internal/eventwaits"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

const (
	waitSubject = "evt.github.acct.webhook.workflow_run.completed"
	waitSubDef  = `{"subject":"` + waitSubject + `","variables":[],"filters":[{"path":"data.repository.full_name","op":"eq","value":"o/r"}],"title":"t","body":""}`
)

func sha40(c byte) string { return strings.Repeat(string(c), 40) }

func waitArgs(c byte) map[string]any {
	return map[string]any{"kind": "workflow_run", "repository": "o/r", "head_sha": sha40(c), "timeout": "30m"}
}

func (f *fx) exec(q string) {
	f.t.Helper()
	must(f.t, f.s.W().TxNamed(f.ctx, "test", func(tx *store.Tx) error { _, err := tx.SQL.ExecContext(f.ctx, q); return err }))
}

func (f *fx) toolNames(p *fleet.RunPrincipal) string {
	f.t.Helper()
	raw, err := f.r.Dispatch(f.ctx, p, proto.ToolCatalog, nil)
	must(f.t, err)
	return string(raw)
}

type waitAckOut struct {
	ID        string   `json:"id"`
	State     string   `json:"state"`
	CoveredBy []string `json:"covered_by"`
	Existing  bool     `json:"existing"`
	Result    string   `json:"result"`
	Outcome   *struct {
		Result string `json:"result"`
	} `json:"outcome"`
	Note string `json:"note"`
}

type waitListOut struct {
	Waits      []map[string]any `json:"waits"`
	Total      int              `json:"total"`
	NextCursor string           `json:"next_cursor"`
	View       string           `json:"view"`
}

func (f *fx) wait(p *fleet.RunPrincipal, args map[string]any) waitAckOut {
	f.t.Helper()
	var out waitAckOut
	must(f.t, f.call(p, "spaceman_wait_for", args, &out))
	return out
}

func principal(id, kind string) *fleet.RunPrincipal {
	return &fleet.RunPrincipal{RunID: "run_" + id, SpaceID: "spc_a", Kind: kind, Role: kind, InstanceID: "ins_" + id}
}

// The catalog offers the three tools only to a space with an enabled subscription, and a call without one is refused.
func TestWaitToolsCatalogAndHidden(t *testing.T) {
	f := newFx(t)
	other := &fleet.RunPrincipal{RunID: "run_b", SpaceID: "spc_b", Kind: KindWorker, Role: "w", InstanceID: "ins_b"}
	for _, n := range []string{"spaceman_wait_for", "spaceman_waits_list", "spaceman_wait_cancel"} {
		if !strings.Contains(f.toolNames(f.wrk), n) {
			t.Errorf("%s missing from a space with a subscription", n)
		}
		if strings.Contains(f.toolNames(other), n) {
			t.Errorf("%s offered to a space without one", n)
		}
	}
	args := waitArgs('a')
	args["repository"] = "o/r"
	err := f.call(other, "spaceman_wait_for", args, nil)
	code(t, err, apperr.CodePrecondition)
	if !strings.Contains(err.Error(), "receives no workflow_run events for o/r") || !strings.Contains(err.Error(), "Subscriptions that could: none") {
		t.Fatalf("refusal text: %v", err)
	}
	code(t, f.call(other, "spaceman_waits_list", map[string]any{}, nil), apperr.CodePrecondition)
	code(t, f.call(other, "spaceman_wait_cancel", map[string]any{"wait_id": "ewt_x"}, nil), apperr.CodePrecondition)
	f.exec(`UPDATE event_subscriptions SET enabled = 0`)
	if strings.Contains(f.toolNames(f.wrk), "spaceman_wait_for") {
		t.Fatal("a disabled subscription still shows the tools")
	}
	code(t, f.call(f.wrk, "spaceman_wait_for", args, nil), apperr.CodePrecondition)
}

// The GitLab arguments reach the service: without a GitLab subscription the refusal names what is missing.
func TestWaitForGitLabKinds(t *testing.T) {
	f := newFx(t)
	for name, args := range map[string]map[string]any{
		"gitlab_pipeline by commit":        {"kind": "gitlab_pipeline", "head_sha": sha40('a')},
		"gitlab_pipeline by id":            {"kind": "gitlab_pipeline", "pipeline_id": 31, "fresh": true},
		"gitlab_pipeline by merge request": {"kind": "gitlab_pipeline", "merge_request": 7},
		"gitlab_merge_request":             {"kind": "gitlab_merge_request", "merge_request": 7, "actions": []string{"merged", "approved"}},
	} {
		args["repository"], args["timeout"] = "group/sub/app", "5m"
		err := f.call(f.wrk, "spaceman_wait_for", args, nil)
		code(t, err, apperr.CodePrecondition)
		if !strings.Contains(err.Error(), "for group/sub/app") || !strings.Contains(err.Error(), "gitlab-") {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, args := range map[string]map[string]any{
		"no key":              {"kind": "gitlab_pipeline"},
		"two keys":            {"kind": "gitlab_pipeline", "head_sha": sha40('a'), "pipeline_id": 1},
		"no actions":          {"kind": "gitlab_merge_request", "merge_request": 7},
		"unknown action":      {"kind": "gitlab_merge_request", "merge_request": 7, "actions": []string{"synchronize"}},
		"no merge request":    {"kind": "gitlab_merge_request", "actions": []string{"merged"}},
		"pull_request":        {"kind": "gitlab_pipeline", "head_sha": sha40('a'), "pull_request": 1},
		"a bare project name": {"kind": "gitlab_pipeline", "head_sha": sha40('a'), "repository": "app"},
	} {
		if args["repository"] == nil {
			args["repository"] = "group/app"
		}
		args["timeout"] = "5m"
		if err := f.call(f.wrk, "spaceman_wait_for", args, nil); apperr.CodeOf(err) != apperr.CodeInvalid {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

// Every run kind may wait; arguments are decoded strictly and validated by the service.
func TestWaitForKindsAndValidation(t *testing.T) {
	f := newFx(t)
	for i, kind := range allKinds {
		p := principal(fmt.Sprintf("k%d", i), kind)
		if got := f.wait(p, waitArgs('a')); got.State != "waiting" || !strings.HasPrefix(got.ID, "ewt_") || len(got.CoveredBy) != 1 || got.CoveredBy[0] != "ci" {
			t.Fatalf("%s: %+v", kind, got)
		}
	}
	bad := waitArgs('a')
	bad["bogus"] = 1
	code(t, f.call(f.wrk, "spaceman_wait_for", bad, nil), apperr.CodeInvalid)
	for name, mut := range map[string]func(m map[string]any){
		"no timeout":                     func(m map[string]any) { delete(m, "timeout") },
		"bad timeout":                    func(m map[string]any) { m["timeout"] = "soon" },
		"unknown kind":                   func(m map[string]any) { m["kind"] = "deploy" },
		"short sha":                      func(m map[string]any) { m["head_sha"] = "abc" },
		"two keys":                       func(m map[string]any) { m["pull_request"] = 3 },
		"bad view":                       func(m map[string]any) { m["view"] = "wide" },
		"merge_request on a GitHub kind": func(m map[string]any) { delete(m, "head_sha"); m["merge_request"] = 3 },
		"pipeline_id on a GitHub kind":   func(m map[string]any) { delete(m, "head_sha"); m["pipeline_id"] = 3 },
	} {
		m := waitArgs('b')
		mut(m)
		if err := f.call(principal("v", KindWorker), "spaceman_wait_for", m, nil); apperr.CodeOf(err) != apperr.CodeInvalid {
			t.Errorf("%s: got %v", name, err)
		}
	}
	for _, d := range []string{"10s", "1000h"} {
		m := waitArgs('b')
		m["timeout"] = d
		code(t, f.call(f.wrk, "spaceman_wait_for", m, nil), apperr.CodePrecondition)
	}
	code(t, f.call(f.wrk, "spaceman_wait_for", map[string]any{"kind": "event", "subject": "evt.spaceman.>", "timeout": "5m"}, nil), apperr.CodeInvalid)
	nc := waitArgs('c')
	nc["repository"] = "o/other"
	code(t, f.call(f.wrk, "spaceman_wait_for", nc, nil), apperr.CodePrecondition)
}

// The same matcher from the same instance returns the open wait; another instance gets its own.
func TestWaitForIdempotent(t *testing.T) {
	f := newFx(t)
	a := f.wait(f.wrk, waitArgs('a'))
	b := f.wait(f.wrk, waitArgs('a'))
	if b.ID != a.ID || !b.Existing || a.Existing {
		t.Fatalf("repeat: %+v %+v", a, b)
	}
	if c := f.wait(principal("w2", KindWorker), waitArgs('a')); c.ID == a.ID {
		t.Fatal("another instance shares the wait")
	}
	var l waitListOut
	must(t, f.call(f.wrk, "spaceman_waits_list", map[string]any{}, &l))
	if l.Total != 1 {
		t.Fatalf("own waits: %+v", l)
	}
}

// A run sees and cancels only its own instance's waits; control sees and cancels the space's.
func TestWaitsListAndCancelScope(t *testing.T) {
	f := newFx(t)
	w2 := principal("w2", KindWorker)
	mine, theirs := f.wait(f.wrk, waitArgs('a')), f.wait(w2, waitArgs('b'))
	var l waitListOut
	must(t, f.call(w2, "spaceman_waits_list", map[string]any{}, &l))
	if l.Total != 1 || l.Waits[0]["id"] != theirs.ID {
		t.Fatalf("worker 2 sees: %+v", l)
	}
	must(t, f.call(f.ctrl, "spaceman_waits_list", map[string]any{}, &l))
	if l.Total != 2 {
		t.Fatalf("control sees: %+v", l)
	}
	must(t, f.call(f.ctrl, "spaceman_waits_list", map[string]any{"run_id": f.wrk.RunID}, &l))
	if l.Total != 1 || l.Waits[0]["id"] != mine.ID {
		t.Fatalf("control by run: %+v", l)
	}
	must(t, f.call(f.wrk, "spaceman_waits_list", map[string]any{"state": "waiting"}, &l))
	if l.Total != 1 || l.Waits[0]["id"] != mine.ID {
		t.Fatalf("state waiting is the open filter: %+v", l)
	}
	code(t, f.call(w2, "spaceman_wait_cancel", map[string]any{"wait_id": mine.ID}, nil), apperr.CodeNotFound)
	var ack map[string]any
	must(t, f.call(f.wrk, "spaceman_wait_cancel", map[string]any{"wait_id": mine.ID}, &ack))
	if ack["state"] != "cancelled" || ack["id"] != mine.ID || ack["matcher"] != nil {
		t.Fatalf("cancel ack: %v", ack)
	}
	code(t, f.call(f.wrk, "spaceman_wait_cancel", map[string]any{"wait_id": mine.ID}, nil), apperr.CodePrecondition)
	must(t, f.call(f.ctrl, "spaceman_wait_cancel", map[string]any{"wait_id": theirs.ID, "view": "full"}, &ack))
	if ack["state"] != "cancelled" || ack["matcher"] == nil {
		t.Fatalf("control cancel: %v", ack)
	}
	other := &fleet.RunPrincipal{RunID: "run_b", SpaceID: "spc_b", Kind: KindControl, Role: "control", InstanceID: "ins_b"}
	code(t, f.call(other, "spaceman_wait_cancel", map[string]any{"wait_id": theirs.ID}, nil), apperr.CodePrecondition)
	must(t, f.call(f.wrk, "spaceman_waits_list", map[string]any{"state": "all"}, &l))
	if l.Total != 1 || l.Waits[0]["state"] != "cancelled" {
		t.Fatalf("state all: %+v", l)
	}
	code(t, f.call(f.wrk, "spaceman_waits_list", map[string]any{"state": "done"}, nil), apperr.CodeInvalid)
	var noInstance = &fleet.RunPrincipal{RunID: "run_n", SpaceID: "spc_a", Kind: KindWorker}
	code(t, f.call(noInstance, "spaceman_waits_list", map[string]any{}, nil), apperr.CodeForbidden)
}

// A row names the finished runs that no workflows entry matches.
func TestWaitRowNamesUnlistedRuns(t *testing.T) {
	f := newFx(t)
	a := waitArgs('a')
	a["workflows"] = []string{".github/workflows/ci.yaml"}
	f.wait(f.wrk, a)
	f.exec(`UPDATE event_waits SET progress_json = '{"unlisted":["CI (.github/workflows/ci.yml)"]}'`)
	var l waitListOut
	must(t, f.call(f.wrk, "spaceman_waits_list", map[string]any{}, &l))
	if got := l.Waits[0]["progress"]; got != "0 of 1 workflows completed; seen, but not in your list: `CI (.github/workflows/ci.yml)`" {
		t.Fatalf("progress %v", got)
	}
}

// A list pages by keyset, shows summary rows by default and the matcher with view full or fields.
func TestWaitsListCompact(t *testing.T) {
	f := newFx(t)
	var ids []string
	for _, c := range []byte("abc") {
		a := waitArgs(c)
		a["note"] = "then merge"
		ids = append(ids, f.wait(f.wrk, a).ID)
		f.exec("UPDATE event_waits SET created_at = created_at + " + fmt.Sprint(int(c)) + " WHERE id = '" + ids[len(ids)-1] + "'")
	}
	seen := map[string]bool{}
	cursor := ""
	for pages := 0; pages < 5; pages++ {
		var l waitListOut
		args := map[string]any{"limit": 2}
		if cursor != "" {
			args["cursor"] = cursor
		}
		must(t, f.call(f.wrk, "spaceman_waits_list", args, &l))
		if l.View != "summary" || l.Total != 3 {
			t.Fatalf("page: %+v", l)
		}
		for _, w := range l.Waits {
			if w["matcher"] != nil || w["note"] != nil || w["state"] != "waiting" || w["label"] == nil {
				t.Fatalf("summary row: %v", w)
			}
			id := w["id"].(string)
			if seen[id] {
				t.Fatalf("%s twice", id)
			}
			seen[id] = true
		}
		if cursor = l.NextCursor; cursor == "" {
			break
		}
	}
	if len(seen) != 3 {
		t.Fatalf("seen %v of %v", seen, ids)
	}
	var l waitListOut
	must(t, f.call(f.wrk, "spaceman_waits_list", map[string]any{"view": "full"}, &l))
	if l.Waits[0]["matcher"] == nil || l.Waits[0]["note"] != "then merge" {
		t.Fatalf("full: %v", l.Waits[0])
	}
	var narrow waitListOut
	must(t, f.call(f.wrk, "spaceman_waits_list", map[string]any{"fields": []string{"note"}}, &narrow))
	if len(narrow.Waits[0]) != 2 || narrow.Waits[0]["note"] != "then merge" {
		t.Fatalf("fields: %v", narrow.Waits[0])
	}
	code(t, f.call(f.wrk, "spaceman_waits_list", map[string]any{"fields": []string{"nope"}}, nil), apperr.CodeInvalid)
	code(t, f.call(f.wrk, "spaceman_waits_list", map[string]any{"cursor": "junk"}, nil), apperr.CodeInvalid)
}

// A completion SpaceMan already knows answers the call at once: state matched, the outcome in the answer.
func TestWaitForMatchedByLookback(t *testing.T) {
	f := newFx(t)
	data := fmt.Sprintf(`{"repository":{"full_name":"o/r"},"payload":{"workflow_run":{"id":5,"run_attempt":1,"head_sha":%q,"conclusion":"success","path":".github/workflows/ci.yml","name":"CI"}}}`, sha40('a'))
	must(t, f.d.EventWaits.Observe(f.ctx, eventwaitsObservation(data)))
	got := f.wait(f.wrk, waitArgs('a'))
	if got.State != "matched" || got.Result != "success" || got.Outcome == nil || got.Outcome.Result != "success" {
		t.Fatalf("matched: %+v", got)
	}
}

func eventwaitsObservation(data string) eventwaits.Observation {
	return eventwaits.Observation{SpaceID: "spc_a", SubscriptionID: "sub_ci", Event: template.Event{ID: "e1", Subject: waitSubject, Data: []byte(data)},
		Outcome: "filtered", InScope: true, Origin: "live"}
}
