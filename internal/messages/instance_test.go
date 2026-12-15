package messages

import (
	"errors"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/agenttools"
	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

const (
	otherRun = "run_01cccccccccccccccccccccccc" // a worker of the same role, another instance
	laterRun = "run_01dddddddddddddddddddddddd" // a later run of the worker's instance (a relaunch)
)

var waitFrom = From{Kind: "system", ID: "event-wait", Label: "Event wait"}

func (f *fx) sendSystem(m SystemMessage) (string, bool) {
	f.t.Helper()
	var (
		id      string
		created bool
	)
	must(f.t, f.s.W().TxNamed(f.ctx, "test", func(tx *store.Tx) (err error) {
		id, created, err = f.svc.SendSystemTx(f.ctx, tx, "spc_a", m)
		return err
	}))
	return id, created
}

func (f *fx) instanceRuns() {
	f.exec(
		"INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, desired, observed, status, launch_json, created_at, created_by, updated_at) "+
			"VALUES ('"+otherRun+"', 'spc_a', 'nod_1', 1, 'worker', 'implementor', 'codex', 'ins_x', 'running', 'running', 'idle', '{}', 0, 't', 0)",
		"INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, desired, observed, status, launch_json, created_at, created_by, updated_at) "+
			"VALUES ('"+laterRun+"', 'spc_a', 'nod_1', 1, 'worker', 'implementor', 'codex', 'ins_w', 'running', 'pending', '', '{}', 1, 't', 0)",
	)
}

func msgIDs(l []*Message) string {
	var out []string
	for _, m := range l {
		out = append(out, m.ID)
	}
	return strings.Join(out, ",")
}

// ADR-0123 §6.2: a message to an agent instance is read by whichever run of the instance reads its messages (a relaunch
// moves nothing) and by no run of another instance, not even one of the same role. Only a run of the instance may
// acknowledge it, and an agent cannot address an instance itself.
func TestInstanceMessagesBelongToTheInstance(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	f.instanceRuns()
	id, created := f.sendSystem(SystemMessage{From: waitFrom, ToKind: ToInstance, ToID: "ins_w", Subject: "Wait ewt_1 matched", Body: "b", DedupKey: "event-wait:ewt_1"})
	if !created {
		t.Fatal("not created")
	}
	if again, created := f.sendSystem(SystemMessage{From: waitFrom, ToKind: ToInstance, ToID: "ins_w", Subject: "x", DedupKey: "event-wait:ewt_1"}); created || again != id {
		t.Fatalf("a retried result made another message: %s %v", again, created)
	}
	other, err := f.svc.Fetch(f.ctx, Recipient{SpaceID: "spc_a", RunID: otherRun, Role: "implementor", InstanceID: "ins_x"})
	must(t, err)
	if len(other.Messages) != 0 {
		t.Fatalf("another instance read %s", msgIDs(other.Messages))
	}
	noInstance, err := f.svc.Fetch(f.ctx, Recipient{SpaceID: "spc_a", RunID: wrkRun, Role: "implementor"})
	must(t, err)
	if len(noInstance.Messages) != 0 {
		t.Fatalf("a recipient without its instance read %s", msgIDs(noInstance.Messages))
	}
	got, err := f.svc.Fetch(f.ctx, Recipient{SpaceID: "spc_a", RunID: wrkRun, Role: "implementor", InstanceID: "ins_w"})
	must(t, err)
	if len(got.Messages) != 1 || got.Messages[0].ID != id || got.Messages[0].ToKind != ToInstance || got.Messages[0].ToID != "ins_w" {
		t.Fatalf("the instance's run read %+v", got.Messages)
	}
	// The run ends before acknowledging it; the instance's next run reads it too and may acknowledge it.
	later, err := f.svc.Fetch(f.ctx, Recipient{SpaceID: "spc_a", RunID: laterRun, Role: "implementor", InstanceID: "ins_w"})
	must(t, err)
	if msgIDs(later.Messages) != id {
		t.Fatalf("the later run read %s", msgIDs(later.Messages))
	}
	err = f.svc.AckRun(f.ctx, op, Recipient{SpaceID: "spc_a", RunID: otherRun, Role: "implementor", InstanceID: "ins_x"}, id)
	if ae := (*apperr.Error)(nil); !errors.As(err, &ae) || ae.Code != apperr.CodeForbidden {
		t.Fatalf("another instance acknowledged it: %v", err)
	}
	must(t, f.svc.AckRun(f.ctx, op, Recipient{SpaceID: "spc_a", RunID: laterRun, Role: "implementor", InstanceID: "ins_w"}, id))

	m, err := f.svc.Get(f.ctx, "spc_a", id)
	must(t, err)
	if !isRecipient(m, &fleet.RunPrincipal{RunID: laterRun, Role: "implementor", InstanceID: "ins_w", Kind: agenttools.KindWorker}) ||
		isRecipient(m, &fleet.RunPrincipal{RunID: otherRun, Role: "implementor", InstanceID: "ins_x", Kind: agenttools.KindWorker}) ||
		isRecipient(m, &fleet.RunPrincipal{RunID: ctrlRun, Role: "control", InstanceID: "ins_c", Kind: agenttools.KindControl}) {
		t.Fatal("isRecipient does not follow the instance")
	}
	if _, _, err := ParseTo("instance:ins_w"); err == nil {
		t.Fatal("an agent may address an instance")
	}
}

// The notifier announces an instance message to the instance's idle run with the usual content-free line, and the
// watchdog's and idle stop's readers count it for the instance's runs only.
func TestNotifierAnnouncesInstanceMessages(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	f.instanceRuns()
	f.sendSystem(SystemMessage{From: waitFrom, ToKind: ToInstance, ToID: "ins_w", Subject: "Wait ewt_1 matched: secret subject", DedupKey: "event-wait:ewt_1"})
	must(t, f.n.Sweep(f.ctx))
	if f.q.count(wrkRun) != 1 || f.q.count(otherRun) != 0 {
		t.Fatalf("notices: worker %d, other instance %d", f.q.count(wrkRun), f.q.count(otherRun))
	}
	f.q.mu.Lock()
	text := f.q.notices[wrkRun][0]
	f.q.mu.Unlock()
	if !strings.Contains(text, "1 new message") || strings.Contains(text, "secret") {
		t.Fatalf("notice %q", text)
	}
	if w, err := f.svc.Waiting(f.ctx, Recipient{SpaceID: "spc_a", RunID: otherRun, Role: "implementor", InstanceID: "ins_x"}, f.clk.Now()); err != nil || w {
		t.Fatalf("waiting for another instance: %v %v", w, err)
	}
	if u, err := f.svc.Unacknowledged(f.ctx, Recipient{SpaceID: "spc_a", RunID: laterRun, Role: "implementor", InstanceID: "ins_w"}); err != nil || len(u) != 1 {
		t.Fatalf("unacknowledged for the instance: %v %v", u, err)
	}
}

// ADR-0123 §9.3: when an instance ended for good, its unacknowledged messages move to control with the route reason
// instance_ended, start over as stored (so control is noticed, or auto-started), and keep their content; acknowledged
// ones stay where they are.
func TestRouteInstanceToControl(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	stored, _ := f.sendSystem(SystemMessage{From: waitFrom, ToKind: ToInstance, ToID: "ins_w", Subject: "one", DedupKey: "event-wait:ewt_1"})
	read, _ := f.sendSystem(SystemMessage{From: waitFrom, ToKind: ToInstance, ToID: "ins_w", Subject: "two", DedupKey: "event-wait:ewt_2"})
	acked, _ := f.sendSystem(SystemMessage{From: waitFrom, ToKind: ToInstance, ToID: "ins_w", Subject: "three", DedupKey: "event-wait:ewt_3"})
	f.exec("UPDATE messages SET state = 'available', available_at = 1, delivered_via = 'mcp_fetch', noticed_at = 1, notice_command = 'cmd_x' WHERE id = '"+read+"'",
		"UPDATE messages SET state = 'acknowledged', acknowledged_at = 1 WHERE id = '"+acked+"'")
	var moved int
	must(t, f.s.W().TxNamed(f.ctx, "test", func(tx *store.Tx) (err error) {
		moved, err = f.svc.RouteInstanceToControlTx(f.ctx, tx, "spc_a", "ins_w", RouteInstanceEnded)
		return err
	}))
	if moved != 2 {
		t.Fatalf("moved %d, want 2", moved)
	}
	for _, id := range []string{stored, read} {
		m, err := f.svc.Get(f.ctx, "spc_a", id)
		must(t, err)
		if m.ToKind != "control" || m.ToID != "" || m.RoutedFrom != "instance:ins_w" || m.RouteReason != RouteInstanceEnded || m.State != Stored ||
			m.AvailableAt != nil || m.DeliveredVia != "" {
			t.Fatalf("routed message %+v", m)
		}
	}
	if m, _ := f.svc.Get(f.ctx, "spc_a", acked); m.ToKind != ToInstance || m.RouteReason != "" {
		t.Fatalf("an acknowledged message moved: %+v", m)
	}
	if w, err := f.svc.Waiting(f.ctx, Recipient{SpaceID: "spc_a", RunID: ctrlRun, Role: "control", InstanceID: "ins_c", Control: true}, f.clk.Now()); err != nil || !w {
		t.Fatalf("control is not waited for: %v %v", w, err)
	}
	in, err := f.svc.Fetch(f.ctx, Recipient{SpaceID: "spc_a", RunID: ctrlRun, Role: "control", InstanceID: "ins_c", Control: true})
	must(t, err)
	if len(in.Messages) != 2 {
		t.Fatalf("control read %s", msgIDs(in.Messages))
	}
}
