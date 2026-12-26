package fleet

import (
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// says reports run with a status before its first finished turn, or (ended state) its end.
func (e *parkEnv) says(run, state, status string) {
	e.t.Helper()
	rep := proto.RunReport{RunID: run, SpaceID: "spc_a", Generation: 1, State: state, Status: status, ObservedAt: e.clk.Now()}
	if state != proto.RunRunning {
		rep.Reason = "exited"
	}
	if _, err := e.svc.applyReport(e.ctx, "nod_1", rep); err != nil {
		e.t.Fatal(err)
	}
}

// parkAndResume parks a worker at its usage limit before its first finished turn and resumes it.
func (e *parkEnv) parkAndResume() string {
	e.t.Helper()
	e.limited("run_w", "worker", proto.LimitFiveHour, dur(time.Hour), 0, 0)
	e.task("tsk_w", "run_w", "running")
	e.end("run_w", proto.RunExited, "exited")
	if w := e.waitOf("run_w"); w.SessionID != "ses_run_w" {
		e.t.Fatalf("parked in its first turn without its session: %+v", w)
	}
	e.clk.Advance(time.Hour + 2*time.Minute)
	e.due()
	id, p := e.launchOf(e.instance("run_w"))
	if id == "run_w" || !p.Resume || p.SessionID != "ses_run_w" || p.Prompt != resumePrompt {
		e.t.Fatalf("not a resume: %s %+v", id, p)
	}
	e.exec(`UPDATE runs SET observed = 'starting' WHERE id = ?`, id)
	return id
}

// A run parked at its usage limit before its first finished turn keeps its conversation, and so does the run that
// resumed it when it reaches the limit again before finishing one.
func TestUsageLimitParkInFirstTurnKeepsSession(t *testing.T) {
	e := newParkEnv(t)
	id := e.parkAndResume()
	e.exec(`UPDATE runs SET limit_kind = ?, limit_since = ? WHERE id = ?`, proto.LimitFiveHour, e.clk.Now().UnixMicro(), id)
	e.says(id, proto.RunExited, "")
	if w := e.waitOf(id); w.SessionID != "ses_run_w" || strings.Contains(w.LaunchJson, resumePrompt) {
		t.Fatalf("re-park %+v", w)
	}
}

// A resumed run that started working and ends later, in its first turn too, is not a failed resume: nothing starts it
// again and control isn't told that resuming failed. One that ends without ever working gets its one fresh retry, also
// when it only showed a dialog (blocked).
func TestResumedRunThatWorkedIsNotResumedFresh(t *testing.T) {
	for _, c := range []struct {
		name   string
		stored string   // the status central already has for the run, without runs.worked: a run live during the upgrade
		live   []string // statuses reported while it runs
		last   string   // the status in its end report
		retry  bool
	}{
		{name: "working before the upgrade, then exits with the status cleared", stored: "working"},
		{"working, then exits", "", []string{"working"}, "working", false},
		{"working, then idle", "", []string{"working", "idle"}, "idle", false},
		{"working, then a permission prompt", "", []string{"working", "blocked"}, "blocked", false},
		{"working, then the status cleared", "", []string{"working", ""}, "", false},
		{"working seen only in the end report", "", nil, "working", false},
		{"never reported", "", nil, "", true},
		{"idle only", "", []string{"idle"}, "idle", true},
		{"a dialog only", "", []string{"blocked"}, "blocked", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newParkEnv(t)
			id := e.parkAndResume()
			if c.stored != "" {
				e.exec(`UPDATE runs SET observed = 'running', status = ?, worked = 0 WHERE id = ?`, c.stored, id)
			}
			for _, s := range c.live {
				e.says(id, proto.RunRunning, s)
			}
			e.clk.Advance(2 * time.Hour)
			events := len(e.events)
			e.says(id, proto.RunExited, c.last)
			waits := e.count(`SELECT count(*) FROM limit_waits WHERE run_id = ?`, id)
			if !c.retry {
				if waits != 0 || len(e.events) != events {
					t.Fatalf("a later end was taken for a failed resume: %d waits, events %+v", waits, e.events[events:])
				}
				return
			}
			if waits != 1 || len(e.events) != events+1 || e.events[events].Change != LimitWaitResumeFailed {
				t.Fatalf("no fresh retry: %d waits, events %+v", waits, e.events[events:])
			}
		})
	}
}

// Both resume prompts of a stopped run say that a running command was cut off.
func TestStoppedRunResumePromptsNameTheCutOffCommand(t *testing.T) {
	for _, p := range []string{restartPrompt, plannedRestartPrompt} {
		if !strings.Contains(p, "was cut off: check what it did before you run it again.") {
			t.Errorf("prompt %q", p)
		}
	}
}
