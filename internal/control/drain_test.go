package control

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/human"
	"github.com/aurimasniekis/go-spaceman/internal/limits"
)

// ADR-0127: a control that doesn't answer on a draining node is raised to people but not stopped for a restart, which
// the drain would refuse.
func TestWatchdogKeepsControlWhileNodeDrains(t *testing.T) {
	e := newRenamedControlEnv(t, "done")
	e.exec(`UPDATE runs SET observed = 'running' WHERE id = 'run_ctl'`)
	e.sv.Limit = func(_ context.Context, _, key string) int64 {
		if key == limits.ControlWatchdogRestart {
			return 1
		}
		return 0
	}
	if _, err := e.sv.fl.DrainNode(e.ctx, audit.System, "nod_1", "wait", ""); err != nil {
		t.Fatal(err)
	}
	w := NewWatchdog(e.sv)
	r := &fleet.Run{ID: "run_ctl", SpaceID: "spc_a", NodeID: "nod_1"}
	ep := &episode{first: e.clk.Now(), nudges: 3}
	w.raise(e.ctx, "spc_a", r, ep, Backlog{Messages: 1}, time.Hour)
	var desired string
	if err := e.s.ReadDB().QueryRowContext(e.ctx, `SELECT desired FROM runs WHERE id = 'run_ctl'`).Scan(&desired); err != nil {
		t.Fatal(err)
	}
	if desired != "running" || ep.restarted || w.takeRestart("run_ctl") {
		t.Fatalf("control stopped on a draining node: desired %q, restarted %v", desired, ep.restarted)
	}
	l, err := e.human.List(e.ctx, "spc_a", human.ListFilter{})
	if err != nil || len(l) != 1 || !strings.Contains(l[0].Body, "being drained") {
		t.Fatalf("people: %d actions, %v", len(l), err)
	}
}

// ADR-0127: while a person drains the node, neither the supervisor's restart nor the autostart starts control, and nobody
// is asked to look. Waiting work starts it once the drain is lifted.
func TestControlHeldWhileNodeDrains(t *testing.T) {
	e := newRenamedControlEnv(t, "done")
	if _, err := e.sv.fl.DrainNode(e.ctx, audit.System, "nod_1", "wait", ""); err != nil {
		t.Fatal(err)
	}
	e.sv.OnRunEnded("run_ctl")
	e.sv.Limit = func(context.Context, string, string) int64 { return 1 }
	e.sv.ControlWanted(e.ctx, "spc_a")
	if got := e.relaunched(); got != "" {
		t.Fatalf("control started as %q on a draining node", got)
	}
	if l, err := e.human.List(e.ctx, "spc_a", human.ListFilter{}); err != nil || len(l) != 0 {
		t.Fatalf("people were asked to look at a held start: %d actions, %v", len(l), err)
	}
	if _, err := e.sv.fl.LiftNodeDrain(e.ctx, audit.System, "nod_1"); err != nil {
		t.Fatal(err)
	}
	e.sv.ControlWanted(e.ctx, "spc_a")
	if got := e.relaunched(); got != "lead" {
		t.Fatalf("control started as %q after the drain, want lead", got)
	}
}
