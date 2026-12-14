package fleet

import (
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// GetRun and ListRuns carry the derived waits of the run's instance, only for open waits.
func TestRunReadsCarryWaits(t *testing.T) {
	e := newStaleEnv(t)
	e.exec(`INSERT INTO nodes (id, name, state, created_at, created_by, updated_at) VALUES ('nod_1', 'n1', 'active', 0, 't', 0)`)
	e.exec(`INSERT INTO spaces (id, slug, name, node_id, state, workdir, created_at, created_by, updated_at) VALUES ('spc_a', 'aaa', 'A', 'nod_1', 'active', 'a', 0, 't', 0)`)
	e.run("run_a", "spc_a", "nod_1", "running", nil)
	e.run("run_b", "spc_a", "nod_1", "running", nil)
	wait := func(id, instance, state string, deadline int64) {
		e.exec(`INSERT INTO event_waits (id, space_id, instance_id, created_run_id, run_kind, kind, repository, matcher_json, matcher_hash, lookback,
			deadline, state, created_by, created_at) VALUES (?, 'spc_a', ?, 'run_a', 'worker', 'workflow_run', 'owner/repo', ?, ?, 0, ?, ?, 't', 0)`,
			id, instance, `{"head_sha":"1a2b3c4d5e6f1a2b3c4d5e6f1a2b3c4d5e6f1a2b"}`, id, deadline, state)
	}
	wait("ewt_1", "ins_run_a", "open", e.us(2*time.Hour))
	wait("ewt_2", "ins_run_a", "open", e.us(time.Hour))
	wait("ewt_3", "ins_run_a", "matched", e.us(time.Minute))
	// An ended run of the same instance shows no waits: they belong to the live run.
	e.run("run_old", "spc_a", "nod_1", "exited", nil)
	e.exec(`UPDATE runs SET instance_id = 'ins_run_a' WHERE id = 'run_old'`)
	if r, err := e.svc.GetRun(e.ctx, "run_old"); err != nil || r.Waits != nil {
		t.Fatalf("run_old %+v %v", r.Waits, err)
	}
	r, err := e.svc.GetRun(e.ctx, "run_a")
	if err != nil || r.Waits == nil || r.Waits.Open != 2 || r.Waits.NextDeadline.UnixMicro() != e.us(time.Hour) || r.Waits.Label != "workflow_run owner/repo@1a2b3c4" {
		t.Fatalf("run_a %+v %v", r.Waits, err)
	}
	if r, err = e.svc.GetRun(e.ctx, "run_b"); err != nil || r.Waits != nil {
		t.Fatalf("run_b %+v %v", r.Waits, err)
	}
	runs, err := e.svc.ListRuns(e.ctx, "spc_a", 10)
	if err != nil || len(runs) != 3 {
		t.Fatalf("list %v %v", runs, err)
	}
	for _, r := range runs {
		if (r.ID == "run_a") != (r.Waits != nil && r.Waits.Open == 2) {
			t.Fatalf("%s waits %+v", r.ID, r.Waits)
		}
	}
}

func TestRunWaitsOf(t *testing.T) {
	if runWaitsOf(nil) != nil {
		t.Fatal("no waits must give no summary")
	}
	later := time.Now().Add(2 * time.Hour).UnixMicro()
	sooner := time.Now().Add(time.Hour).UnixMicro()
	got := runWaitsOf([]db.EventWait{
		{Kind: "pull_request", Repository: "owner/repo", MatcherJson: `{"kind":"pull_request","pull_request":12}`, Deadline: later},
		{Kind: "workflow_run", Repository: "owner/repo", MatcherJson: `{"head_sha":"1a2b3c4d5e6f1a2b3c4d5e6f1a2b3c4d5e6f1a2b"}`, Deadline: sooner},
	})
	if got.Open != 2 || got.NextDeadline == nil || got.NextDeadline.UnixMicro() != sooner || got.Label != "workflow_run owner/repo@1a2b3c4" {
		t.Fatalf("summary %+v", got)
	}
	if l := waitLabel(db.EventWait{Kind: "pull_request", Repository: "owner/repo", MatcherJson: `{"pull_request":12}`}); l != "pull_request owner/repo#12" {
		t.Fatalf("label %q", l)
	}
	if l := waitLabel(db.EventWait{Kind: "event", MatcherJson: `{"subject":"free text"}`}); l != "event" {
		t.Fatalf("label %q", l)
	}
}
