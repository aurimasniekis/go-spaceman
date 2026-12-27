package instanceprune

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/storetest"
)

var now = time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)

const (
	space = "spc_a"
	inst  = "ins_w"
)

type fx struct {
	*testing.T
	svc *Service
	s   *store.Store
}

func newFX(t *testing.T) *fx {
	t.Helper()
	s := storetest.Open(t, storetest.WithClock(clock.NewFake(now)))
	f := &fx{T: t, svc: New(s, slog.New(slog.DiscardHandler)), s: s}
	f.exec(`INSERT INTO nodes (id, name, state, created_at, created_by, updated_at) VALUES ('nod_1', 'n1', 'active', 0, 't', 0), ('nod_2', 'n2', 'active', 0, 't', 0)`,
		`INSERT INTO spaces (id, slug, name, node_id, state, workdir, created_at, created_by, updated_at) VALUES ('spc_a', 'aaa', 'A', 'nod_1', 'active', 'a', 0, 't', 0),
			('spc_b', 'bbb', 'B', 'nod_1', 'active', 'b', 0, 't', 0)`,
		`INSERT INTO execution_leases (space_id, node_id, generation, state, granted_at, renewed_at, expires_at) VALUES ('spc_a', 'nod_1', 1, 'active', 0, 0, 1),
			('spc_b', 'nod_1', 1, 'active', 0, 0, 1)`)
	return f
}

func (f *fx) exec(qs ...string) {
	f.Helper()
	ctx := context.Background()
	if err := f.s.W().TxNamed(ctx, "seed", func(tx *store.Tx) error {
		for _, q := range qs {
			if _, err := tx.SQL.ExecContext(ctx, q); err != nil {
				return fmt.Errorf("%s: %w", q, err)
			}
		}
		return nil
	}); err != nil {
		f.Fatal(err)
	}
}

func (f *fx) check(node string, ids ...string) []proto.InstanceVerdict {
	f.Helper()
	v := f.svc.Check(context.Background(), node, proto.InstancePruneCheck{CheckID: "c1", SpaceID: space, Instances: ids, RetentionNS: int64(24 * time.Hour)})
	if v.CheckID != "c1" || v.SpaceID != space || len(v.Instances) != len(ids) {
		f.Fatalf("verdict %+v", v)
	}
	return v.Instances
}

// run is a run of inst that ended age ago (observed says how).
func run(id, kind, harness, observed string, age time.Duration) string {
	return fmt.Sprintf(`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, session_id, desired, observed, launch_json, created_at, created_by, ended_at, updated_at)
		VALUES ('%s', 'spc_a', 'nod_1', 1, '%s', 'implementor', '%s', 'ins_w', 'ses_%s', 'stopped', '%s', '{}', 0, 't', %d, 0)`,
		id, kind, harness, id, observed, now.Add(-age).UnixMicro())
}

func worker(id, observed string) string {
	return run(id, "worker", "claude-code", observed, 48*time.Hour)
}

func transcript(runID, state, sha string, truncated int) string {
	return fmt.Sprintf(`INSERT INTO run_transcripts (run_id, space_id, size, sha256, truncated, state, created_at, updated_at) VALUES ('%s', 'spc_a', 100, '%s', %d, '%s', 0, 0)`,
		runID, sha, truncated, state)
}

func limitWait(state string) string {
	return `INSERT INTO limit_waits (id, space_id, run_id, run_kind, role, node_id, instance_id, harness, launch_json, resume_at, state, created_at, updated_at)
		VALUES ('lw_1', 'spc_a', 'run_w', 'worker', 'r', 'nod_1', 'ins_w', 'claude-code', '{}', 0, '` + state + `', 0, 0)`
}

func accountSwitch(state string) string {
	return `INSERT INTO account_switches (id, space_id, instance_id, role, run_kind, harness, from_run_id, from_account_id, cause, limit_kind, state, created_at, updated_at)
		VALUES ('asw_1', 'spc_a', 'ins_w', 'r', 'worker', 'claude-code', 'run_w', 'acc_1', 'usage_limit', 'five_hour', '` + state + `', 0, 0)`
}

func task(status string) string {
	return `INSERT INTO tasks (id, space_id, title, rank, status, assignee_run, created_at, created_by, updated_at) VALUES ('tsk_1', 'spc_a', 'T', 1, '` + status + `', 'run_w', 0, 't', 0)`
}

func kbSession(state string) []string {
	return []string{`INSERT INTO kb_repos (id, space_id, slug, name, repo, space_role, created_at, created_by, updated_at) VALUES ('kb_1', 'spc_a', 'kb', 'KB', 'r', 'kb', 0, 't', 0)`,
		`INSERT INTO kb_sessions (id, kb_id, space_id, requester_key, requester_role, instance_id, branch, state, last_active_at, created_at, updated_at)
			VALUES ('kbs_1', 'kb_1', 'spc_a', 'k', 'r', 'ins_w', 'b', '` + state + `', 0, 0, 0)`}
}

func relocation(state string) string {
	return `INSERT INTO relocations (id, space_id, source_node_id, dest_node_id, mode, state, created_at, created_by, updated_at) VALUES ('rel_1', 'spc_a', 'nod_1', 'nod_2', 'clean', '` + state + `', 0, 't', 0)`
}

func dreamConfig(id, instance, roles string, interval, enabled int) string {
	return fmt.Sprintf(`INSERT INTO dream_configs (id, space_id, slug, name, space_role, instance_id, transcript_roles_json, interval_hours, enabled, created_at, created_by, updated_at)
		VALUES ('%s', 'spc_a', '%s', 'D', 'dreamer', '%s', '%s', %d, %d, 0, 't', 0)`, id, id, instance, roles, interval, enabled)
}

// ADR-0126: every state in which an instance may run again, is long-lived, or holds something central does not have
// keeps its folder; an ended worker past the retention goes.
func TestCheck(t *testing.T) {
	t.Parallel()
	ended := worker("run_w", "exited")
	stored := transcript("run_w", "stored", "ab", 0)
	for _, c := range []struct {
		name string
		rows []string
		keep string // "": prune
	}{
		{"ended worker", []string{ended, stored}, ""},
		{"failed", []string{worker("run_w", "failed")}, ""},
		{"lost", []string{worker("run_w", "lost"), stored}, ""},
		{"transcript stored, then deleted", []string{ended, transcript("run_w", "deleted", "ab", 0)}, ""},
		{"no run known", nil, proto.PruneKeepUnknown},
		{"ended within the retention", []string{run("run_w", "worker", "claude-code", "exited", 23*time.Hour), stored}, proto.PruneKeepRecent},
		{"an older run and a recent one", []string{ended, stored, run("run_v", "worker", "claude-code", "exited", time.Hour)}, proto.PruneKeepRecent},
		{"pending", []string{ended, worker("run_v", "pending")}, proto.PruneKeepActive},
		{"starting", []string{worker("run_w", "starting")}, proto.PruneKeepActive},
		{"running", []string{worker("run_w", "running")}, proto.PruneKeepActive},
		{"stopping", []string{worker("run_w", "stopping")}, proto.PruneKeepActive},
		{"unknown", []string{worker("run_w", "unknown")}, proto.PruneKeepActive},
		{"parked at a usage limit", []string{ended, stored, limitWait("waiting")}, proto.PruneKeepActive},
		{"resuming after a usage limit", []string{ended, stored, limitWait("resuming")}, proto.PruneKeepActive},
		{"wait released", []string{ended, stored, limitWait("released")}, ""},
		{"account switch armed", []string{ended, stored, accountSwitch("pending")}, proto.PruneKeepActive},
		{"account switch parked", []string{ended, stored, accountSwitch("parked")}, proto.PruneKeepActive},
		{"account switch resumed", []string{ended, stored, accountSwitch("resumed")}, proto.PruneKeepActive},
		{"account switch failed", []string{ended, stored, accountSwitch("failed")}, ""},
		{"relocating", []string{ended, stored, relocation("finalizing")}, proto.PruneKeepActive},
		{"control", []string{run("run_w", "control", "claude-code", "exited", 9000*time.Hour), stored}, proto.PruneKeepControl},
		{"kb session asleep", append(kbSession("sleeping"), ended, stored), proto.PruneKeepKB},
		{"kb session failed", append(kbSession("failed"), ended, stored), proto.PruneKeepKB},
		{"kb session closed", append(kbSession("closed"), ended, stored), ""},
		{"dreamer", []string{ended, stored, dreamConfig("drm_1", inst, "[]", 24, 1)}, proto.PruneKeepDreamer},
		{"dreamer, turned off", []string{ended, stored, dreamConfig("drm_1", inst, "[]", 0, 0)}, proto.PruneKeepDreamer},
		{"task running", []string{ended, stored, task("running")}, proto.PruneKeepTask},
		{"task handed back for review", []string{ended, stored, task("review")}, proto.PruneKeepTask},
		{"task blocked", []string{ended, stored, task("blocked")}, proto.PruneKeepTask},
		{"task done", []string{ended, stored, task("done")}, ""},
		{"transcript receiving", []string{ended, transcript("run_w", "receiving", "", 0)}, proto.PruneKeepTranscript},
		{"transcript failed", []string{ended, transcript("run_w", "failed", "", 0)}, proto.PruneKeepTranscript},
		{"transcript deleted before it was whole", []string{ended, transcript("run_w", "deleted", "", 0)}, proto.PruneKeepTranscript},
		{"transcript over the limit", []string{ended, transcript("run_w", "stored", "ab", 1)}, proto.PruneKeepTruncated},
		{"codex", []string{run("run_w", "worker", "codex", "exited", 48*time.Hour)}, proto.PruneKeepUnsupported},
		{"space about to move", []string{ended, stored, `UPDATE spaces SET desired_node_id = 'nod_2' WHERE id = 'spc_a'`}, proto.PruneKeepNotPlaced},
		{"lease revoked", []string{ended, stored, `UPDATE execution_leases SET state = 'revoked' WHERE space_id = 'spc_a'`}, proto.PruneKeepNotPlaced},
		{"run of another space", []string{ended, stored, `UPDATE runs SET space_id = 'spc_b'`}, proto.PruneKeepUnknown},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newFX(t)
			f.exec(c.rows...)
			v := f.check("nod_1", inst, "ins_other")
			if v[0].InstanceID != inst || v[0].Prune != (c.keep == "") || v[0].Reason != c.keep {
				t.Fatalf("verdict %+v, want keep %q", v[0], c.keep)
			}
			if !v[0].Prune && (v[0].Transcripts != nil || v[0].Dreams != nil) {
				t.Fatalf("a refusal carries details: %+v", v[0])
			}
			if v[1].Prune {
				t.Fatalf("an unknown instance may go: %+v", v[1])
			}
			for _, o := range f.check("nod_2", inst) {
				if o.Prune || o.Reason != proto.PruneKeepNotPlaced {
					t.Fatalf("another node's check: %+v", o)
				}
			}
		})
	}
}

// The verdict names the stored transcripts by session with the largest stored size, and only the scheduled, enabled
// dreams that read the role.
func TestCheckDetails(t *testing.T) {
	t.Parallel()
	f := newFX(t)
	f.exec(worker("run_w", "exited"), transcript("run_w", "stored", "ab", 0), worker("run_v", "exited"), transcript("run_v", "stored", "cd", 0),
		`UPDATE runs SET session_id = 'ses_same'`, `UPDATE run_transcripts SET size = 300 WHERE run_id = 'run_v'`,
		dreamConfig("drm_all", "ins_1", `["*"]`, 24, 1), dreamConfig("drm_role", "ins_2", `["implementor"]`, 24, 1), dreamConfig("drm_else", "ins_3", `["reviewer"]`, 24, 1),
		dreamConfig("drm_manual", "ins_4", `["*"]`, 0, 1), dreamConfig("drm_off", "ins_5", `["*"]`, 24, 0))
	v := f.check("nod_1", inst)[0]
	slices.Sort(v.Dreams)
	if !v.Prune || !slices.Equal(v.Dreams, []string{"drm_all", "drm_role"}) || !slices.Equal(v.Transcripts, []proto.StoredTranscript{{SessionID: "ses_same", Bytes: 300}}) {
		t.Fatalf("verdict %+v", v)
	}
	if v.DreamIntervalHours != 24 {
		t.Fatalf("interval %d", v.DreamIntervalHours)
	}
	// The longest interval of those that read it.
	f.exec(`UPDATE dream_configs SET interval_hours = 168 WHERE id = 'drm_role'`, `UPDATE dream_configs SET interval_hours = 720 WHERE id = 'drm_else'`)
	if v := f.check("nod_1", inst)[0]; v.DreamIntervalHours != 168 {
		t.Fatalf("interval %d", v.DreamIntervalHours)
	}
	// A dream that leaves the role out does not hold it.
	f.exec(`UPDATE dream_configs SET space_role = 'implementor' WHERE id = 'drm_all'`)
	if v := f.check("nod_1", inst)[0]; !slices.Equal(v.Dreams, []string{"drm_role"}) {
		t.Fatalf("dreams %v", v.Dreams)
	}
}

func TestCheckTooManyRuns(t *testing.T) {
	t.Parallel()
	f := newFX(t)
	var rows []string
	for i := range proto.InstancePruneMaxRuns + 1 {
		rows = append(rows, worker(fmt.Sprintf("run_%d", i), "exited"))
	}
	for c := range slices.Chunk(rows, 20) {
		f.exec(c...)
	}
	if v := f.check("nod_1", inst)[0]; v.Prune || v.Reason != proto.PruneKeepTooManyRuns {
		t.Fatalf("verdict %+v", v)
	}
}

// A scratch check waits for no retention once the task is done or cancelled, and keeps everything a folder check keeps as
// in use. It asks for no transcripts.
func TestCheckScratch(t *testing.T) {
	t.Parallel()
	recent := run("run_w", "worker", "claude-code", "exited", time.Hour)
	old := worker("run_w", "exited")
	for _, c := range []struct {
		name  string
		rows  []string
		keep  string // "": prune
		final bool
	}{
		{"recent, task done", []string{recent, task("done")}, "", true},
		{"recent, task cancelled", []string{recent, task("cancelled")}, "", true},
		{"recent, task failed", []string{recent, task("failed")}, "", false},
		{"recent, no task", []string{recent}, "", false},
		{"older than the retention, no task", []string{old}, "", true},
		{"a Codex run and no transcript", []string{run("run_w", "worker", "codex", "exited", 48*time.Hour)}, "", true},
		{"task in review", []string{recent, task("review")}, proto.PruneKeepTask, false},
		{"running", []string{worker("run_w", "running"), task("done")}, proto.PruneKeepActive, false},
		{"parked at a usage limit", []string{old, limitWait("waiting")}, proto.PruneKeepActive, false},
		{"account switch", []string{old, accountSwitch("parked")}, proto.PruneKeepActive, false},
		{"control", []string{run("run_w", "control", "claude-code", "exited", 48*time.Hour)}, proto.PruneKeepControl, false},
		{"knowledge-base session", append([]string{old}, kbSession("sleeping")...), proto.PruneKeepKB, false},
		{"no run known", nil, proto.PruneKeepUnknown, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newFX(t)
			if len(c.rows) > 0 {
				f.exec(c.rows...)
			}
			v := f.svc.Check(context.Background(), "nod_1", proto.InstancePruneCheck{CheckID: "c", SpaceID: space, Instances: []string{inst},
				RetentionNS: int64(24 * time.Hour), Scratch: true})
			got := v.Instances[0]
			if got.Prune != (c.keep == "") || got.Reason != c.keep || got.Final != c.final || got.Transcripts != nil || got.Dreams != nil {
				t.Fatalf("verdict %+v", got)
			}
		})
	}
}

// A store that cannot be read keeps everything.
func TestCheckErrorKeeps(t *testing.T) {
	t.Parallel()
	f := newFX(t)
	f.exec(worker("run_w", "exited"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	v := f.svc.Check(ctx, "nod_1", proto.InstancePruneCheck{CheckID: "c", SpaceID: space, Instances: []string{inst}, RetentionNS: int64(time.Hour)})
	if len(v.Instances) != 1 || v.Instances[0].Prune || v.Instances[0].Reason != proto.PruneKeepError {
		t.Fatalf("verdict %+v", v)
	}
}
