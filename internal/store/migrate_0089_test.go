package store

import (
	"context"
	"database/sql"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/obs/fsstat"
)

const runsMigration = "0089_runs_inquiry.sql"

// Runs of every kind, one with a value of its own in every column, and a row in every table that references runs.
var runRows = []string{
	`INSERT INTO nodes (id, name, state, created_at, created_by, updated_at) VALUES ('nod_1', 'n1', 'active', 0, 't', 0)`,
	`INSERT INTO spaces (id, slug, name, node_id, state, workdir, created_at, created_by, updated_at) VALUES
		('spc_a', 'aaa', 'A', 'nod_1', 'active', 'a', 0, 't', 0), ('spc_b', 'bbb', 'B', 'nod_1', 'active', 'b', 0, 't', 0)`,
	`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, session_id, desired, observed, terminal_id, core_id, identity, pid,
			exit_code, end_reason, error, status, status_kind, turn, adopted, launch_json, manifest_json, version, created_at, created_by, started_at, ended_at,
			observed_at, updated_at, recording_deleted_at, terminal_cols, terminal_rows, harness_version, harness_requested, harness_fallback, limit_kind,
			limit_resets_at, limit_since, failure, failure_at, failure_since, failure_retries, turn_ended_at, account_refused, worked)
		VALUES ('run_full', 'spc_a', 'nod_1', 2, 'worker', 'dev', 'codex', 'ins_1', 'ses_1', 'stopped', 'exited', 'trm_1', 'cor_1', 'idn_1', 3, 4, 'er', 'err',
			'idle', 'sk', 5, 6, '{"l":1}', '{"m":1}', 7, 8, 'cb', 9, 10, 11, 12, 13, 41, 14, 'hv', 'hr', 'hf', 'lk', 15, 16, 'overloaded', 17, 18, 19, 20, 1, 1)`,
	`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, desired, observed, launch_json, created_at, created_by, updated_at) VALUES
		('run_control', 'spc_a', 'nod_1', 1, 'control', 'control', 'claude-code', 'ins_2', 'running', 'running', '{}', 1, 't', 1),
		('run_kb', 'spc_a', 'nod_1', 1, 'kb', 'kb', 'claude-code', 'ins_3', 'running', 'pending', '{}', 2, 't', 2),
		('run_dreamer', 'spc_b', 'nod_1', 1, 'dreamer', 'dreamer', 'claude-code', 'ins_4', 'stopped', 'lost', '{}', 3, 't', 3),
		('run_diagnostic', 'spc_b', 'nod_1', 1, 'diagnostic', 'diag', 'codex', 'ins_5', 'running', 'unknown', '{}', 4, 't', 4)`,
	`INSERT INTO run_credentials (mac, run_id, created_at) VALUES (x'01', 'run_full', 1), (x'02', 'run_control', 1)`,
	`INSERT INTO run_usage (run_id, space_id, source, updated_at) VALUES ('run_full', 'spc_a', 'claude_transcript', 1)`,
	`INSERT INTO run_transcripts (run_id, space_id, size, state, created_at, updated_at) VALUES ('run_full', 'spc_a', 1, 'stored', 1, 1)`,
	`INSERT INTO run_tool_calls (run_id, space_id, calls, updated_at) VALUES ('run_full', 'spc_a', 3, 1)`,
	`INSERT INTO run_takeovers (id, run_id, space_id, holder, started_at, expires_at) VALUES ('tko_1', 'run_control', 'spc_a', 'user:u', 1, 2)`,
	`INSERT INTO run_gateway_credentials (run_id, space_id, credential_id, expires_at, created_at) VALUES ('run_full', 'spc_a', 'c1', 1, 1)`,
	`INSERT INTO run_gateway_usage (run_id, space_id, ended_at, next_attempt_at, updated_at) VALUES ('run_full', 'spc_a', 1, 1, 1)`,
	`INSERT INTO limit_waits (id, space_id, run_id, run_kind, role, node_id, instance_id, harness, launch_json, resume_at, created_at, updated_at)
		VALUES ('lwt_1', 'spc_a', 'run_full', 'worker', 'dev', 'nod_1', 'ins_1', 'codex', '{}', 1, 1, 1)`,
	`INSERT INTO run_dialogs (id, run_id, space_id, node_id, dialog, signal, outcome, detected_at, created_at)
		VALUES ('dlg_1', 'run_full', 'spc_a', 'nod_1', 'd', 's', 'blocked', 1, 1)`,
}

// runsSchema is the whole schema with the intended changes of 0089, the kind and ix_runs_inquiry, undone.
func runsSchema(ctx context.Context, t *testing.T, s *Store) []string {
	t.Helper()
	out := slices.DeleteFunc(queryStrings(ctx, t, s, schemaSQL), func(v string) bool { return strings.HasPrefix(v, "index ix_runs_inquiry ") })
	for i, v := range out {
		if strings.HasPrefix(v, "table runs ") {
			v = strings.Replace(v, ", 'inquiry'))", "))", 1)
			// The columns added since 0003 are in the rebuilt CREATE TABLE; only the layout differs.
			v = strings.Join(strings.Fields(strings.ReplaceAll(v, `"runs"`, "runs")), " ")
			out[i] = strings.NewReplacer(" ,", ",", " )", ")", "( ", "(").Replace(v)
		}
	}
	return out
}

// 0089 rebuilds runs, which nine tables reference, most with ON DELETE CASCADE (ADR-0130): on a filled database every row,
// column, index, trigger and foreign key stays as it was, and only the kind 'inquiry' and the index of such runs are new.
func TestInquiryRunsMigrationKeepsData(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "data")
	s, err := Open(ctx, Options{DataDir: dir, Migrations: embeddedUpTo(t, "0088")})
	if err != nil {
		t.Fatal(err)
	}
	mustExec(ctx, t, s, runRows...)
	const refs = `SELECT m.name || ' ' || f."from" || ' ' || f.on_delete AS v FROM sqlite_master m, pragma_foreign_key_list(m.name) f WHERE m.type = 'table' AND f."table" = 'runs' ORDER BY v`
	const columns = `SELECT cid || ' ' || name || ' ' || type || ' ' || "notnull" || ' ' || coalesce(dflt_value, '-') || ' ' || pk AS v FROM pragma_table_info('runs') ORDER BY cid`
	before, schema, fks, cols := dumpRows(ctx, t, s, nil), runsSchema(ctx, t, s), queryStrings(ctx, t, s, refs), queryStrings(ctx, t, s, columns)
	for _, fk := range fks {
		if table := strings.Fields(fk)[0]; len(before[table].rows) == 0 {
			t.Errorf("%s references runs and has no row here", table)
		}
	}
	if len(fks) != 9 {
		t.Errorf("%d foreign keys to runs, want 9: %q", len(fks), fks)
	}
	mustFail(ctx, t, s, "CHECK", `UPDATE runs SET kind = 'inquiry' WHERE id = 'run_kb'`)
	_ = s.Close()

	if s, err = Open(ctx, Options{DataDir: dir, Migrations: embeddedUpTo(t, "0089")}); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	checkRows(ctx, t, s, before)
	if got := runsSchema(ctx, t, s); !slices.Equal(got, schema) {
		t.Errorf("schema after 0089:\n got %q\nwant %q", got, schema)
	}
	if got := queryStrings(ctx, t, s, refs); !slices.Equal(got, fks) {
		t.Errorf("foreign keys to runs: %q, want %q", got, fks)
	}
	if got := queryStrings(ctx, t, s, columns); !slices.Equal(got, cols) {
		t.Errorf("columns of runs:\n got %q\nwant %q", got, cols)
	}
	mustExec(ctx, t, s, `UPDATE runs SET kind = 'inquiry' WHERE id = 'run_kb'`)
	mustFail(ctx, t, s, "CHECK", `UPDATE runs SET kind = 'other' WHERE id = 'run_kb'`)
	mustFail(ctx, t, s, "UNIQUE", `UPDATE runs SET kind = 'control' WHERE id = 'run_kb'`)
	mustFail(ctx, t, s, "FOREIGN KEY", `UPDATE runs SET space_id = 'spc_missing' WHERE id = 'run_kb'`)
	// An inquiry run is never parked, and no role has the kind.
	mustFail(ctx, t, s, "CHECK", `UPDATE limit_waits SET run_kind = 'inquiry'`)
	mustFail(ctx, t, s, "CHECK", `INSERT INTO role_templates (id, slug, name, kind, created_at, created_by, updated_at) VALUES ('rtp_1', 'i', 'I', 'inquiry', 0, 't', 0)`)
	mustExec(ctx, t, s, `DELETE FROM runs WHERE id = 'run_full'`)
	if n := queryInt(ctx, t, s, `SELECT (SELECT count(*) FROM run_usage) + (SELECT count(*) FROM limit_waits) + (SELECT count(*) FROM run_credentials)`); n != 1 {
		t.Errorf("%d rows left after their run was deleted, want 1 (another run's)", n)
	}
}

// Every launch looks for an inquiry run with its instance or session, so the look must not read the
// other runs, nor every inquiry run there has been.
func TestInquiryRunLookupUsesItsIndex(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := Open(ctx, Options{DataDir: filepath.Join(t.TempDir(), "data")})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for column, index := range map[string]string{"instance_id": "ix_runs_inquiry_instance", "session_id": "ix_runs_inquiry_session"} {
		plan := queryPlan(ctx, t, s, "SELECT 1 FROM runs WHERE kind = 'inquiry' AND "+column+" = CAST('a' AS TEXT) COLLATE NOCASE")
		if !strings.Contains(plan, index+" ("+column+"=?)") {
			t.Errorf("plan reads more than the run looked for:\n%s", plan)
		}
	}
}

// A disk too full for the copy of runs refuses 0089 before anything changes, and leaves no snapshot behind.
func TestInquiryRunsMigrationNeedsRoom(t *testing.T) {
	// Not parallel: it replaces diskUsage.
	ctx := context.Background()
	dir, c := filepath.Join(t.TempDir(), "data"), clock.NewFake(time.Unix(1_800_000_000, 0))
	s, err := openAt(ctx, dir, c, embeddedUpTo(t, "0088"))
	if err != nil {
		t.Fatal(err)
	}
	mustExec(ctx, t, s, runRows...)
	before, schema := dumpRows(ctx, t, s, nil), queryStrings(ctx, t, s, schemaSQL)
	_ = s.Close()
	snapshots := func() int {
		t.Helper()
		l, err := filepath.Glob(filepath.Join(dir, BackupsDir, "pre-migrate-*"))
		if err != nil {
			t.Fatal(err)
		}
		return len(l)
	}
	had := snapshots()
	stat := diskUsage
	defer func() { diskUsage = stat }()
	diskUsage = func(string) (fsstat.Usage, error) { return fsstat.Usage{Total: 1 << 30, Avail: 5 * 1024}, nil }
	if _, err := openAt(ctx, dir, c, nil); err == nil || !strings.Contains(err.Error(), "not enough free disk space for migration 0089") {
		t.Fatalf("on a full disk: %v", err)
	}
	if n := snapshots(); n != had {
		t.Errorf("%d snapshots, want %d", n, had)
	}
	// A filesystem that reports no size says nothing about its free space.
	diskUsage = func(string) (fsstat.Usage, error) { return fsstat.Usage{}, nil }
	if err := checkRunsRoomAt(ctx, t, dir, 3); err != nil {
		t.Errorf("on a filesystem of size 0: %v", err)
	}
	// The snapshots about to be pruned count as free; those that stay don't.
	diskUsage = func(string) (fsstat.Usage, error) { return fsstat.Usage{Total: 1 << 30, Avail: 5 * 1024}, nil }
	var old []string
	for _, ts := range []string{"20200101T000000Z", "20200102T000000Z"} {
		p := filepath.Join(dir, BackupsDir, "pre-migrate-0001-0002-"+ts+".db")
		if err := os.WriteFile(p, make([]byte, 1<<20), 0o600); err != nil {
			t.Fatal(err)
		}
		old = append(old, p)
	}
	if err := checkRunsRoomAt(ctx, t, dir, 2); err == nil || !strings.Contains(err.Error(), "deleting old pre-migration snapshots") {
		t.Errorf("when no snapshot is to be pruned: %v", err)
	}
	if err := checkRunsRoomAt(ctx, t, dir, 1); err != nil {
		t.Errorf("when an old snapshot is to be pruned: %v", err)
	}
	for _, p := range old {
		if err := os.Remove(p); err != nil {
			t.Fatalf("the check removed a snapshot: %v", err)
		}
	}
	if s, err = openAt(ctx, dir, c, embeddedUpTo(t, "0088")); err != nil {
		t.Fatal(err)
	}
	if got := queryStrings(ctx, t, s, schemaSQL); !slices.Equal(got, schema) {
		t.Errorf("schema after the refusal:\n got %q\nwant %q", got, schema)
	}
	checkRows(ctx, t, s, before)
	_ = s.Close()
	diskUsage = func(string) (fsstat.Usage, error) { return fsstat.Usage{}, fsstat.ErrUnsupported }
	if s, err = openAt(ctx, dir, c, nil); err != nil {
		t.Fatalf("where free space can't be read: %v", err)
	}
	defer s.Close()
	checkMigrated(ctx, t, s, before)
}

// Open gives the check the number of snapshots it keeps: only what it then prunes counts as free.
func TestInquiryRunsMigrationRoomCountsWhatOpenPrunes(t *testing.T) {
	// Not parallel: it replaces diskUsage.
	ctx := context.Background()
	dir, c := filepath.Join(t.TempDir(), "data"), clock.NewFake(time.Unix(1_800_000_000, 0))
	s, err := openAt(ctx, dir, c, embeddedUpTo(t, "0088"))
	if err != nil {
		t.Fatal(err)
	}
	mustExec(ctx, t, s, runRows...)
	_ = s.Close()
	stat := diskUsage
	defer func() { diskUsage = stat }()
	diskUsage = func(string) (fsstat.Usage, error) { return fsstat.Usage{Total: 1 << 30, Avail: 5 * 1024}, nil }
	for _, day := range []string{"01", "02", "03"} {
		if err := os.WriteFile(filepath.Join(dir, BackupsDir, "pre-migrate-0001-0002-202001"+day+"T000000Z.db"), make([]byte, 1<<20), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// With the snapshot of this start there are four.
	if _, err := Open(ctx, Options{DataDir: dir, Clock: c, PreMigrationSnapshots: 4}); err == nil || !strings.Contains(err.Error(), "not enough free disk space") {
		t.Fatalf("when every snapshot is kept: %v", err)
	}
	if s, err = Open(ctx, Options{DataDir: dir, Clock: c, PreMigrationSnapshots: 3}); err != nil {
		t.Fatalf("when the oldest is pruned: %v", err)
	}
	_ = s.Close()
}

// checkRunsRoomAt runs the check on the database in dir, which is at 0088.
func checkRunsRoomAt(ctx context.Context, t *testing.T, dir string, keep int) error {
	t.Helper()
	d, err := sql.Open("sqlite", "file:"+filepath.Join(dir, DBFile))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	return checkRunsRoom(ctx, d, EmbeddedMigrations(), dir, keep, 88)
}

// The room asked for covers what 0089 really takes, WAL and growth of the file, and not much more, for small runs and
// for runs that fill overflow pages badly.
func TestInquiryRunsMigrationRoomEstimate(t *testing.T) {
	// Not parallel: it replaces diskUsage.
	ctx := context.Background()
	stat := diskUsage
	defer func() { diskUsage = stat }()
	for what, c := range map[string]struct{ runs, launch int }{"small": {4000, 200}, "overflow": {1000, 1100}} {
		dir := filepath.Join(t.TempDir(), "data")
		s, err := Open(ctx, Options{DataDir: dir, Migrations: embeddedUpTo(t, "0088")})
		if err != nil {
			t.Fatal(err)
		}
		mustExec(ctx, t, s, runRows[:2]...)
		mustExec(ctx, t, s, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < `+strconv.Itoa(c.runs)+`)
			INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, desired, observed, launch_json, created_at, created_by, ended_at, updated_at)
			SELECT printf('run_%026d', i), 'spc_a', 'nod_1', 1, 'worker', 'dev', 'claude-code', printf('ins_%026d', i), 'stopped', 'exited',
				hex(randomblob(`+strconv.Itoa(c.launch/2)+`)), i, 't', i, i FROM n`)
		// Closing empties the WAL.
		_ = s.Close()
		if s, err = Open(ctx, Options{DataDir: dir, Migrations: embeddedUpTo(t, "0088")}); err != nil {
			t.Fatal(err)
		}
		size := func(name string) int64 {
			fi, err := os.Stat(filepath.Join(dir, name))
			if err != nil {
				return 0
			}
			return fi.Size()
		}
		refusedWith := func(free int64) bool {
			diskUsage = func(string) (fsstat.Usage, error) {
				return fsstat.Usage{Total: 1 << 40, Avail: uint64(free)}, nil //nolint:gosec // a test size
			}
			return checkRunsRoomAt(ctx, t, dir, 3) != nil
		}
		db, wal := size(DBFile), size(DBFile+"-wal")
		// The estimate, to 64 KiB.
		var estimate int64
		for refusedWith(estimate) {
			estimate += 64 << 10
		}
		b, err := fs.ReadFile(EmbeddedMigrations(), runsMigration)
		if err != nil {
			t.Fatal(err)
		}
		up, _, _ := strings.Cut(string(b), "-- +goose Down")
		// The checkpoint writes the copy to the database file and leaves the WAL at its largest.
		mustExec(ctx, t, s, up, "PRAGMA wal_checkpoint(FULL)")
		took := size(DBFile) - db + size(DBFile+"-wal") - wal
		if estimate < took || estimate > took*8/5 {
			t.Errorf("%s runs: asks for %d bytes, the migration took %d", what, estimate, took)
		}
		_ = s.Close()
	}
}

// Goose records 0089 only after its COMMIT: when that record is lost, the next start runs it again and nothing changes.
func TestInquiryRunsMigrationRunsTwice(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir, c := filepath.Join(t.TempDir(), "data"), clock.NewFake(time.Unix(1_800_000_000, 0))
	s, err := openAt(ctx, dir, c, embeddedUpTo(t, "0089"))
	if err != nil {
		t.Fatal(err)
	}
	mustExec(ctx, t, s, runRows...)
	before, schema := dumpRows(ctx, t, s, nil), queryStrings(ctx, t, s, schemaSQL)
	mustExec(ctx, t, s, `DELETE FROM goose_db_version WHERE version_id = 89`)
	_ = s.Close()
	if s, err = openAt(ctx, dir, c, embeddedUpTo(t, "0089")); err != nil {
		t.Fatalf("0089 a second time: %v", err)
	}
	defer s.Close()
	if got := queryStrings(ctx, t, s, schemaSQL); !slices.Equal(got, schema) {
		t.Errorf("schema after the second run:\n got %q\nwant %q", got, schema)
	}
	checkRows(ctx, t, s, before)
}

// A failure anywhere in 0089 leaves the database as it was, and a later start with a working 0089 succeeds.
func TestInquiryRunsMigrationFailure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	good, err := fs.ReadFile(EmbeddedMigrations(), runsMigration)
	if err != nil {
		t.Fatal(err)
	}
	for _, at := range []string{"DROP TABLE runs;", "ALTER TABLE runs_new RENAME", "CREATE INDEX ix_runs_instance", "COMMIT;\n\nPRAGMA"} {
		t.Run(at, func(t *testing.T) {
			t.Parallel()
			dir, c := filepath.Join(t.TempDir(), "data"), clock.NewFake(time.Unix(1_800_000_000, 0))
			s, err := openAt(ctx, dir, c, embeddedUpTo(t, "0088"))
			if err != nil {
				t.Fatal(err)
			}
			mustExec(ctx, t, s, runRows...)
			before, schema := dumpRows(ctx, t, s, nil), queryStrings(ctx, t, s, schemaSQL)
			_ = s.Close()
			if n := strings.Count(string(good), at); n != 1 {
				t.Fatalf("%q is %d times in the migration, want once", at, n)
			}
			broken := embeddedUpTo(t, "0089").(fstest.MapFS)
			broken[runsMigration] = &fstest.MapFile{Data: []byte(strings.Replace(string(good), at, "INSERT INTO no_such_table VALUES (1);\n"+at, 1))}
			if _, err := openAt(ctx, dir, c, broken); err == nil || !strings.Contains(err.Error(), "no_such_table") {
				t.Fatalf("a broken 0089: %v, want the injected error", err)
			}
			if s, err = openAt(ctx, dir, c, embeddedUpTo(t, "0088")); err != nil {
				t.Fatal(err)
			}
			if got := queryStrings(ctx, t, s, schemaSQL); !slices.Equal(got, schema) {
				t.Errorf("schema after the failure:\n got %q\nwant %q", got, schema)
			}
			checkRows(ctx, t, s, before)
			_ = s.Close()
			if s, err = openAt(ctx, dir, c, nil); err != nil {
				t.Fatalf("the migration after a failed one: %v", err)
			}
			defer s.Close()
			checkMigrated(ctx, t, s, before)
		})
	}
}

// TestInquiryRunsMigrationTime measures how long 0089 takes on SPACEMAN_MIGRATION_RUNS runs (such as 100000), each with a
// launch of 4 KiB and a manifest of 2 KiB. Run by hand; it isn't a check.
func TestInquiryRunsMigrationTime(t *testing.T) {
	n, _ := strconv.Atoi(os.Getenv("SPACEMAN_MIGRATION_RUNS"))
	if n == 0 {
		t.Skip("set SPACEMAN_MIGRATION_RUNS to measure")
	}
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "data")
	s, err := Open(ctx, Options{DataDir: dir, Migrations: embeddedUpTo(t, "0088")})
	if err != nil {
		t.Fatal(err)
	}
	mustExec(ctx, t, s, runRows[:2]...)
	mustExec(ctx, t, s, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < `+strconv.Itoa(n)+`)
		INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, desired, observed, launch_json, manifest_json, created_at, created_by, ended_at, updated_at)
		SELECT 'run_' || hex(randomblob(13)), 'spc_a', 'nod_1', 1, 'worker', 'dev', 'claude-code', 'ins_' || (i / 3), 'stopped', 'exited',
			'{"prompt":"' || hex(randomblob(2048)) || '"}', '{"m":"' || hex(randomblob(1024)) || '"}', i, 't', i, i FROM n`,
		`INSERT INTO run_usage (run_id, space_id, source, updated_at) SELECT id, space_id, 'claude_transcript', 1 FROM runs`)
	b, err := fs.ReadFile(EmbeddedMigrations(), runsMigration)
	if err != nil {
		t.Fatal(err)
	}
	up, _, _ := strings.Cut(string(b), "-- +goose Down")
	start := time.Now()
	mustExec(ctx, t, s, up)
	took := time.Since(start)
	if got := queryInt(ctx, t, s, `SELECT count(*) FROM runs`); got != n {
		t.Errorf("%d runs after the migration, want %d", got, n)
	}
	t.Logf("0089 on %d runs: %s", n, took.Round(time.Millisecond))
	_ = s.Close()
}
