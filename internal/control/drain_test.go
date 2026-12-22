package control

import (
	"context"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/human"
)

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
