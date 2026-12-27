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
		started, ended := created, created.Add(r.lived)
		if r.observed == "failed" || r.reason == "stopped before start" {
			started = ended // the report that ends a run whose program never ran sets both
		}
		e.exec(`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, session_id, turn, worked, desired, observed, end_reason,
			launch_json, manifest_json, created_at, created_by, updated_at, observed_at, started_at, ended_at) VALUES
			(?, 'spc_a', 'nod_1', 1, 'control', 'control', 'claude-code', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, 0, ?, ?)`,
			r.id, instance, r.session, r.turn, r.worked, desired, r.observed, r.reason, string(launch), r.manifest, created.UnixMicro(), r.by,
			started.UnixMicro(), ended.UnixMicro())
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
	// again puts another resume before the last one.
	again := func(runs []ctlRun, by string, turn, worked int, observed, reason string) []ctlRun {
		return []ctlRun{runs[0], {id: "run_0b", by: by, prompt: "note", session: "ses_ctl", manifest: resumedSesCtl, turn: turn, worked: worked, observed: observed,
			reason: reason, age: 2 * time.Hour, lived: 10 * time.Minute}, runs[1]}
	}
	const byAutostart, byPerson = "system:control-autostart", "user:usr_op"
	crashed := resume(bySupervisor, 1, "exited", "exited")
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
		{"supervisor's resume failed", resume(bySupervisor, 0, "failed", ""), cont, retry},
		{"supervisor's resume, ended by a signal", resume(bySupervisor, 0, "exited", "signaled"), retry, ""},
		{"auto-start's resume never worked", resume(byAutostart, 0, "exited", "exited"), retry, ""},
		{"auto-start's resume worked", resume(byAutostart, 1, "exited", "exited"), cont, ""},
		{"supervisor's resume worked", crashed, cont, ""}, // a crash or a polite stop: both end as exited
		// The bound: two resumes since the last finished turn, whoever started them and however they ended.
		{"second resume worked", again(crashed, bySupervisor, 0, 1, "exited", "exited"), retry, ""},
		{"second resume worked, first by auto-start", again(crashed, byAutostart, 0, 1, "exited", "exited"), retry, ""},
		{"second resume worked, both by auto-start", again(resume(byAutostart, 1, "exited", "exited"), byAutostart, 0, 1, "exited", "exited"), retry, ""},
		{"second resume hung, both killed", again(resume(byPerson, 0, "exited", "killed"), byAutostart, 0, 0, "exited", "killed"), retry, ""},
		{"second resume, node lost twice", again(resume(bySupervisor, 1, "lost", "holder_lost"), bySupervisor, 0, 1, "lost", "holder_lost"), cont, ""},
		// Cuts from outside don't count towards the bound.
		{"second resume, agent restarted twice", again(resume(bySupervisor, 1, "exited", fleet.EndStoppedByRestart), bySupervisor, 0, 1, "exited", fleet.EndStoppedByRestart), cont, ""},
		{"second resume, planned restart twice", again(resume(bySupervisor, 1, "exited", fleet.EndPlannedRestart), bySupervisor, 0, 1, "exited", fleet.EndPlannedRestart), cont, ""},
		{"second resume, lease guard twice", again(resume(bySupervisor, 1, "exited", fleet.EndLeaseExpired), bySupervisor, 0, 1, "exited", fleet.EndLeaseExpired), cont, ""},
		{"second resume, one cut and one crash", again(crashed, bySupervisor, 0, 1, "lost", "holder_lost"), cont, ""},
		// The count starts again at a finished turn: a resume without one, a run that finished one, another without one.
		{"count restarts at a finished turn", []ctlRun{first,
			{id: "run_0a", by: bySupervisor, prompt: "note", session: "ses_ctl", manifest: resumedSesCtl, worked: 1, age: 150 * time.Minute, lived: time.Minute, reason: "exited"},
			{id: "run_0b", by: byPerson, prompt: "note", session: "ses_ctl", manifest: resumedSesCtl, turn: 1, worked: 1, age: 2 * time.Hour, lived: time.Minute, reason: "exited"},
			crashed[1]}, cont, ""},
		{"second resume, first never started", again(crashed, bySupervisor, 0, 0, "failed", ""), cont, ""},
		{"second resume, first stopped before it started", again(crashed, bySupervisor, 0, 0, "exited", "stopped before start"), cont, ""},
		{"second resume, first finished a turn", again(crashed, bySupervisor, 1, 1, "exited", "exited"), cont, ""},
		{"never started again and again", again(resume(bySupervisor, 0, "failed", ""), bySupervisor, 0, 0, "failed", ""), cont, retry},
		// Reasons that say nothing about the conversation. The watchdog causes the end it sees, so a resume that never
		// worked has failed there.
		{"resume cut off, holder lost", resume(bySupervisor, 0, "lost", "holder_lost"), cont, retry},
		{"resume cut off, node lost", resume(bySupervisor, 0, "lost", fleet.EndStaleLeaseLost), cont, retry},
		{"resume cut off, agent restart", resume(bySupervisor, 0, "exited", fleet.EndStoppedByRestart), cont, retry},
		{"resume cut off, killed", resume(bySupervisor, 0, "exited", "killed"), cont, retry},
		{"resume cut off, planned restart", resume(bySupervisor, 0, "exited", fleet.EndPlannedRestart), cont, retry},
		{"resume never sent", resume(bySupervisor, 0, "failed", "account_unavailable"), cont, retry},
		{"resume worked, holder lost", resume(bySupervisor, 1, "lost", "holder_lost"), cont, ""},
		{"resume worked, agent restart", resume(bySupervisor, 1, "exited", fleet.EndStoppedByRestart), cont, ""},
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

// endLatest reports the newest control run ended.
func (e *peopleEnv) endLatest(worked int, reason string) *fleet.Run {
	e.t.Helper()
	r, now := e.latestControl(), e.clk.Now()
	e.exec(`UPDATE runs SET observed = 'exited', end_reason = ?, worked = ?, started_at = ?, ended_at = ? WHERE id = ?`, reason, worked, now.UnixMicro(),
		now.Add(time.Second).UnixMicro(), r.ID)
	e.clk.Advance(time.Minute)
	return r
}

// With the restart budget spent and work waiting, the sweep resumes one session twice at most, whether it crashes each
// time or a person stops it each time because it hangs; then control starts in a new one.
func TestControlSweepBoundsResumes(t *testing.T) {
	for _, c := range []struct {
		name, reason string
		worked       int
		stopped      bool // by a person: the supervisor leaves it alone
	}{{"crashes", "exited", 1, false}, {"hangs", "killed", 0, true}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			e := newContinueEnv(t, ctlRun{id: "run_1", by: "user:usr_op", prompt: "be control", session: "ses_ctl", worked: 1, reason: "exited"})
			e.sv.MaxRestarts = 0
			e.sv.Limit = func(context.Context, string, string) int64 { return 1 }
			e.sv.OnRunEnded("run_1")
			resumes := 0
			for r := e.latestControl(); ; resumes++ {
				if r.Observed == "exited" {
					e.sv.ControlWanted(e.ctx, "spc_a")
				}
				if r = e.latestControl(); r.Observed == "exited" {
					t.Fatal("control was not started for the waiting work")
				}
				if r.ResumedSession() == "" {
					if r.SessionID != "" || strings.Count(r.Launch.Prompt, lostNote) != 1 {
						t.Fatalf("new conversation %+v", r)
					}
					break
				}
				if resumes == 2 {
					t.Fatal("the session was resumed a third time")
				}
				if c.stopped {
					e.exec(`UPDATE runs SET desired = 'stopped' WHERE id = ?`, r.ID)
				}
				e.sv.OnRunEnded(e.endLatest(c.worked, c.reason).ID)
				r = e.latestControl()
			}
			if resumes != 2 {
				t.Fatalf("%d resumes before the new conversation, want 2", resumes)
			}
		})
	}
}

// Three cuts from outside during one long turn keep the conversation: the node's runs ended with it, not by anything the
// session did. (Kills end it after two resumes: TestControlSweepBoundsResumes.)
func TestControlOutsideCutsKeepConversation(t *testing.T) {
	e := newContinueEnv(t, ctlRun{id: "run_1", by: "user:usr_op", prompt: "be control", session: "ses_ctl", worked: 1, reason: "exited"})
	e.sv.MaxRestarts = 0
	e.sv.Limit = func(context.Context, string, string) int64 { return 1 }
	e.sv.OnRunEnded("run_1")
	e.sv.ControlWanted(e.ctx, "spc_a")
	for i, reason := range []string{"holder_lost", fleet.EndStoppedByRestart, fleet.EndPlannedRestart, fleet.EndLeaseExpired} {
		r := e.latestControl()
		if r.ResumedSession() != "ses_ctl" {
			t.Fatalf("after %d cuts: not resumed: %+v", i, r)
		}
		r = e.endLatest(1, reason)
		if reason == "holder_lost" {
			e.exec(`UPDATE runs SET observed = 'lost' WHERE id = ?`, r.ID)
		}
		e.sv.OnRunEnded(r.ID)
		if e.latestControl().ID == r.ID {
			e.sv.ControlWanted(e.ctx, "spc_a")
		}
	}
	if r := e.latestControl(); r.ResumedSession() != "ses_ctl" || strings.Contains(r.Launch.Prompt, lostNote) {
		t.Fatalf("the conversation was given up: %+v", r)
	}
}

// A new conversation gets the prompt control first had, without the notes of earlier restarts, and one note.
func TestControlFreshPromptHasOneNote(t *testing.T) {
	want := "\n\n" + crashRestartReason + " " + lostNote + " " + checkNote
	for name, c := range map[string]struct{ first, want string }{
		"original":         {"be control", "be control"},
		"restarted":        {"be control\n\n" + crashRestartReason + " " + newNote + " " + checkNote, "be control"},
		"restarted twice":  {"be control" + want + "\n\n" + watchdogRestartReason + " " + lostNote + " " + checkNote, "be control"},
		"earlier version":  {"be control\n\n" + crashRestartReason + " " + checkNote, "be control"},
		"auto-start":       {autostartPrompt, autostartPrompt},
		"auto-start, lost": {autostartPrompt + " " + lostNote, autostartPrompt},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newContinueEnv(t,
				ctlRun{id: "run_0", by: "user:usr_op", prompt: c.first, session: "ses_ctl", worked: 1, age: 3 * time.Hour, reason: "exited"},
				ctlRun{id: "run_1", by: bySupervisor, prompt: crashRestartReason + " " + continuedNote, session: "ses_ctl", manifest: resumedSesCtl, reason: "exited"})
			e.sv.OnRunEnded("run_1")
			if r := e.latestControl(); r.Launch.Prompt != c.want+want {
				t.Fatalf("prompt %q", r.Launch.Prompt)
			}
		})
	}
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
