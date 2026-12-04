package app_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	hns "github.com/aurimasniekis/go-spaceman/internal/harness"
	"github.com/aurimasniekis/go-spaceman/internal/limits"
	"github.com/aurimasniekis/go-spaceman/internal/queue"
)

// ADR-0120: a worker that handed its task back and sits idle is stopped through StopRun after
// worker_stop_after_handback_minutes, and control keeps running.
func TestWorkerAutoStopEndToEnd(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	e := newFleetEnv(t)
	e.enroll()
	e.startAgent()
	ctx := context.Background()
	admin := audit.Actor{Type: audit.ActorUser, ID: "usr_admin"}
	nodes, _ := e.c.Fleet.ListNodes(ctx)
	eventually(t, "node connected", func() bool { n, _ := e.c.Fleet.GetNode(ctx, nodes[0].ID); return n.Connected })
	sp, err := e.c.Fleet.CreateSpace(ctx, admin, fleet.CreateSpaceInput{Slug: "autostop", Name: "Autostop", NodeID: nodes[0].ID})
	if err != nil {
		t.Fatal(err)
	}
	bindStubAccounts(t, e.c, sp.ID)
	eventually(t, "lease granted", func() bool { s, _ := e.c.Fleet.GetSpace(ctx, sp.ID); return s.Lease != nil && s.Lease.Valid })
	repo := filepath.Join(e.agentDir, "spaces", sp.Workdir, "repos", "api")
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"commit", "-q", "--allow-empty", "-m", "init"}} {
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.test", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.test")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git: %v %s", err, out)
		}
	}
	ctrl, err := e.c.Fleet.LaunchRun(ctx, admin, sp.ID, fleet.LaunchInput{Kind: "control", Role: "control", Harness: hns.KindClaude})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "control running", func() bool { return e.run1(ctrl.ID).Observed == "running" })
	task, _, err := e.c.Queue.Create(ctx, admin, sp.ID, queue.CreateInput{Title: "Finished task", Status: queue.Ready})
	if err != nil {
		t.Fatal(err)
	}
	res := e.bridgeCall(ctrl.ID, e.runToken(ctrl.ID), "spaceman_worker_launch", map[string]any{"task_id": task.ID, "role": "implementor", "repo": "repos/api"})
	if !res.OK {
		t.Fatalf("launch: %+v", res)
	}
	var out struct {
		RunID string `json:"run_id"`
	}
	_ = json.Unmarshal(res.Result, &out)
	eventually(t, "worker running", func() bool { return e.run1(out.RunID).Observed == "running" })
	term := e.run1(out.RunID).TerminalID
	e.run.SetStatus(term, "idle")
	eventually(t, "worker idle", func() bool { return e.run1(out.RunID).Status == "idle" })

	wt := e.runToken(out.RunID)
	if res := e.bridgeCall(out.RunID, wt, "spaceman_task_set_status", map[string]any{"task_id": task.ID, "status": "review", "result": "Done."}); !res.OK {
		t.Fatalf("hand back: %+v", res)
	}
	e.run.SetStatus(term, "working")
	eventually(t, "worker working", func() bool { return e.run1(out.RunID).Status == "working" })
	e.run.SetStatus(term, "idle")
	eventually(t, "worker idle", func() bool { r := e.run1(out.RunID); return r.Status == "idle" && r.Turn > 0 })

	e.c.Supervisor.IdleUnit = 150 * time.Millisecond
	if _, err := e.c.Limits.Set(ctx, admin, sp.ID, 0, limits.Input{Values: map[string]int64{limits.ControlWatchdog: 0, limits.WorkerIdleWatchdog: 0, limits.WorkerStopAfterHandback: 1}}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "finished worker stopped", func() bool {
		e.c.Watchdog.Pass(ctx)
		r := e.run1(out.RunID)
		return r.Desired == "stopped"
	})
	eventually(t, "worker exited", func() bool { return e.run1(out.RunID).Observed == "exited" })
	// The stop is audited as the auto-stop actor, in mode interrupt, with its reason.
	var actor, details string
	if err := e.c.Store.ReadDB().QueryRowContext(ctx, `SELECT actor_id, details_json FROM audit_events WHERE action = 'run.stop_requested' AND outcome = ? AND target_id = ? AND actor_type = 'system'`,
		audit.OutcomeSuccess, out.RunID).Scan(&actor, &details); err != nil {
		t.Fatalf("no auto-stop audit event: %v", err)
	}
	var d map[string]any
	_ = json.Unmarshal([]byte(details), &d)
	if actor != "worker-autostop" || d["mode"] != "interrupt" || d["reason"] != "auto-stop: task handed back" {
		t.Fatalf("stop audited as %q %v", actor, d)
	}
	// Control got the one notice naming the run.
	eventually(t, "control told", func() bool {
		l, _ := e.c.Messages.List(ctx, sp.ID, 100)
		for _, m := range l {
			if m.ToKind == "control" && m.FromKind == "system" && strings.HasPrefix(m.Subject, "Stopped 1 finished worker run") && strings.Contains(m.Body, out.RunID) {
				return true
			}
		}
		return false
	})
	// Control stays: only the finished worker was stopped.
	if r := e.run1(ctrl.ID); r.Desired != "running" {
		t.Fatalf("control desired %s", r.Desired)
	}
}
