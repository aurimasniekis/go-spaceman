package control

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/messages"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

func blindRun(id, kind string) *fleet.Run {
	return &fleet.Run{ID: id, Kind: kind, Role: kind, Harness: "claude-code", Desired: "running", Observed: "running", Worked: true, StartedAt: tp(wdNow)}
}

// ADR-0133: a run that got its prompt but has had no status for 10 minutes is told about once to control and once to the
// operators, not at each pass. One that still starts or waits at a startup dialog, one that has a status, and an inquiry
// run are not.
func TestWatchdogTellsAboutBlindRunOnce(t *testing.T) {
	for _, kind := range []string{"control", "worker"} {
		t.Run(kind, func(t *testing.T) {
			e := newStartEnv(t, blindRun("run_b", kind))
			e.lim = map[string]int64{} // the checks with a limit are off; this one has none
			var people []string
			e.w.tellPeople = func(_ context.Context, _, dedup, _, body string) { people = append(people, dedup+" "+body) }
			e.pass(0)
			e.pass(9 * time.Minute)
			if len(e.sent) != 0 || len(people) != 0 {
				t.Fatalf("told after 9 minutes: %v %v", e.sent, people)
			}
			for range 5 {
				e.pass(5 * time.Minute)
			}
			if len(e.sent) != 1 || len(people) != 1 || e.dedups[0] == strings.Fields(people[0])[0] {
				t.Fatalf("control was told %v, people %v; want one each under different keys", e.dedups, people)
			}
			if !strings.Contains(e.sent[0], "run_b") || !strings.Contains(e.sent[0], "its conversation continues") {
				t.Fatalf("message %q", e.sent[0])
			}
		})
	}
	for name, edit := range map[string]func(*fleet.Run){
		"still starting":        func(r *fleet.Run) { r.Observed = "starting" },
		"no sign of its prompt": func(r *fleet.Run) { r.Worked = false },
		"startup dialog":        func(r *fleet.Run) { r.Worked, r.Status, r.StatusKind = false, "blocked", proto.StatusKindDialog },
		"has a status":          func(r *fleet.Run) { r.Status = "working" },
		"being stopped":         func(r *fleet.Run) { r.Desired = "stopped" },
		"inquiry":               func(r *fleet.Run) { r.Kind = proto.KindInquiry },
		"codex":                 func(r *fleet.Run) { r.Harness = "codex" },
	} {
		t.Run(name, func(t *testing.T) {
			r := blindRun("run_b", "worker")
			edit(r)
			e := newStartEnv(t, r)
			e.lim = map[string]int64{}
			e.w.tellPeople = func(_ context.Context, _, dedup, _, _ string) { t.Errorf("people told: %s", dedup) }
			for range 6 {
				e.pass(5 * time.Minute)
			}
			if len(e.sent) != 0 {
				t.Fatalf("control told: %v", e.sent)
			}
		})
	}
}

// A run that has a status in between starts over: only a lasting gap is told.
func TestWatchdogBlindClockRestarts(t *testing.T) {
	r := blindRun("run_b", "worker")
	e := newStartEnv(t, r)
	e.lim = map[string]int64{}
	e.w.tellPeople = func(context.Context, string, string, string, string) {}
	e.pass(0)
	e.pass(8 * time.Minute)
	r.Status = "done"
	e.pass(time.Minute)
	r.Status = ""
	e.pass(time.Minute)
	e.pass(8 * time.Minute)
	if len(e.sent) != 0 {
		t.Fatalf("told: %v", e.sent)
	}
	e.pass(2 * time.Minute)
	if len(e.sent) != 1 {
		t.Fatalf("told %d times", len(e.sent))
	}
}

// Central restarts: the stored messages keep it at one to control and one to the operators.
func TestWatchdogBlindRunOnceAcrossRestart(t *testing.T) {
	p := newPeopleEnv(t)
	p.sv.msgs = messages.New(p.s, p.aw, p.ch)
	for range 2 {
		w := NewWatchdog(p.sv)
		w.workers = newStartEnv(t, blindRun("run_b", "control")).w.workers
		w.checkBlind(p.ctx, "spc_a")
		p.clk.Advance(blindAfter * p.sv.IdleUnit)
		w.checkBlind(p.ctx, "spc_a")
	}
	for _, to := range []string{"control", "operators"} {
		var n int
		if err := p.s.ReadDB().QueryRowContext(p.ctx, `SELECT count(*) FROM messages WHERE space_id = 'spc_a' AND to_kind = ?`, to).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 1 {
			t.Errorf("%d messages to %s, want 1", n, to)
		}
	}
}
