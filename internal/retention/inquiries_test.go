package retention

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

// SM-INQ-020: what central keeps of an inquiry run goes 30 days after it ended, in a space that keeps everything else,
// also when it arrives only later.
func TestPassDeletesInquiryRunOutput(t *testing.T) {
	f := newFx(t, 0)
	day := 24 * time.Hour
	run := func(id, kind string, ago time.Duration) string {
		at := f.clk.Now().Add(-ago).UnixMicro()
		return fmt.Sprintf(`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, desired, observed, launch_json,
			created_at, created_by, updated_at, ended_at) VALUES ('%s', 'spc_b', 'nod_1', 1, '%s', 'r', 'claude-code', '%s', 'stopped', 'exited', '{}', %d, 't', 0, %d)`,
			id, kind, id, at, at)
	}
	transcript := func(id, state string) string {
		return fmt.Sprintf(`INSERT INTO run_transcripts (run_id, space_id, size, state, created_at, updated_at) VALUES ('%s', 'spc_b', 1, '%s', 0, 0)`, id, state)
	}
	f.seed()
	f.exec(run("run_inq_old", "inquiry", 31*day), run("run_inq_new", "inquiry", 29*day), run("run_inq_late", "inquiry", 40*day),
		run("run_worker", "worker", 400*day), transcript("run_inq_old", "stored"), transcript("run_inq_new", "stored"), transcript("run_worker", "stored"))

	// Its node disappeared: the run is unknown and never ended, but its inquiry did. An ordinary run like it is kept.
	for i, ago := range []time.Duration{31 * day, 29 * day} {
		id := []string{"run_inq_gone", "run_inq_gone_new"}[i]
		f.exec(run(id, "inquiry", ago), `UPDATE runs SET observed = 'unknown', ended_at = NULL WHERE id = '`+id+`'`, transcript(id, "stored"),
			fmt.Sprintf(`INSERT INTO inquiries (id, space_id, user_id, key_hash, request_hash, question, asked_level, level, state,
				expires_at, created_at, updated_at, finished_at) VALUES ('inq_%d', 'spc_b', 'u', randomblob(32), randomblob(32), '',
				'documentation', 'documentation', 'failed', 0, 0, 0, %d)`, i, f.clk.Now().Add(-ago).UnixMicro()),
			fmt.Sprintf(`INSERT INTO inquiry_runs (run_id, inquiry_id, attempt, account_id, started_at) VALUES ('%s', 'inq_%d', 1, 'a', 0)`, id, i))
	}
	f.exec(run("run_worker_gone", "worker", 400*day), `UPDATE runs SET observed = 'unknown', ended_at = NULL WHERE id = 'run_worker_gone'`)

	_, err := f.svc.Run(f.ctx, admin)
	must(t, err)
	slices.Sort(f.recordings)
	// Also without a recording, it is marked, so that none is stored later. run_old_b of the same space is kept.
	if !slices.Equal(f.recordings, []string{"run_inq_gone", "run_inq_late", "run_inq_old"}) || !slices.Equal(f.transcripts, []string{"run_inq_gone", "run_inq_old"}) {
		t.Fatalf("recordings %v transcripts %v", f.recordings, f.transcripts)
	}

	// The node was away: its transcript arrives after the pass that looked.
	f.exec(transcript("run_inq_late", "receiving"))
	p, err := f.svc.Run(f.ctx, admin)
	must(t, err)
	if p.Deleted[KindTranscripts] != 1 || p.Deleted[KindRecordings] != 0 || !slices.Equal(f.transcripts, []string{"run_inq_gone", "run_inq_old", "run_inq_late"}) {
		t.Fatalf("deleted %v, transcripts %v", p.Deleted, f.transcripts)
	}
}
