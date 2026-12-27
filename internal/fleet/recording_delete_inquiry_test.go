package fleet

import (
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// SM-INQ-020: the recording of an inquiry run whose node disappeared, so that it never ended, can be deleted once its
// inquiry ended. Every other run that has not ended is refused, as before.
func TestDeleteRecordingOfUnknownInquiryRun(t *testing.T) {
	e := newStaleEnv(t)
	e.exec(`INSERT INTO nodes (id, name, state, created_at, created_by, updated_at) VALUES ('nod_1', 'n1', 'active', 0, 't', 0)`)
	e.exec(`INSERT INTO spaces (id, slug, name, node_id, state, workdir, created_at, created_by, updated_at) VALUES ('spc_a', 'aaa', 'A', 'nod_1', 'active', 'a', 0, 't', 0)`)
	e.svc.rec = newRecordings(t.TempDir(), nil, nil, e.clk.Now)
	t.Cleanup(e.svc.rec.cancel)
	const over, open, worker = "run_00000000000000000000000001", "run_00000000000000000000000002", "run_00000000000000000000000003"
	for _, id := range []string{over, open, worker} {
		e.run(id, "spc_a", "nod_1", RunUnknown, e.us(-time.Hour))
	}
	e.exec(`UPDATE runs SET kind = ? WHERE id <> ?`, proto.KindInquiry, worker)
	for id, run := range map[string]string{"inq_1": over, "inq_2": open, "inq_3": worker} {
		state, finished := "failed", e.us(-time.Hour)
		if run == open {
			state, finished = "running", 0
		}
		e.exec(`INSERT INTO inquiries (id, space_id, user_id, key_hash, request_hash, question, asked_level, level, state,
			expires_at, created_at, updated_at, finished_at) VALUES (?, 'spc_a', 'u', randomblob(32), randomblob(32), 'q',
			'documentation', 'documentation', ?, 0, 0, 0, ?)`, id, state, finished)
		e.exec(`INSERT INTO inquiry_runs (run_id, inquiry_id, attempt, account_id, started_at) VALUES (?, ?, 1, 'a', 0)`, run, id)
	}
	for id, allowed := range map[string]bool{over: true, open: false, worker: false} {
		err := e.svc.DeleteRecording(e.ctx, audit.Actor{Type: "system", ID: "retention"}, "spc_a", id, nil)
		if (err == nil) != allowed {
			t.Errorf("%s: %v, want allowed %v", id, err, allowed)
		}
		r, err := e.svc.s.R().GetRun(e.ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if r.RecordingDeletedAt.Valid != allowed || r.EndedAt.Valid {
			t.Errorf("%s: deleted %v, ended %v", id, r.RecordingDeletedAt.Valid, r.EndedAt.Valid)
		}
	}
}
