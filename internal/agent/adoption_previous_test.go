package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/runner"
	"github.com/aurimasniekis/go-spaceman/internal/runner/runnertest"
)

// goldenWithoutTokenHash are the releases that journaled neither run token hashes nor the lease's policy and grace
// (before journal migration 0012).
var goldenWithoutTokenHash = map[string]bool{"v0.1.29": true}

// openGolden restores a golden data directory and its live terminals, and returns an agent of the current code on it.
func openGolden(t *testing.T, golden string) (*Agent, *runnertest.Fake, map[string]string) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	read := func(p string) string {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		return strings.ReplaceAll(string(b), goldenDirPattern, dir)
	}
	data := filepath.Join(golden, "data")
	if err := filepath.WalkDir(data, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(data, p)
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(dir, rel), 0o700)
		}
		return os.WriteFile(filepath.Join(dir, rel), []byte(read(p)), 0o600)
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "journal"), 0o700); err != nil {
		t.Fatal(err)
	}
	d, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "journal", "spaceman.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = d.ExecContext(ctx, read(filepath.Join(golden, "journal.sql")))
	if cerr := d.Close(); err != nil || cerr != nil {
		t.Fatal(err, cerr)
	}

	var terms []goldenTerminal
	if err := json.Unmarshal([]byte(read(filepath.Join(golden, "terminals.json"))), &terms); err != nil {
		t.Fatal(err)
	}
	f := runnertest.New()
	byName := map[string]string{}
	for _, s := range terms {
		p, err := f.Start(ctx, runner.Spec{Name: s.Name, Argv: s.Argv, Cwd: s.Cwd, Env: s.Env, Labels: s.Labels, Parent: byName[s.Parent]})
		if err != nil {
			t.Fatal(err)
		}
		byName[s.Name] = p.ID
	}

	j, err := OpenJournal(ctx, filepath.Join(dir, "journal"), nil, clock.NewFake(goldenNow))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = j.Close() })
	a := New(j, goldenOptions(dir, f))
	a.mem.base = ctx
	t.Cleanup(a.stopRecorders)
	t.Cleanup(func() { a.drain(10 * time.Second) })
	return a, f, byName
}

// SM-NODE-009, ADR-0127: the current agent opens the data directory each golden release left, adopts its live runs
// without starting, stopping or losing any, and serves and stops them. This is the adoption contract
// (docs/contracts/adoption.md): when it fails, runs of that release would be lost by the upgrade.
func TestAdoptsRunsOfPreviousReleases(t *testing.T) {
	dirs, err := filepath.Glob(filepath.Join("testdata", "adoption", "v*"))
	if err != nil || len(dirs) == 0 {
		t.Fatalf("no golden data directories (%v)", err)
	}
	for _, golden := range dirs {
		version := filepath.Base(golden)
		t.Run(version, func(t *testing.T) {
			ctx := context.Background()
			hashless := goldenWithoutTokenHash[version]
			a, f, byName := openGolden(t, golden)
			starts := f.StartCount()
			if err := a.loadLeases(ctx); err != nil {
				t.Fatal(err)
			}
			if err := a.reconcileRunner(ctx); err != nil {
				t.Fatal(err)
			}

			want := leaseRow{SpaceID: goldenSpace, Generation: 3, ExpiresAt: goldenNow.Add(time.Minute), Workdir: "golden", DisconnectPolicy: "kill", Grace: 2 * time.Minute}
			if hashless {
				want.DisconnectPolicy, want.Grace = "interrupt", 0
			}
			if got := a.leases[goldenSpace]; got != want {
				t.Errorf("lease %+v, want %+v", got, want)
			}
			for _, id := range []string{goldenClaudeRun, goldenCodexRun} {
				if r := getRun(t, a, id); r.State != proto.RunRunning || r.TerminalID == "" || r.TerminalID != byName[RunName(id)] || !terminalLive(t, f, r.TerminalID) {
					t.Fatalf("%s: %s on terminal %q, want running on %q", id, r.State, r.TerminalID, byName[RunName(id)])
				}
			}
			if r := getRun(t, a, goldenEndedRun); r.State != proto.RunExited {
				t.Errorf("the ended run is %s", r.State)
			}

			// The space's lease guard is recognised, and it and the current one agree on the lease file.
			if g, err := a.ensureGuard(ctx, goldenSpace); err != nil || g != byName[GuardName(goldenSpace)] {
				t.Errorf("guard %q (%v), want the running one", g, err)
			}
			if f.StartCount() != starts {
				t.Errorf("adoption started %d programs", f.StartCount()-starts)
			}
			var lf map[string]any
			b, err := os.ReadFile(a.leaseFile(goldenSpace))
			if err != nil || json.Unmarshal(b, &lf) != nil {
				t.Fatalf("lease file %q: %v", b, err)
			}
			if lf["valid_until"] != goldenNow.Add(3*time.Minute+guardSlack).Format(time.RFC3339) {
				t.Errorf("lease file %s", b)
			}
			stopped, cancel := context.WithCancel(ctx)
			cancel()
			if err := LeaseGuard(stopped, a.leaseFile(goldenSpace), func() time.Time { return goldenNow }); err != nil {
				t.Errorf("a valid lease file: %v", err)
			}
			if err := LeaseGuard(stopped, a.leaseFile(goldenSpace), func() time.Time { return goldenNow.Add(time.Hour) }); err == nil {
				t.Error("an expired lease file passes")
			}

			// The bridge requests, as the helpers of a running program send them (they keep their binary).
			call := func(id, tool, args string) (out map[string]any) {
				t.Helper()
				c, s := net.Pipe()
				defer c.Close()
				go a.serveBridgeConn(ctx, s)
				_ = c.SetDeadline(time.Now().Add(10 * time.Second))
				if _, err := c.Write([]byte(`{"run":"` + id + `","token":"` + goldenToken + id + `","tool":"` + tool + `","args":` + args + "}\n")); err != nil {
					t.Fatal(err)
				}
				if err := json.NewDecoder(c).Decode(&out); err != nil {
					t.Fatal(err)
				}
				return out
			}
			if hashless {
				// Known and documented: nothing can authenticate a run whose token hash was never journaled.
				if res := call(goldenClaudeRun, "whoami", "null"); res["ok"] != false || res["error"] != "unauthenticated run" {
					t.Errorf("whoami without a journaled hash: %v", res)
				}
				if err := a.rememberRunToken(ctx, goldenClaudeRun, goldenToken+goldenClaudeRun); err != nil { // to check the messages
					t.Fatal(err)
				}
			}
			res := call(goldenClaudeRun, "whoami", "null")
			if who, _ := res["result"].(map[string]any); res["ok"] != true || who["run_id"] != goldenClaudeRun || who["space_id"] != goldenSpace || who["role"] != "implementor" {
				t.Errorf("whoami: %v", res)
			}
			for tool, args := range map[string]string{"ping": "null", "hook.stop_failure": `{"error":"overloaded"}`, "hook.statusline": `{"model_id":"model-x"}`} {
				if res := call(goldenClaudeRun, tool, args); res["ok"] != true {
					t.Errorf("%s: %v", tool, res)
				}
			}

			// Stop works, and only on the run it is for.
			a.stop(ctx, goldenClaudeRun, "interrupt", time.Second, "test")
			if r := getRun(t, a, goldenClaudeRun); r.State != proto.RunExited || terminalLive(t, f, r.TerminalID) {
				t.Errorf("stopped run is %s", r.State)
			}
			if r := getRun(t, a, goldenCodexRun); r.State != proto.RunRunning {
				t.Errorf("the other run is %s", r.State)
			}
		})
	}
}
