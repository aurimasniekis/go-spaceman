package control

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/human"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
)

// ctlRun is an ended control run of newContinueEnv.
type ctlRun struct {
	id, by, prompt, session, manifest string
	turn, worked                      int
	observed, reason                  string
	age, lived                        time.Duration
}

const (
	bySupervisor  = "system:control-supervisor"
	resumedSesCtl = `{"session":{"requested":"ses_ctl","resumed":true}}`
)

// newContinueEnv has a space whose instance's control runs are the given ones, oldest first; the last is still wanted.
func newContinueEnv(t *testing.T, runs ...ctlRun) *peopleEnv {
	t.Helper()
	e := newPeopleEnv(t)
	e.perSpace.Store(100)
	e.sv.Async = false
	e.exec(`DELETE FROM usage_limits`)
	e.exec(`INSERT INTO execution_leases (space_id, node_id, generation, state, granted_at, renewed_at, expires_at) VALUES
		('spc_a', 'nod_1', 1, 'active', 0, 0, ?)`, e.clk.Now().Add(1000*time.Hour).UnixMicro())
	instance := ids.New(ids.Instance)
	for i, r := range runs {
		desired := "stopped"
		if i == len(runs)-1 {
			desired = "running"
		}
		if r.age == 0 {
			r.age = time.Hour
		}
		if r.manifest == "" {
			r.manifest = "{}"
		}
		if r.observed == "" {
			r.observed = "exited"
		}
		launch, _ := json.Marshal(fleet.LaunchSpec{Prompt: r.prompt})
		created := e.clk.Now().Add(-r.age)
		e.exec(`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, session_id, turn, worked, desired, observed, end_reason,
			launch_json, manifest_json, created_at, created_by, updated_at, observed_at, ended_at) VALUES
			(?, 'spc_a', 'nod_1', 1, 'control', 'control', 'claude-code', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, 0, ?)`,
			r.id, instance, r.session, r.turn, r.worked, desired, r.observed, r.reason, string(launch), r.manifest, created.UnixMicro(), r.by,
			created.Add(r.lived).UnixMicro())
	}
	return e
}

func (e *peopleEnv) latestControl() *fleet.Run {
	e.t.Helper()
	r, err := e.sv.fl.LatestControlRun(e.ctx, "spc_a")
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

// The supervisor's restart, the watchdog's and auto-start continue the conversation of a control that worked, also in its
// first turn; a resume that failed is followed by one fresh start, and an end that says nothing about the conversation
// by another resume (ADR-0056 amendment).
func TestControlContinuesConversation(t *testing.T) {
	first := ctlRun{id: "run_0", by: "user:usr_op", prompt: "be control", session: "ses_ctl", worked: 1, age: 3 * time.Hour, lived: time.Hour, reason: "exited"}
	resume := func(by string, worked int, observed, reason string) []ctlRun {
		return []ctlRun{first, {id: "run_1", by: by, prompt: "note", session: "ses_ctl", manifest: resumedSesCtl, worked: worked, observed: observed, reason: reason,
			age: 20 * time.Minute, lived: 10 * time.Minute}}
	}
	fresh := func(r ctlRun) []ctlRun { r.id = "run_1"; return []ctlRun{r} }
	long := resume(bySupervisor, 1, "exited", "exited")
	long[1].age, long[1].lived = 90*time.Minute, 80*time.Minute
	const (
		cont  = "continued"
		retry = "fresh retry"
		start = "fresh"
	)
	cases := []struct {
		name string
		runs []ctlRun
		want string
		// watchdog is what the watchdog's restart does when it isn't the same.
		watchdog string
	}{
		{"first turn, worked", fresh(first), cont, ""},
		{"finished a turn", fresh(ctlRun{by: "user:usr_op", prompt: "be control", session: "ses_ctl", turn: 2, reason: "exited"}), cont, ""},
		{"never worked", fresh(ctlRun{by: "user:usr_op", prompt: "be control", session: "ses_ctl", reason: "exited"}), start, ""},
		{"never worked, lost", fresh(ctlRun{by: "user:usr_op", prompt: "be control", session: "ses_ctl", observed: "lost", reason: "holder_lost"}), start, ""},
		{"supervisor's resume never worked", resume(bySupervisor, 0, "exited", "exited"), retry, ""},
		{"supervisor's resume failed", resume(bySupervisor, 0, "failed", ""), retry, ""},
		{"supervisor's resume, ended by a signal", resume(bySupervisor, 0, "exited", "signaled"), retry, ""},
		{"auto-start's resume never worked", resume("system:control-autostart", 0, "exited", "exited"), retry, ""},
		{"auto-start's resume worked", resume("system:control-autostart", 1, "exited", "exited"), cont, ""},
		{"supervisor's resume worked, died in the window", resume(bySupervisor, 1, "exited", "exited"), retry, ""},
		{"supervisor's resume worked, lived longer", long, cont, ""},
		// Reasons that say nothing about the conversation. The watchdog causes the end it sees, so they don't count there.
		{"resume cut off, holder lost", resume(bySupervisor, 0, "lost", "holder_lost"), cont, retry},
		{"resume cut off, node lost", resume(bySupervisor, 0, "lost", fleet.EndStaleLeaseLost), cont, retry},
		{"resume cut off, agent restart", resume(bySupervisor, 0, "exited", fleet.EndStoppedByRestart), cont, retry},
		{"resume cut off, killed", resume(bySupervisor, 0, "exited", "killed"), cont, retry},
		{"resume cut off, planned restart", resume(bySupervisor, 0, "exited", fleet.EndPlannedRestart), cont, retry},
		{"resume never sent", resume(bySupervisor, 0, "failed", "account_unavailable"), cont, retry},
		{"resume worked, holder lost", resume(bySupervisor, 1, "lost", "holder_lost"), cont, retry},
		{"resume worked, agent restart", resume(bySupervisor, 1, "exited", fleet.EndStoppedByRestart), cont, retry},
	}
	for _, c := range cases {
		for _, how := range []string{"supervisor", "watchdog", "autostart"} {
			t.Run(c.name+"/"+how, func(t *testing.T) {
				t.Parallel()
				e := newContinueEnv(t, c.runs...)
				want := c.want
				switch how {
				case "supervisor":
					e.sv.OnRunEnded("run_1")
				case "watchdog":
					e.exec(`UPDATE runs SET desired = 'stopped' WHERE id = 'run_1'`)
					e.sv.Watchdog = NewWatchdog(e.sv)
					e.sv.Watchdog.restarts["run_1"] = true
					if c.watchdog != "" {
						want = c.watchdog
					}
					e.sv.OnRunEnded("run_1")
				case "autostart":
					e.exec(`UPDATE runs SET desired = 'stopped' WHERE id = 'run_1'`)
					e.sv.Limit = func(context.Context, string, string) int64 { return 1 }
					e.sv.ControlWanted(e.ctx, "spc_a")
				}
				r := e.latestControl()
				if r.ID == "run_1" {
					t.Fatal("control was not started again")
				}
				p := r.Launch.Prompt
				if want == cont {
					if r.SessionID != "ses_ctl" || r.ResumedSession() != "ses_ctl" || strings.Contains(p, "new one") {
						t.Fatalf("session %q, prompt %q; want the conversation resumed", r.SessionID, p)
					}
					if how != "autostart" && (!strings.Contains(p, continuedNote) || strings.Contains(p, "be control")) {
						t.Fatalf("prompt %q", p)
					}
					return
				}
				if r.SessionID != "" || r.ResumedSession() != "" {
					t.Fatalf("resumed %q, want a new conversation", r.SessionID)
				}
				if got := strings.Contains(p, lostNote); got != (want == retry) {
					t.Fatalf("prompt %q; says the conversation is lost: %v", p, got)
				}
				if how == "autostart" {
					return
				}
				if !strings.HasPrefix(p, "be control\n\n") || want == start && !strings.Contains(p, newNote) {
					t.Fatalf("prompt %q", p)
				}
				n, err := e.sv.fl.CountRunsCreatedBy(e.ctx, "spc_a", "control", SupervisorActor, r.CreatedAt)
				if err != nil || (n == 0) != (want == retry) {
					t.Fatalf("%d counted restarts (%v); only a fresh retry isn't counted", n, err)
				}
			})
		}
	}
}

// With the restart budget spent, only the fresh retry of a failed resume still starts, once; its own crash, and a resume
// that was cut off, page people.
func TestControlFreshRetryOutsideBudget(t *testing.T) {
	failed := []ctlRun{
		{id: "run_0", by: "user:usr_op", prompt: "be control", session: "ses_ctl", worked: 1, age: 30 * time.Minute, lived: time.Minute, reason: "exited"},
		{id: "run_1", by: bySupervisor, prompt: "note", session: "ses_ctl", manifest: resumedSesCtl, age: 20 * time.Minute, lived: time.Second, reason: "exited"},
	}
	paged := func(e *peopleEnv) bool {
		l, err := e.human.List(e.ctx, "spc_a", human.ListFilter{})
		if err != nil {
			e.t.Fatal(err)
		}
		return len(l) == 1 && strings.Contains(l[0].Title, "Control keeps stopping")
	}
	t.Run("retry", func(t *testing.T) {
		e := newContinueEnv(t, failed...)
		e.sv.MaxRestarts = 1
		e.sv.OnRunEnded("run_1")
		r := e.latestControl()
		if r.ID == "run_1" || r.SessionID != "" || paged(e) {
			t.Fatalf("no fresh retry: %+v", r)
		}
		e.clk.Advance(time.Second)
		e.exec(`UPDATE runs SET observed = 'exited', end_reason = 'exited', worked = 1, session_id = 'ses_new' WHERE id = ?`, r.ID)
		e.sv.OnRunEnded(r.ID)
		if again := e.latestControl(); again.ID != r.ID || !paged(e) {
			t.Fatalf("restarted beyond the budget: %+v", again)
		}
	})
	t.Run("cut off", func(t *testing.T) {
		runs := append([]ctlRun(nil), failed...)
		runs[1].observed, runs[1].reason = "lost", "holder_lost"
		e := newContinueEnv(t, runs...)
		e.sv.MaxRestarts = 1
		e.sv.OnRunEnded("run_1")
		if r := e.latestControl(); r.ID != "run_1" || !paged(e) {
			t.Fatalf("restarted beyond the budget: %+v", r)
		}
	})
}

// A session is local to its node: after the space moved, control starts a new conversation and is told so.
func TestControlRestartOnAnotherNode(t *testing.T) {
	e := newContinueEnv(t, ctlRun{id: "run_1", by: "user:usr_op", prompt: "be control", session: "ses_ctl", worked: 1, reason: "exited"})
	e.exec(`INSERT INTO nodes (id, name, state, created_at, created_by, updated_at) VALUES ('nod_2', 'n2', 'active', 0, 't', 0)`)
	e.exec(`UPDATE spaces SET node_id = 'nod_2' WHERE id = 'spc_a'`)
	e.exec(`UPDATE execution_leases SET node_id = 'nod_2' WHERE space_id = 'spc_a'`)
	e.sv.OnRunEnded("run_1")
	if r := e.latestControl(); r.ID == "run_1" || r.SessionID != "" || !strings.HasPrefix(r.Launch.Prompt, "be control\n\n") || !strings.Contains(r.Launch.Prompt, lostNote) {
		t.Fatalf("restart %+v", r)
	}
}
