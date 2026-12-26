package app_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// SM-CTRL-002, ADR-0056 amendment (simulated: a scripted node): a control that crashes in its first turn is resumed. When
// that resume fails, it starts once more in a new conversation although the restart budget is spent, and control is up.
func TestControlFirstTurnCrashResumesThenStartsFresh(t *testing.T) {
	t.Parallel()
	e := newFleetEnv(t)
	e.enroll()
	ctx := context.Background()
	e.c.Supervisor.MaxRestarts = 1
	n, sp := hvNode(t, e, "ctlresume", proto.MinorUsageLimit, false)
	ctrl, gen := launchGen(t, e, n, sp.ID, fleet.LaunchInput{Role: "ctl", Kind: "control", Harness: "claude-code", Prompt: "be control"})
	report := func(runID string, gen int64, state, status, reason, session string) {
		t.Helper()
		n.send(t, proto.TypeRunReport, proto.RunReport{RunID: runID, SpaceID: sp.ID, Generation: gen, State: state, Status: status, Reason: reason,
			SessionID: session, ObservedAt: time.Now().UTC()})
	}
	report(ctrl.ID, gen, proto.RunRunning, "working", "", "ses-ctl")
	report(ctrl.ID, gen, proto.RunExited, "working", "exited", "ses-ctl")
	cmd, p := n.launchFor(t, ctrl.InstanceID, ctrl.ID)
	if !p.Resume || p.SessionID != "ses-ctl" || !strings.Contains(p.Prompt, "previous conversation, continued") {
		t.Fatalf("restart after a crash in the first turn: %+v", p)
	}
	report(cmd.RunID, cmd.Generation, proto.RunExited, "", "exited", "")
	cmd2, p2 := n.launchFor(t, ctrl.InstanceID, ctrl.ID, cmd.RunID)
	if p2.Resume || p2.SessionID != "" || !strings.HasPrefix(p2.Prompt, "be control\n\n") || !strings.Contains(p2.Prompt, "could not be continued") {
		t.Fatalf("fresh retry %+v", p2)
	}
	report(cmd2.RunID, cmd2.Generation, proto.RunRunning, "working", "", "ses-new")
	eventually(t, "control is up", func() bool {
		r, err := e.c.Fleet.LatestControlRun(ctx, sp.ID)
		return err == nil && r.ID == cmd2.RunID && r.Observed == "running"
	})
}
