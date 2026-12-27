package limits

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/changefeed"
	"github.com/aurimasniekis/go-spaceman/internal/eventbus"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/obs/metrics"
	"github.com/aurimasniekis/go-spaceman/internal/obs/metrics/metricstest"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/storetest"
)

// slotFx is fx with three spaces under a lease and a real fleet service, so that launches go through LaunchRun.
type slotFx struct {
	*fx
	fl *fleet.Service
	// told are the messages to control: "space: body", in the order of their transactions.
	told []string
	keys map[string]bool
}

func newSlotFx(t *testing.T, opts ...storetest.Option) *slotFx {
	t.Helper()
	f := &slotFx{fx: newFx(t, opts...), keys: map[string]bool{}}
	f.exec(`INSERT INTO spaces (id, slug, name, node_id, state, workdir, created_at, created_by, updated_at) VALUES ('spc_c', 'ccc', 'C', 'nod_1', 'active', 'c', 0, 't', 0)`)
	for _, s := range []string{"spc_a", "spc_b", "spc_c"} {
		f.exec(fmt.Sprintf(`INSERT INTO execution_leases (space_id, node_id, generation, state, granted_at, renewed_at, expires_at)
			VALUES ('%s', 'nod_1', 1, 'active', 0, 0, %d)`, s, f.clk.Now().Add(1000*time.Hour).UnixMicro()))
	}
	f.fl = fleet.New(f.s, f.kr, audit.NewWriter(f.kr), eventbus.New(), changefeed.New(nil), fleet.Options{Clock: f.clk, Admit: f.svc.Admit,
		OnSlotsChanged: f.svc.WakeSlots})
	f.svc.NotifyControlTx = func(_ context.Context, tx *store.Tx, spaceID, dedup, _, body string) (bool, error) {
		tx.AfterCommit(func() {
			if !f.keys[dedup] {
				f.keys[dedup] = true
				f.told = append(f.told, spaceID+": "+body)
			}
		})
		return true, nil
	}
	return f
}

func control(space string) audit.Actor {
	return audit.Actor{Type: audit.ActorAgent, ID: "run_ctl_" + space}
}

func (f *slotFx) launch(actor audit.Actor, space string) error {
	_, err := f.fl.LaunchRun(f.ctx, actor, space, fleet.LaunchInput{Kind: "worker", Role: "implementor", Harness: "claude-code", Prompt: "p"})
	return err
}

// ask is a launch by the space's control.
func (f *slotFx) ask(space string) error { return f.launch(control(space), space) }

func (f *slotFx) starts(space string) {
	f.t.Helper()
	if err := f.ask(space); err != nil {
		f.t.Fatalf("launch of %s: %v", space, err)
	}
}

// refusedFor asks and wants the refusal of a full node; refusal returns it.
func (f *slotFx) refusedFor(space string) {
	f.t.Helper()
	_ = f.refusal(space)
}

func (f *slotFx) refusal(space string) error {
	f.t.Helper()
	err := f.ask(space)
	if !fleet.IsNodeFull(err) || apperr.CodeOf(err) != apperr.CodeRateLimited {
		f.t.Fatalf("launch of %s: %v, want node_full", space, err)
	}
	return err
}

func (f *slotFx) endRun(id string) {
	f.t.Helper()
	f.exec(fmt.Sprintf(`UPDATE runs SET observed = 'exited', desired = 'stopped', ended_at = %d WHERE id = '%s'`, f.clk.Now().UnixMicro(), id))
	f.svc.WakeSlots()
}

func (f *slotFx) pass() int {
	f.t.Helper()
	n, err := f.svc.SlotsDue(f.ctx)
	must(f.t, err)
	return n
}

func (f *slotFx) count(q string) (n int) {
	f.t.Helper()
	must(f.t, f.s.ReadDB().QueryRowContext(f.ctx, q).Scan(&n))
	return n
}

// place renders a space's request: "-" without one, else "waits" or "held", with the parked run's wait and "control"
// when control asked.
func (f *slotFx) place(space string) string {
	f.t.Helper()
	out := "-"
	rows, err := f.s.ReadDB().QueryContext(f.ctx, `SELECT CASE WHEN hold_until IS NULL THEN 'waits' ELSE 'held' END ||
		CASE WHEN hold_wait_id <> '' THEN ' ' || hold_wait_id ELSE '' END || CASE control_asked WHEN 1 THEN ' control' ELSE '' END
		FROM node_slot_requests WHERE space_id = ?`, space)
	must(f.t, err)
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		must(f.t, rows.Scan(&out))
	}
	must(f.t, rows.Err())
	return out
}

func (f *slotFx) places(a, b, c string) {
	f.t.Helper()
	if ga, gb, gc := f.place("spc_a"), f.place("spc_b"), f.place("spc_c"); ga != a || gb != b || gc != c {
		f.t.Fatalf("places: A %q, B %q, C %q; want %q, %q, %q", ga, gb, gc, a, b, c)
	}
}

func (f *slotFx) tolds(want ...string) {
	f.t.Helper()
	ok := len(f.told) == len(want)
	for i := 0; ok && i < len(want); i++ {
		space, text, _ := strings.Cut(want[i], ": ")
		ok = strings.HasPrefix(f.told[i], space+": "+text)
	}
	if !ok {
		f.t.Fatalf("told control:\n%s\nwant:\n%s", strings.Join(f.told, "\n"), strings.Join(want, "\n"))
	}
	f.told = nil
}

// parked seeds a worker run that ended and its wait. cause "" is a usage limit.
func (f *slotFx) parked(id, space, cause, reason string, resumeIn time.Duration) {
	f.t.Helper()
	now := f.clk.Now().UnixMicro()
	f.exec(fmt.Sprintf(`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, session_id, desired, observed, launch_json,
		created_at, created_by, updated_at, ended_at) VALUES ('run_%s', '%s', 'nod_1', 1, 'worker', 'implementor', 'claude-code', '%s', '', 'running', 'exited',
		'{}', 0, 't', 0, %d)`, id, space, ids.New(ids.Instance), now),
		fmt.Sprintf(`INSERT INTO limit_waits (id, space_id, run_id, run_kind, role, node_id, instance_id, harness, launch_json, resume_at, cause, last_error,
		created_at, updated_at) SELECT '%s', space_id, id, kind, role, node_id, instance_id, harness, '{"prompt":"p"}', %d, '%s', '%s', %d, %d FROM runs
		WHERE id = 'run_%s'`, id, f.clk.Now().Add(resumeIn).UnixMicro(), cause, reason, now, now, id))
}

func (f *slotFx) waitState(id string) string {
	f.t.Helper()
	w, err := f.s.R().GetLimitWait(f.ctx, id)
	must(f.t, err)
	return strings.TrimSuffix(w.State+" "+w.LastError, " ")
}

func (f *slotFx) resumeDue() {
	f.t.Helper()
	_, err := f.fl.LimitWaitsDue(f.ctx)
	must(f.t, err)
}

const heldText = "A worker slot is held for this space until 09:05 UTC. Launch the worker you want with spaceman_worker_launch"

// SM-LIMIT-004, SM-LIMIT-005, SM-LIMIT-006: on a full node a refused launch of control records its space's place, once;
// the freed slot is held for the space with the fewest slots and its control told; its launch uses the hold, and nobody
// else's does.
func TestSlotTurns(t *testing.T) {
	f := newSlotFx(t)
	var a []string
	for range 4 {
		a = append(a, f.run("spc_a", "worker"))
	}
	err := f.refusal("spc_a")
	for _, want := range []string{"node_full: the space's node has no free worker slot for this space now", "(capacity 4: 0 used by other spaces, 4 by this space, 0 held, reserved or kept for restarting runs)",
		"Your request is recorded since 09:00 UTC; no space goes before you.", "Don't ask again", "SpaceMan messages you when a slot is held for you"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal lacks %q: %v", want, err)
		}
	}
	f.clk.Advance(time.Second)
	if err := f.refusal("spc_b"); strings.Contains(err.Error(), "spc_a") || strings.Contains(err.Error(), a[0]) || !strings.Contains(err.Error(), "4 used by other spaces") {
		t.Fatalf("a refusal names another space or its runs: %v", err)
	}
	f.places("waits control", "waits control", "-")
	// Asking again writes nothing and keeps the time.
	const written = `SELECT (SELECT sum(since + holds) FROM node_slot_requests) + (SELECT count(*) FROM changes) + (SELECT count(*) FROM audit_events) +
		(SELECT count(*) FROM runs) + (SELECT count(*) FROM node_commands)`
	before := f.count(written)
	f.clk.Advance(time.Minute)
	f.refusedFor("spc_a")
	f.clk.Advance(-time.Minute)
	if f.count(written) != before {
		t.Fatal("asking again changed the place")
	}
	f.pass()
	f.places("waits control", "waits control", "-")
	f.tolds()

	f.endRun(a[0])
	if n := f.pass(); n != 1 {
		t.Fatalf("%d requests changed", n)
	}
	f.places("waits control", "held control", "-")
	f.tolds("spc_b: " + heldText)
	if n := f.pass(); n != 0 {
		t.Fatal("a second pass changed something")
	}
	// The held slot is nobody else's: not A's, not a third space's, not a person's.
	if err := f.refusal("spc_a"); !strings.Contains(err.Error(), "1 held, reserved or kept for restarting runs") {
		t.Fatalf("refusal: %v", err)
	}
	f.refusedFor("spc_c")
	if err := f.launch(admin, "spc_a"); !fleet.IsNodeFull(err) || !strings.Contains(err.Error(), "Nothing was recorded; try again later") {
		t.Fatalf("a person's launch: %v", err)
	}
	f.starts("spc_b")
	f.places("waits control", "-", "waits control")
	// B has more work: its next launch records a new place. The next slot is C's, which has none.
	f.refusedFor("spc_b")
	f.endRun(a[1])
	f.pass()
	f.places("waits control", "waits control", "held control")
	f.tolds("spc_c: " + heldText)
	if n := f.count(`SELECT count(*) FROM runs WHERE observed NOT IN ('exited')`); n != 3 {
		t.Fatalf("%d live runs", n)
	}
}

// With no node full nothing is recorded, nobody is told and the job has nothing to do. A launch by a person or token never
// records a place, and a node without a capacity refuses nobody.
func TestSlotsNothingRecorded(t *testing.T) {
	f := newSlotFx(t)
	for range 2 {
		f.starts("spc_a")
		f.starts("spc_b")
	}
	if at, err := f.svc.NextSlots(f.ctx); err != nil || !at.IsZero() {
		t.Fatalf("job due %v (%v)", at, err)
	}
	if err := f.launch(admin, "spc_c"); !fleet.IsNodeFull(err) {
		t.Fatalf("API launch: %v", err)
	}
	f.places("-", "-", "-")
	f.refusedFor("spc_c")
	f.exec(`UPDATE nodes SET capacity = 0`)
	f.starts("spc_c")
	f.places("-", "-", "-")
	f.tolds()
}

// The right space wins even when another one's launch is the first thing after a run ended: the launch deals too, and
// the hold it gives commits with its own refusal.
func TestSlotLaunchDealsBeforeTheJob(t *testing.T) {
	f := newSlotFx(t)
	a := []string{f.run("spc_a", "worker"), f.run("spc_a", "worker"), f.run("spc_a", "worker"), f.run("spc_a", "worker")}
	f.refusedFor("spc_b")
	f.endRun(a[0])
	f.refusedFor("spc_a")
	f.places("waits control", "held control", "-")
	f.tolds("spc_b: " + heldText)
	// An admitted launch stores the holds of the others as well.
	f.endRun(a[1])
	f.endRun(a[2])
	f.starts("spc_c")
	f.places("held control", "held control", "-")
}

// One miss ends the request: control is told, the slot goes on, and asking again at once gives the same right.
func TestSlotMissedHold(t *testing.T) {
	f := newSlotFx(t)
	a := []string{f.run("spc_a", "worker"), f.run("spc_a", "worker"), f.run("spc_a", "worker"), f.run("spc_a", "worker")}
	f.refusedFor("spc_b")
	f.clk.Advance(time.Second)
	f.refusedFor("spc_a")
	f.clk.Advance(-time.Second)
	f.endRun(a[0])
	f.pass()
	f.tolds("spc_b: " + heldText)
	next, err := f.svc.NextSlots(f.ctx)
	must(t, err)
	if d := next.Sub(f.clk.Now()); d != time.Minute {
		t.Fatalf("next pass in %v", d)
	}
	f.clk.Advance(5 * time.Minute)
	f.pass()
	f.places("held control", "-", "-")
	f.tolds("spc_b: The worker slot held for this space until 09:05 UTC was not used and went on. Your place has ended.",
		"spc_a: A worker slot is held for this space until 09:10 UTC")
	f.refusedFor("spc_b")
	f.endRun(a[1])
	f.pass()
	f.places("held control", "held control", "-")
	// A control that comes just too late learns it from its launch, not from a message about its old place.
	f.told = nil
	f.exec(`UPDATE nodes SET capacity = 2`)
	f.clk.Advance(6 * time.Minute)
	f.refusedFor("spc_b")
	f.places("-", "waits control", "-")
	f.tolds("spc_a: The worker slot held for this space until 09:10 UTC was not used")
}

// SM-LIMIT-011: what a space could start on a full node leaves out the slots of others, and the metrics count requests,
// waiting time and unused holds.
func TestSlotNodeFreeAndMetrics(t *testing.T) {
	f := newSlotFx(t)
	m := metrics.New()
	f.svc.Metrics = m
	a := []string{f.run("spc_a", "worker"), f.run("spc_a", "worker"), f.run("spc_a", "worker"), f.run("spc_a", "worker")}
	free := func(space string, want int64) {
		t.Helper()
		if got, capped, err := f.svc.NodeFree(f.ctx, space, "nod_1"); err != nil || !capped || got != want {
			t.Fatalf("free for %s: %d capped %v err %v, want %d", space, got, capped, err, want)
		}
	}
	value := func(name string, want float64, labels ...string) {
		t.Helper()
		if got := metricstest.Value(t, m, "spaceman_"+name, labels...); got != want {
			t.Fatalf("%s %v = %v, want %v", name, labels, got, want)
		}
	}
	f.refusedFor("spc_b")
	f.endRun(a[0])
	free("spc_b", 1)
	free("spc_a", 0) // the slot is B's turn, before a hold says so
	free("spc_c", 0)
	f.pass()
	free("spc_b", 1)
	free("spc_c", 0)
	value("node_slot_requests", 1)
	// The hold runs out: a miss, five unused minutes, and the slot is anybody's.
	f.clk.Advance(5 * time.Minute)
	free("spc_c", 1)
	f.pass()
	value("node_slot_requests_ended_total", 1, "outcome", "missed")
	value("node_slot_unused_hold_seconds_total", 300)
	free("spc_c", 1)
	f.starts("spc_c")
	f.refusedFor("spc_b")
	f.clk.Advance(10 * time.Minute)
	f.endRun(a[1])
	f.pass()
	f.starts("spc_b")
	value("node_slot_requests_ended_total", 1, "outcome", "used")
	value("node_slot_wait_seconds", 1)
	value("node_slot_unused_hold_seconds_total", 300)
}

// SM-LIMIT-007, SM-LIMIT-011: the node's view adds up, says who waits, how many go before and until when a slot is
// held; a space's view counts the others only.
func TestSlotViews(t *testing.T) {
	f := newSlotFx(t)
	a := []string{f.run("spc_a", "worker"), f.run("spc_a", "worker"), f.run("spc_a", "worker"), f.run("spc_a", "worker")}
	f.refusedFor("spc_a")
	f.clk.Advance(time.Second)
	f.refusedFor("spc_b")
	view := func() (*NodeSlots, map[string]NodeSlotSpace) {
		t.Helper()
		s, err := f.svc.NodeSlots(f.ctx, "nod_1")
		must(t, err)
		rows := map[string]NodeSlotSpace{}
		for _, r := range s.Spaces {
			rows[r.SpaceID] = r
		}
		return s, rows
	}
	// B has no slot in use, so it goes before A although A asked first.
	s, rows := view()
	if s.Used != 4 || s.Free != 0 || s.Held != 0 || *rows["spc_a"].SpacesAhead != 1 || *rows["spc_b"].SpacesAhead != 0 || rows["spc_a"].InUse != 4 {
		t.Fatalf("waiting: %+v %+v", s, rows)
	}
	f.endRun(a[0])
	f.pass()
	s, rows = view()
	if s.Used != 3 || s.Held != 1 || s.Free != 0 || rows["spc_b"].HoldUntil == nil || *rows["spc_b"].SpacesAhead != 0 || *rows["spc_a"].SpacesAhead != 1 {
		t.Fatalf("held: %+v %+v", s, rows)
	}
	eff, err := f.svc.Effective(f.ctx, "spc_a")
	must(t, err)
	if x := eff.NodeSlots; x == nil || x.InUse != 3 || x.WaitingSince == nil || *x.SpacesAhead != 1 || x.HoldUntil != nil {
		t.Fatalf("space: %+v", x)
	}
	// A space with an unused reserved slot goes first, and its reservation beyond the free slots stays empty.
	n, err := f.s.R().GetNode(f.ctx, "nod_1")
	must(t, err)
	if _, err := f.svc.SetReservation(f.ctx, admin, "nod_1", "spc_c", n.Version, 2); err != nil {
		t.Fatal(err)
	}
	f.endRun(a[1])
	f.pass()
	s, rows = view()
	if s.Held != 1 || s.Reserved != 1 || s.Free != 0 || s.ReservedTotal != 2 || rows["spc_c"].ReservedSlots != 2 {
		t.Fatalf("reserved: %+v %+v", s, rows)
	}
	// A node without a capacity shares nothing.
	f.exec(`UPDATE nodes SET capacity = 0`)
	s, rows = view()
	if s.Capacity != 0 || s.Free != 0 || rows["spc_a"].WaitingSince != nil {
		t.Fatalf("uncapped: %+v %+v", s, rows)
	}
	eff, err = f.svc.Effective(f.ctx, "spc_a")
	must(t, err)
	if eff.NodeSlots != nil {
		t.Fatalf("uncapped space view: %+v", eff.NodeSlots)
	}
}

// A launch that uses the hold and leaves the request (control still waits) wakes the job: a second free slot is held at
// once, not at the minute pass.
func TestSlotUsedKeepsTheRequestAndWakes(t *testing.T) {
	f := newSlotFx(t)
	a := []string{f.run("spc_a", "worker"), f.run("spc_a", "worker"), f.run("spc_a", "worker"), f.run("spc_a", "worker")}
	f.refusedFor("spc_b")
	f.endRun(a[0])
	f.endRun(a[1])
	f.pass()
	f.places("-", "held control", "-")
	f.clk.Advance(time.Second)
	must(t, f.launch(admin, "spc_b"))
	f.places("-", "waits control", "-")
	if next, err := f.svc.NextSlots(f.ctx); err != nil || next.After(f.clk.Now()) {
		t.Fatalf("next pass at %v, now %v: %v", next, f.clk.Now(), err)
	}
	f.pass()
	f.places("-", "held control", "-")
}

// A request nothing came of ends after 24 hours, and control is told.
func TestSlotRequestExpires(t *testing.T) {
	f := newSlotFx(t)
	for range 4 {
		f.run("spc_a", "worker")
	}
	f.refusedFor("spc_b")
	f.clk.Advance(24*time.Hour - time.Minute)
	f.pass()
	f.places("-", "waits control", "-")
	f.clk.Advance(time.Minute)
	f.pass()
	f.places("-", "-", "-")
	f.tolds("spc_b: No worker slot came free for this space in 24 hours. Your place has ended. If you still have work, launch the worker again")
}

// A space that can't launch now is passed over and keeps its place, and a hold it can't use any more is taken back at
// once: that is no miss.
func TestSlotPassedOver(t *testing.T) {
	const live = `INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, desired, observed, launch_json, created_at,
		created_by, updated_at, limit_kind) VALUES ('run_ctl', 'spc_b', 'nod_1', 1, 'control', 'control', 'claude-code', 'ins_ctl', 'running', 'running', '{}',
		0, 't', 0, 'five_hour')`
	for name, c := range map[string]struct{ off, on []string }{
		"paused":     {[]string{`UPDATE spaces SET state = 'paused' WHERE id = 'spc_b'`}, []string{`UPDATE spaces SET state = 'active' WHERE id = 'spc_b'`}},
		"relocating": {[]string{`UPDATE spaces SET desired_node_id = 'nod_1' WHERE id = 'spc_b'`}, []string{`UPDATE spaces SET desired_node_id = NULL WHERE id = 'spc_b'`}},
		"no lease": {[]string{`UPDATE execution_leases SET state = 'revoked' WHERE space_id = 'spc_b'`},
			[]string{`UPDATE execution_leases SET state = 'active' WHERE space_id = 'spc_b'`}},
		"own limit": {[]string{`INSERT INTO space_limits (space_id, values_json, created_at, created_by, updated_at, updated_by)
			VALUES ('spc_b', '{"max_concurrent_runs":0}', 0, 't', 0, 't')`},
			[]string{`DELETE FROM space_limits`}},
		"control live at a usage limit": {[]string{live}, []string{`UPDATE runs SET limit_kind = '' WHERE id = 'run_ctl'`}},
		"control parked at a usage limit": {[]string{strings.Replace(live, "'running', 'running'", "'stopped', 'exited'", 1),
			`INSERT INTO limit_waits (id, space_id, run_id, run_kind, role, node_id, instance_id, harness, launch_json, resume_at, created_at, updated_at)
			VALUES ('lwt_ctl', 'spc_b', 'run_ctl', 'control', 'control', 'nod_1', 'ins_ctl', 'claude-code', '{}', 9000000000000000, 0, 0)`},
			[]string{`UPDATE limit_waits SET state = 'cancelled'`}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSlotFx(t)
			a := []string{f.run("spc_a", "worker"), f.run("spc_a", "worker"), f.run("spc_a", "worker"), f.run("spc_a", "worker")}
			f.refusedFor("spc_b")
			f.refusedFor("spc_a")
			f.endRun(a[0])
			f.pass()
			f.places("waits control", "held control", "-")
			f.exec(c.off...)
			f.svc.WakeSlots()
			f.pass()
			f.places("held control", "waits control", "-")
			f.exec(c.on...)
			f.endRun(a[1])
			f.pass()
			f.places("held control", "held control", "-")
			f.tolds("spc_b: "+heldText, "spc_a: "+heldText, "spc_b: "+heldText)
		})
	}
}

// A drain takes the holds of the node back and keeps the places; lifting it deals again. The end of a space ends its
// request without a word.
func TestSlotDrainAndArchive(t *testing.T) {
	f := newSlotFx(t)
	a := []string{f.run("spc_a", "worker"), f.run("spc_a", "worker"), f.run("spc_a", "worker"), f.run("spc_a", "worker")}
	f.refusedFor("spc_b")
	f.endRun(a[0])
	f.pass()
	_, err := f.fl.DrainNode(f.ctx, admin, "nod_1", fleet.DrainWait, "")
	must(t, err)
	f.pass()
	f.places("-", "waits control", "-")
	_, err = f.fl.LiftNodeDrain(f.ctx, admin, "nod_1")
	must(t, err)
	f.pass()
	f.places("-", "held control", "-")
	f.tolds("spc_b: "+heldText, "spc_b: "+heldText)
	f.exec(`UPDATE spaces SET state = 'archived' WHERE id = 'spc_b'`)
	f.svc.WakeSlots()
	f.pass()
	f.places("-", "-", "-")
	f.tolds()
}

// A capacity lowered below the live runs stops nothing, takes the hold back and keeps the place (SM-LIMIT-008).
func TestSlotCapacityLowered(t *testing.T) {
	f := newSlotFx(t)
	a := []string{f.run("spc_a", "worker"), f.run("spc_a", "worker"), f.run("spc_a", "worker"), f.run("spc_a", "worker")}
	f.refusedFor("spc_b")
	f.endRun(a[0])
	f.pass()
	two := int64(2)
	_, err := f.fl.SetNodeCapacity(f.ctx, admin, "nod_1", 1, &two)
	must(t, err)
	// The launch that comes before the job is refused and keeps the place, too.
	f.refusedFor("spc_b")
	f.places("-", "waits control", "-")
	f.pass()
	f.places("-", "waits control", "-")
	f.endRun(a[1])
	f.endRun(a[2])
	f.pass()
	f.starts("spc_b")
	if n := f.count(`SELECT count(*) FROM runs WHERE observed = 'running' AND desired = 'stopped'`); n != 0 || len(f.stopped) != 0 {
		t.Fatal("a run was stopped")
	}
}

// SM-LIMIT-007 (the rule): an unused reserved slot stays empty for its space and is its own at once.
func TestSlotReserved(t *testing.T) {
	f := newSlotFx(t)
	f.exec(`INSERT INTO node_slot_reservations (node_id, space_id, slots, created_at, created_by, updated_at, updated_by) VALUES ('nod_1', 'spc_b', 2, 0, 't', 0, 't')`)
	f.starts("spc_a")
	f.starts("spc_a")
	f.refusedFor("spc_a")
	f.pass()
	f.places("waits control", "-", "-")
	f.starts("spc_b")
	f.refusedFor("spc_a")
	f.starts("spc_b")
	// A paused space's reservation doesn't count.
	f.exec(`UPDATE spaces SET state = 'paused' WHERE id = 'spc_b'`, `UPDATE runs SET observed = 'exited' WHERE space_id = 'spc_b'`)
	f.starts("spc_a")
}

func (f *slotFx) reserve(space string, slots int64) error {
	f.t.Helper()
	n, err := f.s.R().GetNode(f.ctx, "nod_1")
	must(f.t, err)
	_, err = f.svc.SetReservation(f.ctx, admin, "nod_1", space, n.Version, slots)
	return err
}

// keptFrom is what a space's own view says other spaces' reservations keep from it.
func (f *slotFx) keptFrom(space string) string {
	f.t.Helper()
	eff, err := f.svc.Effective(f.ctx, space)
	must(f.t, err)
	return eff.NodeSlots.ReservedForOthers
}

// SM-LIMIT-007, SM-LIMIT-009: a space that waits behind reservations is told so, and a changed reservation wakes the job.
func TestSlotReservedForOthers(t *testing.T) {
	t.Run("all", func(t *testing.T) {
		f := newSlotFx(t)
		must(t, f.reserve("spc_a", 4))
		const want = "all of the node's slots are reserved for other spaces, so none is held for you until a reservation changes"
		if err := f.refusal("spc_b"); !strings.Contains(err.Error(), want) || f.keptFrom("spc_b") != "all" {
			t.Fatalf("refusal %v, view %q", err, f.keptFrom("spc_b"))
		}
		f.pass()
		f.places("-", "waits control", "-")
		// No time passes: without the wake the job would not look before its minute pass.
		must(t, f.reserve("spc_a", 0))
		f.pass()
		f.places("-", "held control", "-")
		if got := f.keptFrom("spc_b"); got != "" {
			t.Fatalf("with a hold: %q", got)
		}
	})
	t.Run("free", func(t *testing.T) {
		f := newSlotFx(t)
		f.run("spc_c", "worker")
		f.run("spc_c", "worker")
		must(t, f.reserve("spc_a", 2))
		const want = "the free slots are reserved for other spaces, and no space goes before you"
		if err := f.refusal("spc_b"); !strings.Contains(err.Error(), want) || f.keptFrom("spc_b") != "free" {
			t.Fatalf("refusal %v, view %q", err, f.keptFrom("spc_b"))
		}
		s, err := f.svc.NodeSlots(f.ctx, "nod_1")
		must(t, err)
		for _, r := range s.Spaces {
			if want := map[string]string{"spc_b": "free"}[r.SpaceID]; r.ReservedForOthers != want {
				t.Fatalf("%s: %q, want %q", r.SpaceID, r.ReservedForOthers, want)
			}
		}
	})
	// A slot left open is not reserved for others: a space passed over for a reason of its own (here, paused) waits for
	// nothing but its own state, even while another space's reservation keeps the other free slots.
	t.Run("paused", func(t *testing.T) {
		f := newSlotFx(t)
		runs := []string{f.run("spc_c", "worker"), f.run("spc_c", "worker"), f.run("spc_c", "worker"), f.run("spc_c", "worker")}
		f.refusedFor("spc_b")
		f.exec(`UPDATE spaces SET state = 'paused' WHERE id = 'spc_b'`)
		f.endRun(runs[0])
		f.endRun(runs[1])
		f.endRun(runs[2])
		must(t, f.reserve("spc_a", 2))
		if got := f.place("spc_b"); !strings.HasPrefix(got, "waits") {
			t.Fatalf("the paused space's place: %q, want it still waiting", got)
		}
		if got := f.keptFrom("spc_b"); got != "" {
			t.Fatalf("with a slot open, paused: %q, want none", got)
		}
		// Once the open slot is gone, the reserved ones are all there is: the free slots are reserved for others.
		f.endRun(runs[3])
		f.run("spc_c", "worker")
		f.run("spc_c", "worker")
		f.run("spc_c", "worker")
		if got := f.keptFrom("spc_b"); got != "free" {
			t.Fatalf("with nothing open: %q, want free", got)
		}
	})
}

// SM-LIMIT-007: a paused space's reservation keeps nothing but stays part of the sum, so that resuming it can't take the
// node's reservations above its capacity.
func TestSlotReservationSumCountsPaused(t *testing.T) {
	f := newSlotFx(t)
	must(t, f.reserve("spc_a", 4))
	f.exec(`UPDATE spaces SET state = 'paused' WHERE id = 'spc_a'`)
	if err := f.reserve("spc_c", 1); apperr.CodeOf(err) != apperr.CodeInvalid || !strings.Contains(err.Error(), "4 are reserved for other spaces") {
		t.Fatalf("beside a paused reservation: %v", err)
	}
	must(t, f.reserve("spc_a", 3))
	must(t, f.reserve("spc_c", 1))
}

// SM-LIMIT-011: a view asks once per space who fits, so its reads grow with the waiting spaces, not with their square.
func TestSlotViewReads(t *testing.T) {
	var mu sync.Mutex
	reads := 0
	f := newSlotFx(t, storetest.WithReadObserver(func(string) {
		mu.Lock()
		defer mu.Unlock()
		reads++
	}))
	waiting := 0
	view := func(more int) int {
		t.Helper()
		for range more {
			waiting++
			id := fmt.Sprintf("spc_w%02d", waiting)
			f.exec(fmt.Sprintf(`INSERT INTO spaces (id, slug, name, node_id, state, workdir, created_at, created_by, updated_at)
				VALUES ('%[1]s', '%[1]s', 'W', 'nod_1', 'active', '%[1]s', 0, 't', 0)`, id),
				fmt.Sprintf(`INSERT INTO execution_leases (space_id, node_id, generation, state, granted_at, renewed_at, expires_at)
					VALUES ('%s', 'nod_1', 1, 'active', 0, 0, %d)`, id, f.clk.Now().Add(time.Hour).UnixMicro()),
				fmt.Sprintf(`INSERT INTO node_slot_requests (space_id, id, since, control_asked) VALUES ('%s', 'nsr_%d', %d, 1)`,
					id, waiting, f.clk.Now().UnixMicro()+int64(waiting)))
		}
		mu.Lock()
		reads = 0
		mu.Unlock()
		s, err := f.svc.NodeSlots(f.ctx, "nod_1")
		must(t, err)
		if len(s.Spaces) != waiting || *s.Spaces[waiting-1].SpacesAhead != int64(waiting-1) {
			t.Fatalf("view of %d waiting spaces: %+v", waiting, s.Spaces)
		}
		mu.Lock()
		defer mu.Unlock()
		return reads
	}
	five, ten, fifteen := view(5), view(5), view(5)
	if fifteen-ten != ten-five {
		t.Fatalf("reads of a view with 5, 10 and 15 waiting spaces: %d, %d, %d", five, ten, fifteen)
	}
}

// The 24-hour budget is read only for the space about to get the slot; one over it is passed over. A launch the budget
// refuses gives the hold back and keeps the place.
func TestSlotBudget(t *testing.T) {
	f := newSlotFx(t)
	a := []string{f.run("spc_a", "worker"), f.run("spc_a", "worker"), f.run("spc_a", "worker"), f.run("spc_a", "worker")}
	f.refusedFor("spc_b")
	f.clk.Advance(time.Second)
	f.refusedFor("spc_c")
	f.clk.Advance(-time.Second)
	f.endRun(a[0])
	f.pass()
	f.places("-", "held control", "waits control")
	f.tolds("spc_b: " + heldText)
	over := func(space string) {
		_, err := f.svc.Set(f.ctx, admin, space, 0, Input{Values: map[string]int64{BudgetTokens: 10}})
		must(t, err)
		f.usage(f.runIn(space, "worker", "stopped", "exited"), space, 100, 0)
	}
	over("spc_b")
	err := f.ask("spc_b")
	if err == nil || fleet.IsNodeFull(err) || !strings.Contains(err.Error(), "over its budget") {
		t.Fatalf("over the budget: %v", err)
	}
	f.places("-", "waits control", "waits control")
	f.pass()
	f.places("-", "waits control", "held control")
	f.tolds("spc_c: " + heldText)
}

// A parked run refused for the node waits for the slot like control does, once per space: it gets the hold, control isn't
// told, and control's own place stays when both wait.
func TestSlotParkedRun(t *testing.T) {
	f := newSlotFx(t)
	a := []string{f.run("spc_a", "worker"), f.run("spc_a", "worker"), f.run("spc_a", "worker"), f.run("spc_a", "worker")}
	f.resumeDue()
	f.parked("lwt_1", "spc_b", "", "", 0)
	f.resumeDue()
	if s := f.waitState("lwt_1"); s != "waiting node_full" {
		t.Fatalf("wait %s", s)
	}
	f.places("-", "waits", "-")
	f.refusedFor("spc_b")
	f.places("-", "waits control", "-")
	f.endRun(a[0])
	f.pass()
	f.places("-", "held lwt_1 control", "-")
	f.tolds()
	f.resumeDue()
	if s := f.waitState("lwt_1"); s != "resumed" {
		t.Fatalf("wait %s", s)
	}
	f.places("-", "waits control", "-")
	f.endRun(a[1])
	f.pass()
	f.tolds("spc_b: " + heldText)

	// A run whose hold ran out asks again at its next retry; control hasn't asked, so it hears nothing.
	f.parked("lwt_2", "spc_c", "", "", 0)
	f.starts("spc_b")
	f.resumeDue()
	f.places("-", "-", "waits")
	f.exec(`UPDATE limit_waits SET last_error = 'node_full' WHERE id = 'lwt_2'`)
	f.endRun(a[2])
	f.pass()
	f.places("-", "-", "held lwt_2")
	f.clk.Advance(5 * time.Minute)
	f.pass()
	f.places("-", "-", "-")
	f.tolds()
	// Released: nobody of the space waits, the request ends silently.
	f.exec(`UPDATE nodes SET capacity = 1`)
	f.resumeDue()
	f.places("-", "-", "waits")
	f.exec(`UPDATE limit_waits SET state = 'released' WHERE id = 'lwt_2'`)
	f.svc.WakeSlots()
	f.pass()
	f.places("-", "-", "-")
	f.tolds()
}

// A hold whose parked run is refused for another reason passes at once to its own space's control, else to the next space.
func TestSlotHoldPassesOn(t *testing.T) {
	f := newSlotFx(t)
	a := []string{f.run("spc_a", "worker"), f.run("spc_a", "worker"), f.run("spc_a", "worker"), f.run("spc_a", "worker")}
	f.resumeDue()
	f.parked("lwt_1", "spc_b", "", "", 0)
	f.resumeDue()
	f.refusedFor("spc_b")
	f.refusedFor("spc_a")
	f.endRun(a[0])
	f.pass()
	f.places("waits control", "held lwt_1 control", "-")
	f.exec(`UPDATE limit_waits SET last_error = 'account_held', resume_at = resume_at + 3600000000 WHERE id = 'lwt_1'`)
	f.svc.WakeSlots()
	f.pass()
	f.places("waits control", "held control", "-")
	f.tolds("spc_b: " + heldText)
	// Without control waiting too, it goes on to the next space.
	f.exec(`UPDATE limit_waits SET last_error = 'node_full'`, `UPDATE node_slot_requests SET hold_wait_id = 'lwt_1', control_asked = 0 WHERE space_id = 'spc_b'`)
	f.exec(`UPDATE limit_waits SET last_error = 'account_held'`)
	f.svc.WakeSlots()
	f.pass()
	f.places("held control", "-", "-")
}

// SM-LIMIT-008: a run SpaceMan moves or restarts keeps its slot against others and its own space, for ten minutes and
// until its first refusal. It counts against its space's own limit, and its resume leaves the space's hold alone.
func TestSlotMoves(t *testing.T) {
	for _, cause := range []string{"switch_back", "account_failure", "planned_restart", "agent_restart", "switch", "fresh retry"} {
		t.Run(cause, func(t *testing.T) {
			f := newSlotFx(t)
			f.resumeDue()
			f.run("spc_a", "worker")
			f.run("spc_a", "worker")
			b := f.run("spc_b", "worker")
			switch cause {
			case "switch":
				f.parked("lwt_m", "spc_b", "", "", time.Minute)
				f.exec(`UPDATE limit_waits SET switch_to_account_id = 'acc_2'`)
			case "fresh retry":
				f.parked("lwt_m", "spc_b", "", "", time.Minute)
				f.exec(`UPDATE limit_waits SET fresh_retry = 1`)
			default:
				f.parked("lwt_m", "spc_b", cause, "", time.Minute)
			}
			f.refusedFor("spc_c")
			f.refusedFor("spc_b")
			f.pass()
			f.places("-", "waits control", "waits control")
			// A second slot comes free: it is C's, which has none. The move's stays its own.
			f.endRun(b)
			f.pass()
			f.places("-", "waits control", "held control")
			f.starts("spc_c")
			if cause == "switch" {
				return // the resume needs an account; what the claim is about is covered above
			}
			f.clk.Advance(time.Minute)
			f.resumeDue()
			if s := f.waitState("lwt_m"); s != "resumed" {
				t.Fatalf("the move: %s", s)
			}
			f.places("-", "waits control", "-")
		})
	}
	t.Run("own limit", func(t *testing.T) {
		f := newSlotFx(t)
		_, err := f.svc.Set(f.ctx, admin, "spc_b", 0, Input{Values: map[string]int64{ConcurrentRuns: 2}})
		must(t, err)
		f.resumeDue()
		f.run("spc_b", "worker")
		f.parked("lwt_m", "spc_b", "agent_restart", "", time.Minute)
		if err := f.ask("spc_b"); fleet.IsNodeFull(err) || apperr.CodeOf(err) != apperr.CodeRateLimited || !strings.Contains(err.Error(), "1 that SpaceMan is restarting") ||
			!strings.Contains(err.Error(), "SpaceMan is restarting a run, which keeps its place in the limit; start more when a run ends") {
			t.Fatalf("launch beside a move at the limit: %v", err)
		}
		f.clk.Advance(time.Minute)
		f.resumeDue()
		if s := f.waitState("lwt_m"); s != "resumed" {
			t.Fatalf("the move's own resume: %s", s)
		}
	})
	t.Run("hold untouched", func(t *testing.T) {
		f := newSlotFx(t)
		f.resumeDue()
		a := []string{f.run("spc_a", "worker"), f.run("spc_a", "worker"), f.run("spc_a", "worker")}
		f.parked("lwt_m", "spc_b", "agent_restart", "", time.Minute)
		f.refusedFor("spc_b")
		f.endRun(a[0])
		f.pass()
		f.places("-", "held control", "-")
		f.clk.Advance(time.Minute)
		f.resumeDue()
		if s := f.waitState("lwt_m"); s != "resumed" {
			t.Fatalf("the move: %s", s)
		}
		f.places("-", "held control", "-")
		f.starts("spc_b")
	})
	t.Run("ten minutes", func(t *testing.T) {
		f := newSlotFx(t)
		f.run("spc_a", "worker")
		f.run("spc_a", "worker")
		f.run("spc_a", "worker")
		f.parked("lwt_m", "spc_b", "agent_restart", "", time.Hour)
		f.refusedFor("spc_c")
		f.pass()
		f.clk.Advance(10*time.Minute - time.Second)
		f.pass()
		f.places("-", "-", "waits control")
		// The job is due when the claim ends, not only at its next pass.
		if at, err := f.svc.NextSlots(f.ctx); err != nil || at.Sub(f.clk.Now()) != time.Second {
			t.Fatalf("next %v (%v)", at, err)
		}
		f.clk.Advance(time.Second)
		f.pass()
		f.places("-", "-", "held control")
	})
	t.Run("a control wait and a refused move claim nothing", func(t *testing.T) {
		f := newSlotFx(t)
		f.run("spc_a", "worker")
		f.run("spc_a", "worker")
		f.run("spc_a", "worker")
		f.parked("lwt_m", "spc_b", "agent_restart", "account_held", time.Hour)
		f.parked("lwt_c", "spc_a", "agent_restart", "", time.Hour)
		f.exec(`UPDATE limit_waits SET run_kind = 'control' WHERE id = 'lwt_c'`)
		f.starts("spc_c")
	})
	t.Run("after a drain", func(t *testing.T) {
		f := newSlotFx(t)
		f.resumeDue()
		f.run("spc_a", "worker")
		f.run("spc_a", "worker")
		f.run("spc_a", "worker")
		f.parked("lwt_m", "spc_b", "agent_restart", "", 0)
		_, err := f.fl.DrainNode(f.ctx, admin, "nod_1", fleet.DrainWait, "")
		must(t, err)
		f.resumeDue()
		if s := f.waitState("lwt_m"); s != "waiting node_draining" {
			t.Fatalf("wait %s", s)
		}
		f.clk.Advance(time.Hour)
		_, err = f.fl.LiftNodeDrain(f.ctx, admin, "nod_1")
		must(t, err)
		f.refusedFor("spc_c")
		f.resumeDue()
		if s := f.waitState("lwt_m"); s != "resumed" {
			t.Fatalf("the move after the lift: %s", s)
		}
	})
}

// SM-LIMIT-010: places and holds outlive central. A hold open at the start has its full five minutes again.
func TestSlotsAfterRestart(t *testing.T) {
	f := newSlotFx(t)
	a := []string{f.run("spc_a", "worker"), f.run("spc_a", "worker"), f.run("spc_a", "worker"), f.run("spc_a", "worker")}
	f.refusedFor("spc_b")
	f.refusedFor("spc_a")
	f.endRun(a[0])
	f.pass()
	f.clk.Advance(time.Hour) // central was down
	f.svc.slots.renewed, f.svc.slots.last = false, time.Time{}
	f.pass()
	f.places("waits control", "held control", "-")
	f.clk.Advance(4 * time.Minute)
	f.starts("spc_b")
	f.places("waits control", "-", "-")
	f.tolds("spc_b: " + heldText)
}

// SM-LIMIT-010: twenty launches at once for one free slot start one run, and every space keeps one place.
func TestSlotConcurrentLaunches(t *testing.T) {
	f := newSlotFx(t)
	for range 3 {
		f.run("spc_a", "worker")
	}
	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for i := range 20 {
		wg.Go(func() { errs <- f.ask([]string{"spc_a", "spc_b", "spc_c"}[i%3]) })
	}
	wg.Wait()
	close(errs)
	started := 0
	for err := range errs {
		if err == nil {
			started++
		} else if !fleet.IsNodeFull(err) {
			t.Error(errors.Unwrap(err), err)
		}
	}
	if live := f.count(`SELECT count(*) FROM runs WHERE observed <> 'exited'`); started != 1 || live != 4 {
		t.Fatalf("%d started, %d live", started, live)
	}
	if n := f.count(`SELECT count(*) FROM node_slot_requests`); n != 3 {
		t.Fatalf("%d requests", n)
	}
}
