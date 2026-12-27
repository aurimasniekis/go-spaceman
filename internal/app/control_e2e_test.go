package app_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/config"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	hns "github.com/aurimasniekis/go-spaceman/internal/harness"
	"github.com/aurimasniekis/go-spaceman/internal/human"
	"github.com/aurimasniekis/go-spaceman/internal/inbox"
	"github.com/aurimasniekis/go-spaceman/internal/limits"
	"github.com/aurimasniekis/go-spaceman/internal/queue"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// SM-CTRL-001/003, SM-REPO-002: control starts a worker for an eligible task through its tools; the worker runs in its
// own git worktree, is assigned to the task, and reports review; workers cannot launch runs; control cannot be
// stopped by control.
func TestControlLaunchesWorkersInWorktrees(t *testing.T) {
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
	sp, err := e.c.Fleet.CreateSpace(ctx, admin, fleet.CreateSpaceInput{Slug: "ctl", Name: "Ctl", NodeID: nodes[0].ID})
	if err != nil {
		t.Fatal(err)
	}
	bindStubAccounts(t, e.c, sp.ID)
	eventually(t, "lease granted", func() bool { s, _ := e.c.Fleet.GetSpace(ctx, sp.ID); return s.Lease != nil && s.Lease.Valid })
	// A repository in the space folder on the node.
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
	ct := e.runToken(ctrl.ID)
	task, _, err := e.c.Queue.Create(ctx, admin, sp.ID, queue.CreateInput{Title: "Add rate limiting", Objective: "429 after 100 req/min", Status: queue.Ready})
	if err != nil {
		t.Fatal(err)
	}
	blocked, _, _ := e.c.Queue.Create(ctx, admin, sp.ID, queue.CreateInput{Title: "Blocked one", Status: queue.Ready})
	if _, err := e.c.Queue.AddBlocker(ctx, admin, sp.ID, blocked.ID, "external", "", "waiting for the vendor"); err != nil {
		t.Fatal(err)
	}
	if res := e.bridgeCall(ctrl.ID, ct, "spaceman_worker_launch", map[string]any{"task_id": blocked.ID, "role": "implementor"}); res.OK || res.Code != "precondition_failed" {
		t.Fatalf("blocked task launched: %+v", res)
	}

	// Another space of the node waits for a worker slot: the launch says that this space's place is not kept for more work.
	waiting, err := e.c.Fleet.CreateSpace(ctx, admin, fleet.CreateSpaceInput{Slug: "waiting", Name: "Waiting", NodeID: sp.NodeID})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.c.Store.W().Tx(ctx, func(tx *store.Tx) error {
		return tx.Q.InsertNodeSlotRequest(ctx, db.InsertNodeSlotRequestParams{SpaceID: waiting.ID, ID: "nsr_test", Since: tx.NowMicros(), ControlAsked: 1})
	}); err != nil {
		t.Fatal(err)
	}
	res := e.bridgeCall(ctrl.ID, ct, "spaceman_worker_launch", map[string]any{"task_id": task.ID, "role": "implementor-backend", "repo": "repos/api", "prompt": "Keep it small."})
	if !res.OK {
		t.Fatalf("launch: %+v", res)
	}
	var out struct {
		RunID      string `json:"run_id"`
		TaskID     string `json:"task_id"`
		Role       string `json:"role"`
		TaskStatus string `json:"task_status"`
		Workspace  string `json:"workspace"`
		Note       string `json:"note"`
	}
	_ = json.Unmarshal(res.Result, &out)
	if !strings.HasPrefix(out.Note, "Other spaces wait for a slot on this node.") {
		t.Fatalf("launch note: %s", res.Result)
	}
	// The acknowledgement names the run and the task and carries none of the task's text or the run's prompt.
	if out.TaskID != task.ID || out.Role != "implementor-backend" || out.TaskStatus != queue.Running || out.Workspace == "" ||
		strings.Contains(string(res.Result), "Add rate limiting") || strings.Contains(string(res.Result), "Keep it small.") {
		t.Fatalf("launch acknowledgement: %s", res.Result)
	}
	if started, err := e.c.Queue.Get(ctx, sp.ID, task.ID); err == nil {
		oldShape, _ := json.Marshal(map[string]any{"run_id": out.RunID, "task": started})
		t.Logf("worker_launch: acknowledgement %d bytes, full result %d bytes", len(res.Result), len(oldShape))
	}
	eventually(t, "worker running", func() bool { return e.run1(out.RunID).Observed == "running" })
	w := e.run1(out.RunID)
	if w.Kind != "worker" || w.Role != "implementor-backend" || !strings.Contains(w.Launch.Prompt, "Add rate limiting") || !strings.Contains(w.Launch.Prompt, "Keep it small.") {
		t.Fatalf("worker %+v", w)
	}
	got, _ := e.c.Queue.Get(ctx, sp.ID, task.ID)
	if got.Status != "running" || got.AssigneeRun != out.RunID || got.Workspace != "worktrees/spaceman-"+task.ID {
		t.Fatalf("task %+v", got)
	}
	// The worker's terminal runs in its own worktree on the task branch.
	var cwd string
	for _, s := range e.run.Specs {
		if s.Labels["spaceman.run"] == out.RunID {
			cwd = s.Cwd
		}
	}
	if !strings.HasSuffix(cwd, filepath.Join("worktrees", "spaceman-"+task.ID)) {
		t.Fatalf("worker cwd %q", cwd)
	}
	if b, err := exec.Command("git", "-C", cwd, "branch", "--show-current").Output(); err != nil || strings.TrimSpace(string(b)) != "spaceman/"+task.ID {
		t.Fatalf("worktree branch %q %v", b, err)
	}

	wt := e.runToken(out.RunID)
	if res := e.bridgeCall(out.RunID, wt, "spaceman_worker_launch", map[string]any{"task_id": task.ID, "role": "x"}); res.OK || res.Code != "forbidden" {
		t.Fatalf("worker launching: %+v", res)
	}
	if res := e.bridgeCall(out.RunID, wt, "spaceman_task_set_status", map[string]any{"task_id": task.ID, "status": "review", "result": "Done in branch."}); !res.OK {
		t.Fatalf("worker review: %+v", res)
	}
	if res := e.bridgeCall(ctrl.ID, ct, "spaceman_runs_list", nil); !res.OK || !strings.Contains(string(res.Result), task.ID) {
		t.Fatalf("runs list: %+v", res)
	}
	if res := e.bridgeCall(ctrl.ID, ct, "spaceman_worker_stop", map[string]any{"run_id": ctrl.ID}); res.OK || res.Code != "forbidden" {
		t.Fatalf("control stopping itself: %+v", res)
	}
	res = e.bridgeCall(ctrl.ID, ct, "spaceman_worker_stop", map[string]any{"run_id": out.RunID, "mode": "kill", "reason": "review done"})
	if !res.OK || !strings.Contains(string(res.Result), out.RunID) || strings.Contains(string(res.Result), "Keep it small.") {
		t.Fatalf("stop worker: %+v", res)
	}
	oldStop, _ := json.Marshal(e.run1(out.RunID))
	t.Logf("worker_stop: acknowledgement %d bytes, full run %d bytes", len(res.Result), len(oldStop))
	if res := e.bridgeCall(ctrl.ID, ct, "spaceman_runs_list", map[string]any{"limit": 1, "fields": []string{"nope"}}); res.OK || res.Code != "validation_failed" {
		t.Fatalf("runs_list with an unknown field: %+v", res)
	}
	eventually(t, "worker ended", func() bool { o := e.run1(out.RunID).Observed; return o == "exited" || o == "failed" })
}

// SM-CTRL-002: control is notified of actionable events, and an unexpectedly ended control run is restarted (resuming
// its session) within bounds; beyond them SpaceMan stops and raises an urgent human action.
func TestControlSupervisor(t *testing.T) {
	t.Parallel()
	e := newFleetEnv(t)
	e.enroll()
	e.startAgent()
	ctx := context.Background()
	admin := audit.Actor{Type: audit.ActorUser, ID: "usr_admin"}
	e.c.Supervisor.MaxRestarts = 2
	nodes, _ := e.c.Fleet.ListNodes(ctx)
	eventually(t, "node connected", func() bool { n, _ := e.c.Fleet.GetNode(ctx, nodes[0].ID); return n.Connected })
	sp, err := e.c.Fleet.CreateSpace(ctx, admin, fleet.CreateSpaceInput{Slug: "sup", Name: "Sup", NodeID: nodes[0].ID})
	if err != nil {
		t.Fatal(err)
	}
	bindStubAccounts(t, e.c, sp.ID)
	eventually(t, "lease granted", func() bool { s, _ := e.c.Fleet.GetSpace(ctx, sp.ID); return s.Lease != nil && s.Lease.Valid })
	ctrl, err := e.c.Fleet.LaunchRun(ctx, admin, sp.ID, fleet.LaunchInput{Kind: "control", Role: "control", Harness: hns.KindClaude})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "control running", func() bool { return e.run1(ctrl.ID).Observed == "running" })
	toControl := func(subject string) bool {
		l, _ := e.c.Messages.List(ctx, sp.ID, 100)
		for _, m := range l {
			if m.ToKind == "control" && m.FromKind == "system" && strings.Contains(m.Subject, subject) {
				return true
			}
		}
		return false
	}

	// Actionable events become notifications to control.
	if _, _, err := e.c.Inbox.Create(ctx, admin, sp.ID, inbox.CreateInput{SourceKind: "operator", SourceID: "usr_admin", Body: "Customers report slow refunds"}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "inbox notification", func() bool { return toControl("New inbox item: Customers report slow refunds") })
	task, _, _ := e.c.Queue.Create(ctx, admin, sp.ID, queue.CreateInput{Title: "Speed up refunds", Status: queue.Ready})
	eventually(t, "new-task notification", func() bool { return toControl("New task: Speed up refunds") })
	// An operator moving a backlog task to ready: control can start it now.
	later, _, _ := e.c.Queue.Create(ctx, admin, sp.ID, queue.CreateInput{Title: "Archive old refunds", Status: queue.Backlog})
	if _, err := e.c.Queue.SetStatus(ctx, admin, sp.ID, later.ID, later.Version, queue.StatusInput{Status: queue.Ready}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "ready notification", func() bool { return toControl("Task ready: Archive old refunds") })
	task, _ = e.c.Queue.SetStatus(ctx, admin, sp.ID, task.ID, task.Version, queue.StatusInput{Status: "running"})
	if _, err := e.c.Queue.SetStatus(ctx, admin, sp.ID, task.ID, task.Version, queue.StatusInput{Status: "review", Result: "PR #7"}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "review notification", func() bool { return toControl("Task review: Speed up refunds") })
	wrk, _ := e.c.Fleet.LaunchRun(ctx, admin, sp.ID, fleet.LaunchInput{Kind: "worker", Role: "implementor", Harness: hns.KindClaude})
	eventually(t, "worker running", func() bool { return e.run1(wrk.ID).Observed == "running" })
	e.run.Exit(e.run1(wrk.ID).TerminalID, 2, "crashed")
	eventually(t, "worker-ended notification", func() bool { return toControl("implementor run ended") })

	// Control crashes after a turn: it is restarted, resuming its session, until the budget is spent.
	current := ctrl.ID
	e.run.SetStatus(e.run1(current).TerminalID, "working")
	e.run.SetStatus(e.run1(current).TerminalID, "idle")
	eventually(t, "control finished a turn", func() bool { return e.run1(current).Turn == 1 })
	for i := 0; i < 2; i++ {
		e.run.Exit(e.run1(current).TerminalID, 1, "crashed")
		var next string
		eventually(t, "control restarted", func() bool {
			runs, _ := e.c.Fleet.ListRuns(ctx, sp.ID, 50)
			for _, r := range runs {
				if r.Kind == "control" && r.ID != current && r.Observed == "running" && r.CreatedBy == "system:control-supervisor" {
					next = r.ID
					return true
				}
			}
			return false
		})
		if n := e.run1(next); n.InstanceID != e.run1(current).InstanceID || (e.run1(current).SessionID != "" && n.SessionID != e.run1(current).SessionID) {
			t.Fatalf("restart did not resume: %+v", n)
		}
		current = next
		e.run.SetStatus(e.run1(current).TerminalID, "working")
		e.run.SetStatus(e.run1(current).TerminalID, "idle")
		eventually(t, "restarted control finished a turn", func() bool { return e.run1(current).Turn >= 1 })
	}
	e.run.Exit(e.run1(current).TerminalID, 1, "crashed")
	eventually(t, "attention raised", func() bool {
		l, _ := e.c.Human.List(ctx, sp.ID, human.ListFilter{Pending: true})
		return len(l) == 1 && l[0].Priority == "urgent" && strings.Contains(l[0].Title, "Control keeps stopping")
	})
	time.Sleep(500 * time.Millisecond)
	runs, _ := e.c.Fleet.ListRuns(ctx, sp.ID, 50)
	for _, r := range runs {
		if r.Kind == "control" && r.Observed == "running" {
			t.Fatalf("control restarted beyond its budget: %s", r.ID)
		}
	}
	// An operator's stop is not a failure: no restart.
	again, err := e.c.Fleet.LaunchRun(ctx, admin, sp.ID, fleet.LaunchInput{Kind: "control", Role: "control", Harness: hns.KindClaude})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "control running", func() bool { return e.run1(again.ID).Observed == "running" })
	if _, err := e.c.Fleet.StopRun(ctx, admin, again.ID, "kill", "done for today"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "control stopped", func() bool { o := e.run1(again.ID).Observed; return o == "exited" || o == "failed" })
	time.Sleep(500 * time.Millisecond)
	runs, _ = e.c.Fleet.ListRuns(ctx, sp.ID, 50)
	for _, r := range runs {
		if r.Kind == "control" && r.Observed == "running" {
			t.Fatalf("control restarted after an operator stop: %s", r.ID)
		}
	}
}

// SM-CTRL-002, ADR-0056: with no control run live, work waiting for control starts the space's control role; a control
// idle for its idle time is stopped (not restarted), and the next work starts it again, resuming its session; a busy
// control is never stopped; with auto-start off, nothing starts.
func TestControlAutostart(t *testing.T) {
	t.Parallel()
	e := newFleetEnv(t, func(c *config.Config) { c.Limits.ControlAutostart, c.Limits.ControlIdleStopMinutes = 1, 1 })
	e.enroll()
	e.startAgent()
	ctx := context.Background()
	admin := audit.Actor{Type: audit.ActorUser, ID: "usr_admin"}
	e.c.Supervisor.IdleUnit = 400 * time.Millisecond // "1 minute" of idle time
	nctx, stop := context.WithCancel(ctx)
	t.Cleanup(stop)
	go e.c.Notifier.Run(nctx) // the sweep starts control for waiting work
	nodes, _ := e.c.Fleet.ListNodes(ctx)
	eventually(t, "node connected", func() bool { n, _ := e.c.Fleet.GetNode(ctx, nodes[0].ID); return n.Connected })
	sp, err := e.c.Fleet.CreateSpace(ctx, admin, fleet.CreateSpaceInput{Slug: "auto", Name: "Auto", NodeID: nodes[0].ID, StarterRoles: true})
	if err != nil {
		t.Fatal(err)
	}
	bindStubAccounts(t, e.c, sp.ID)
	eventually(t, "lease granted", func() bool { s, _ := e.c.Fleet.GetSpace(ctx, sp.ID); return s.Lease != nil && s.Lease.Valid })
	controls := func() []*fleet.Run {
		runs, _ := e.c.Fleet.ListRuns(ctx, sp.ID, 50)
		var out []*fleet.Run
		for _, r := range runs {
			if r.Kind == "control" {
				out = append(out, r)
			}
		}
		return out
	}
	live := func() *fleet.Run {
		for _, r := range controls() {
			if r.Desired == "running" && r.Observed == "running" {
				return r
			}
		}
		return nil
	}

	// An inbox item and no control: the space's control role starts and is told about the item once idle.
	if _, _, err := e.c.Inbox.Create(ctx, admin, sp.ID, inbox.CreateInput{SourceKind: "operator", SourceID: "usr_admin", Body: "Refunds are slow"}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "control started for the inbox item", func() bool { return live() != nil })
	first := live()
	if first.Role != "control" || first.CreatedBy != "system:control-autostart" || !strings.Contains(first.Launch.Prompt, "SpaceMan started you") {
		t.Fatalf("started control %+v", first)
	}
	e.run.SetStatus(first.TerminalID, "idle")
	eventually(t, "control told about the item", func() bool {
		return slices.ContainsFunc(e.run.Inputs(first.TerminalID), func(s string) bool { return strings.Contains(s, "1 new message") })
	})
	// It works on it (a turn), then sits idle: stopped after its idle time, and not restarted.
	e.run.SetStatus(first.TerminalID, "working")
	e.run.SetStatus(first.TerminalID, "done")
	eventually(t, "idle control stopped", func() bool { r := e.run1(first.ID); return r.Desired == "stopped" && r.Observed == "exited" })
	time.Sleep(time.Second)
	if r := live(); r != nil {
		t.Fatalf("control restarted after its idle stop: %+v", r)
	}

	// New work: control starts again, resuming the first session; while it works it is not stopped.
	if _, _, err := e.c.Queue.Create(ctx, admin, sp.ID, queue.CreateInput{Title: "Speed up refunds", Status: queue.Ready}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "control started again", func() bool { return live() != nil })
	second := live()
	if second.InstanceID != first.InstanceID || second.SessionID != e.run1(first.ID).SessionID {
		t.Fatalf("restart did not resume: %+v (first %+v)", second, e.run1(first.ID))
	}
	e.run.SetStatus(second.TerminalID, "working")
	time.Sleep(1500 * time.Millisecond)
	if r := e.run1(second.ID); r.Desired != "running" || r.Observed != "running" {
		t.Fatalf("a working control was stopped: %+v", r)
	}

	// Turned off for the space: an operator stops control, and new work starts nothing.
	if _, err := e.c.Limits.Set(ctx, admin, sp.ID, 0, limits.Input{Values: map[string]int64{limits.ControlAutostart: 0}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.c.Fleet.StopRun(ctx, admin, second.ID, "kill", "done for today"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "control stopped", func() bool { return e.run1(second.ID).Observed == "exited" })
	if _, _, err := e.c.Inbox.Create(ctx, admin, sp.ID, inbox.CreateInput{SourceKind: "operator", SourceID: "usr_admin", Body: "Another one"}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	if r := live(); r != nil || len(controls()) != 2 {
		t.Fatalf("control started with auto-start off: %d control runs", len(controls()))
	}
}

// Unpausing a space with work waiting for control starts control at once (ADR-0056), not at the next slow sweep; it
// starts nothing when nothing waits or auto-start is off.
func TestControlAutostartOnUnpause(t *testing.T) {
	e := newFleetEnv(t, func(c *config.Config) { c.Limits.ControlAutostart, c.Limits.ControlIdleStopMinutes = 1, 60 })
	e.enroll()
	e.startAgent()
	ctx := context.Background()
	admin := audit.Actor{Type: audit.ActorUser, ID: "usr_admin"}
	nctx, stop := context.WithCancel(ctx)
	t.Cleanup(stop)
	go e.c.Notifier.Run(nctx)
	nodes, _ := e.c.Fleet.ListNodes(ctx)
	eventually(t, "node connected", func() bool { n, _ := e.c.Fleet.GetNode(ctx, nodes[0].ID); return n.Connected })
	sp, err := e.c.Fleet.CreateSpace(ctx, admin, fleet.CreateSpaceInput{Slug: "unpause", Name: "Unpause", NodeID: nodes[0].ID, StarterRoles: true})
	if err != nil {
		t.Fatal(err)
	}
	bindStubAccounts(t, e.c, sp.ID)
	eventually(t, "lease granted", func() bool { s, _ := e.c.Fleet.GetSpace(ctx, sp.ID); return s.Lease != nil && s.Lease.Valid })
	controls := func() int {
		runs, _ := e.c.Fleet.ListRuns(ctx, sp.ID, 50)
		n := 0
		for _, r := range runs {
			if r.Kind == "control" {
				n++
			}
		}
		return n
	}
	setState := func(state, mode string) {
		s, err := e.c.Fleet.GetSpace(ctx, sp.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.c.Fleet.SetSpaceState(ctx, admin, sp.ID, s.Version, state, mode); err != nil {
			t.Fatal(err)
		}
	}

	// Nothing waits: resuming starts nothing.
	setState("paused", fleet.PauseHold)
	setState("active", "")
	time.Sleep(500 * time.Millisecond)
	if n := controls(); n != 0 {
		t.Fatalf("%d control runs started with nothing waiting", n)
	}

	// An item arrives while paused: nothing starts until the resume, which starts control once.
	setState("paused", fleet.PauseHold)
	if _, _, err := e.c.Inbox.Create(ctx, admin, sp.ID, inbox.CreateInput{SourceKind: "operator", SourceID: "usr_admin", Body: "Waiting while paused"}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	if n := controls(); n != 0 {
		t.Fatalf("control started while paused: %d", n)
	}
	setState("active", "")
	eventually(t, "control started by the resume", func() bool { return controls() == 1 })
	time.Sleep(500 * time.Millisecond)
	if n := controls(); n != 1 {
		t.Fatalf("control started %d times", n)
	}

	// Auto-start off: stop control, queue work while paused, and the resume starts nothing.
	runs, _ := e.c.Fleet.ListRuns(ctx, sp.ID, 50)
	for _, r := range runs {
		if r.Kind == "control" && r.Desired == "running" {
			if _, err := e.c.Fleet.StopRun(ctx, admin, r.ID, "kill", "auto-start off case"); err != nil {
				t.Fatal(err)
			}
			eventually(t, "control stopped", func() bool { return e.run1(r.ID).Observed == "exited" })
		}
	}
	if _, err := e.c.Limits.Set(ctx, admin, sp.ID, 0, limits.Input{Values: map[string]int64{limits.ControlAutostart: 0}}); err != nil {
		t.Fatal(err)
	}
	setState("paused", fleet.PauseHold)
	if _, _, err := e.c.Inbox.Create(ctx, admin, sp.ID, inbox.CreateInput{SourceKind: "operator", SourceID: "usr_admin", Body: "Waiting, auto-start off"}); err != nil {
		t.Fatal(err)
	}
	setState("active", "")
	time.Sleep(time.Second)
	if n := controls(); n != 1 {
		t.Fatalf("control started on resume with auto-start off: %d control runs", n)
	}
}

// A restored space waits for its lease before control can start; the grant kicks the notifier, so control starts at
// once and not at the next slow sweep (sweepEvery is a minute).
func TestControlStartsOnLeaseGrant(t *testing.T) {
	e := newFleetEnv(t, func(c *config.Config) { c.Limits.ControlAutostart, c.Limits.ControlIdleStopMinutes = 1, 60 })
	e.enroll()
	e.startAgent()
	ctx := context.Background()
	admin := audit.Actor{Type: audit.ActorUser, ID: "usr_admin"}
	nctx, stop := context.WithCancel(ctx)
	t.Cleanup(stop)
	go e.c.Notifier.Run(nctx)
	nodes, _ := e.c.Fleet.ListNodes(ctx)
	eventually(t, "node connected", func() bool { n, _ := e.c.Fleet.GetNode(ctx, nodes[0].ID); return n.Connected })
	sp, err := e.c.Fleet.CreateSpace(ctx, admin, fleet.CreateSpaceInput{Slug: "leasekick", Name: "Lease kick", NodeID: nodes[0].ID, StarterRoles: true})
	if err != nil {
		t.Fatal(err)
	}
	bindStubAccounts(t, e.c, sp.ID)
	eventually(t, "lease granted", func() bool { s, _ := e.c.Fleet.GetSpace(ctx, sp.ID); return s.Lease != nil && s.Lease.Valid })
	setState := func(state, mode string) {
		s, err := e.c.Fleet.GetSpace(ctx, sp.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.c.Fleet.SetSpaceState(ctx, admin, sp.ID, s.Version, state, mode); err != nil {
			t.Fatal(err)
		}
	}
	setState("paused", fleet.PauseHold)
	if _, _, err := e.c.Inbox.Create(ctx, admin, sp.ID, inbox.CreateInput{SourceKind: "operator", SourceID: "usr_admin", Body: "Waiting for the restore"}); err != nil {
		t.Fatal(err)
	}
	setState("archived", "")
	// The node's lease sync (on connect) revokes the archived space's lease. Restoring while the node is away leaves the
	// space without a lease, so the restore's own kick finds nothing to start; only the grant can start control.
	e.stopAgent()
	e.startAgent()
	eventually(t, "lease revoked", func() bool { l, err := e.c.Store.R().GetLease(ctx, sp.ID); return err == nil && l.State == "revoked" })
	e.stopAgent()
	setState("active", "")
	time.Sleep(500 * time.Millisecond) // the restore's kick and any sweep run without a lease
	e.startAgent()
	start := time.Now()
	eventually(t, "control started", func() bool {
		runs, _ := e.c.Fleet.ListRuns(ctx, sp.ID, 50)
		for _, r := range runs {
			if r.Kind == "control" {
				return true
			}
		}
		return false
	})
	if d := time.Since(start); d > 30*time.Second {
		t.Fatalf("control took %s to start after the restore; it waited for the slow sweep", d)
	}
}
