package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pressly/goose/v3"

	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/runner"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// ADR-0127: the journal keeps the hash of a launched run's token and never the token, a new agent on the same journal
// authenticates the run by it, and the hash is gone once the run ended.
func TestRunTokenHashJournaled(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a, f := ccAgent(t, dir, nil, nil)
	const runID, token = "run_token", "spaceman_rn_secret-of-this-run"
	a.launch(ctx, proto.Command{CommandID: "cmd_token", Kind: proto.CmdLaunch, SpaceID: ccSpace, RunID: runID, Generation: 1},
		proto.LaunchPayload{Harness: "claude-code", Kind: "worker", Role: "implementor", InstanceID: "ins_cc", Prompt: "hello", RunToken: token})
	row := getRun(t, a, runID)
	want := sha256.Sum256([]byte(token))
	if row.State != proto.RunRunning || !bytes.Equal(row.TokenHash, want[:]) {
		t.Fatalf("run %s (%s), token hash %x", row.State, row.Error, row.TokenHash)
	}
	hashed := false
	if err := filepath.WalkDir(filepath.Join(dir, "journal"), func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		b, err := os.ReadFile(p)
		if bytes.Contains(b, []byte(token)) {
			t.Errorf("%s holds the run token", d.Name())
		}
		hashed = hashed || bytes.Contains(b, want[:])
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if !hashed {
		t.Fatal("the hash was not found in the journal's files: the search for the token proves nothing")
	}

	a2 := New(a.j, a.o)
	call := func(run, tok string) bridgeResponse {
		return a2.bridgeCall(ctx, bridgeRequest{Run: run, Token: tok, Tool: "whoami"})
	}
	if res := call(runID, token); !res.OK {
		t.Fatalf("the adopted run's call: %+v", res)
	}
	ccLaunch(a, "run_tokenless")
	for _, c := range [][2]string{{runID, "spaceman_rn_other"}, {runID, ""}, {runID, string(want[:])}, {"run_tokenless", ""}, {"run_tokenless", token}, {"run_unknown", token}} {
		if res := call(c[0], c[1]); res.OK || res.Error != "unauthenticated run" {
			t.Errorf("%s with token %q: %+v", c[0], c[1], res)
		}
	}

	f.Exit(row.TerminalID, 0, "exited")
	p, err := f.Get(ctx, row.TerminalID)
	if err != nil {
		t.Fatal(err)
	}
	a.observe(ctx, row, *p, false)
	if r := getRun(t, a, runID); !ended(r.State) || len(r.TokenHash) != 0 {
		t.Fatalf("ended run %s keeps token hash %x", r.State, r.TokenHash)
	}
	if res := call(runID, token); res.OK {
		t.Fatal("an ended run's token still works")
	}
	// A launch that a stop overtook does not bring the hash back.
	if err := a.rememberRunToken(ctx, runID, token); err != nil {
		t.Fatal(err)
	}
	if r := getRun(t, a, runID); len(r.TokenHash) != 0 {
		t.Fatal("an ended run got a token hash")
	}
}

// killCounter counts the runner's interrupts, to tell the kill policy from interrupt.
type killCounter struct {
	runner.Runner
	interrupts int
}

func (k *killCounter) Interrupt(ctx context.Context, id string) (string, error) {
	k.interrupts++
	return k.Runner.Interrupt(ctx, id)
}

// ADR-0127, SM-NODE-007: an agent restarted while central is away enforces the lease as granted. The run lives on past
// the lease's expiry until the grace is over, and then the space's own policy (kill) ends it.
func TestRestartedAgentKeepsPolicyAndGrace(t *testing.T) {
	a, f := ccAgent(t, t.TempDir(), nil, nil)
	clk := clock.NewFake(time.Now().UTC().Truncate(time.Second))
	a.o.Clock = clk
	space, runID := ids.New(ids.Space), ids.New(ids.Run)
	a.grant(context.Background(), proto.LeaseGrant{SpaceID: space, Generation: 1, ExpiresAt: clk.Now().Add(time.Minute), Workdir: "adopt",
		DisconnectPolicy: "kill", Grace: 2 * time.Minute})
	a.launch(context.Background(), proto.Command{CommandID: ids.New(ids.Command), Kind: proto.CmdLaunch, SpaceID: space, RunID: runID, Generation: 1},
		proto.LaunchPayload{Harness: "claude-code", Kind: "worker", Role: "implementor", InstanceID: "ins_cc", Prompt: "hello"})
	term := getRun(t, a, runID).TerminalID
	live := func() bool {
		p, err := f.Get(context.Background(), term)
		return err == nil && p.State == runner.StateLive
	}
	if !live() {
		t.Fatal("the run did not start")
	}

	o := a.o
	k := &killCounter{Runner: f}
	o.Runner = k
	a2 := New(a.j, o)
	a2.mem.base = context.Background()
	t.Cleanup(func() { a2.drain(10 * time.Second) })
	t.Cleanup(a2.stopRecorders)
	if err := a2.loadLeases(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, want := a2.leases[space], a.leases[space]; got != want {
		t.Fatalf("lease after the restart %+v, want %+v", got, want)
	}

	clk.Advance(2 * time.Minute) // past the expiry, within the grace
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); a2.enforce(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	// enforce takes a wake only after a whole pass, so once the second send is through, one pass is over.
	a2.wake <- struct{}{}
	a2.wake <- struct{}{}
	if _, ok := a2.lease(space, 1); !ok || !live() {
		t.Fatal("the run was stopped within the grace")
	}

	clk.Advance(time.Minute)
	a2.wake <- struct{}{}
	waitFor(t, "the run killed after the grace", func() bool { return !live() })
	if k.interrupts != 0 {
		t.Fatal("the run was interrupted, want the space's kill policy")
	}
}

// ADR-0127, SM-NODE-007: a renewed grant replaces the journaled lease, so a restarted agent enforces the policy and
// grace central granted last, not the first ones.
func TestRenewedLeaseGrantIsJournaled(t *testing.T) {
	a, _ := ccAgent(t, t.TempDir(), nil, nil)
	ctx := context.Background()
	space := ids.New(ids.Space)
	expires := time.Now().UTC().Truncate(time.Second).Add(time.Minute)
	for _, g := range []proto.LeaseGrant{
		{SpaceID: space, Generation: 1, ExpiresAt: expires, Workdir: "adopt", DisconnectPolicy: "interrupt", Grace: 2 * time.Minute},
		{SpaceID: space, Generation: 1, ExpiresAt: expires.Add(time.Minute), Workdir: "adopt", DisconnectPolicy: "kill", Grace: 30 * time.Second},
	} {
		a.grant(ctx, g)
		a2 := New(a.j, a.o)
		if err := a2.loadLeases(ctx); err != nil {
			t.Fatal(err)
		}
		want := leaseRow{SpaceID: g.SpaceID, Generation: g.Generation, ExpiresAt: g.ExpiresAt, Workdir: g.Workdir,
			DisconnectPolicy: g.DisconnectPolicy, Grace: g.Grace}
		if got := a2.leases[space]; got != want {
			t.Fatalf("journaled lease %+v, want %+v", got, want)
		}
	}
}

// A journal that cannot be read is logged, without the token; an unknown run is an ordinary refusal and is not.
func TestBridgeCallLogsJournalReadError(t *testing.T) {
	a, _ := ccAgent(t, t.TempDir(), nil, nil)
	ctx := context.Background()
	var logs bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logs, nil))
	const token = "spaceman_rn_secret-of-this-run"
	call := func() {
		t.Helper()
		res := a.bridgeCall(ctx, bridgeRequest{Run: "run_unreadable", Token: token, Tool: "whoami"})
		if res.OK || res.Error != "unauthenticated run" {
			t.Fatalf("%+v", res)
		}
	}
	call()
	if logs.Len() != 0 {
		t.Fatalf("an unknown run was logged: %s", logs.String())
	}
	if err := a.j.s.W().TxNamed(ctx, "test.break_runs", func(tx *store.Tx) error {
		_, err := tx.SQL.ExecContext(ctx, `ALTER TABLE runs RENAME TO runs_gone`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	call()
	if got := logs.String(); !strings.Contains(got, "journal run for a bridge call") || !strings.Contains(got, "run_unreadable") ||
		strings.Contains(got, token) {
		t.Fatalf("log: %q", got)
	}
}

// Journal migration 0012: rows of an older agent keep what a restarted agent assumed before it.
func TestJournalAdoptionMigration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	d, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "journal.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	sub, err := fs.Sub(migrationFS, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	p, err := goose.NewProvider(goose.DialectSQLite3, d, sub, goose.WithDisableGlobalRegistry(true))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.UpTo(ctx, 11); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ExecContext(ctx, `INSERT INTO runs (run_id, space_id, generation, kind, role, harness, instance_id, terminal_name, desired, state, created_at, updated_at)
		VALUES ('run_1', 'spc_1', 1, 'worker', 'w', 'claude-code', 'ins_1', 'sm-run_1', 'running', 'running', 0, 0);
		INSERT INTO leases (space_id, generation, expires_at, workdir, updated_at) VALUES ('spc_1', 1, 5, 'one', 0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := p.UpTo(ctx, 12); err != nil {
		t.Fatal(err)
	}
	var hash []byte
	var state, policy string
	var grace int64
	if err := d.QueryRowContext(ctx, `SELECT token_hash, state, disconnect_policy, grace FROM runs JOIN leases USING (space_id)`).Scan(&hash, &state, &policy, &grace); err != nil {
		t.Fatal(err)
	}
	if len(hash) != 0 || state != "running" || policy != "interrupt" || grace != 0 {
		t.Fatalf("migrated rows: hash %x, state %q, policy %q, grace %d", hash, state, policy, grace)
	}
}
