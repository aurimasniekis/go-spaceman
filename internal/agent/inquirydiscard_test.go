package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/runner"
	"github.com/aurimasniekis/go-spaceman/internal/runner/runnertest"
)

// left makes what an inquiry run leaves: the MCP log under its home, its transcript and its recording.
func left(t *testing.T, a *Agent, runID string, age time.Duration) (folder, recording string) {
	t.Helper()
	folder, recording = a.inquiryRoot(runID), a.RecordingDir(runID)
	for _, p := range []string{
		filepath.Join(folder, "home", ".cache", "claude-cli-nodejs", "-work", "mcp-logs-spaceman", "1.jsonl"),
		filepath.Join(folder, "config", "projects", "-work", "t.jsonl"),
		filepath.Join(recording, "segment"),
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("the question"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	at := time.Now().Add(-age)
	for _, root := range []string{folder, recording} {
		var all []string
		_ = filepath.WalkDir(root, func(p string, _ os.DirEntry, _ error) error { all = append(all, p); return nil })
		for _, p := range all {
			if err := os.Chtimes(p, at, at); err != nil {
				t.Fatal(err)
			}
		}
	}
	return folder, recording
}

func there(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// journal records an inquiry run of the space in the given state.
func journal(t *testing.T, a *Agent, runID, spaceID, state string) {
	t.Helper()
	r := runRow{RunID: runID, SpaceID: spaceID, Generation: 1, Kind: proto.KindInquiry, TerminalName: RunName(runID), InstanceID: ids.New(ids.Instance)}
	if err := a.j.insertRun(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	r = getRun(t, a, runID)
	r.State = state
	if err := a.j.updateRun(context.Background(), r); err != nil {
		t.Fatal(err)
	}
}

// SM-INQ-020: a node deletes what an inquiry run left after 30 days, without central: also the MCP logs, and also when
// its journal no longer knows the run. A run that has not ended keeps everything.
func TestSweepInquiries(t *testing.T) {
	a := restartableAgent(t, t.TempDir())
	old, young, live, forgotten := ids.New(ids.Run), ids.New(ids.Run), ids.New(ids.Run), ids.New(ids.Run)
	for id, state := range map[string]string{old: proto.RunExited, young: proto.RunExited, live: proto.RunRunning} {
		journal(t, a, id, ids.New(ids.Space), state)
	}
	day := 24 * time.Hour
	want := map[string]bool{old: false, young: true, live: true, forgotten: false}
	folders, recordings := map[string]string{}, map[string]string{}
	for id := range want {
		age := 31 * day
		if id == young {
			age = 29 * day
		}
		folders[id], recordings[id] = left(t, a, id, age)
	}
	a.sweepInquiries(context.Background())
	for id, kept := range want {
		if there(folders[id]) != kept {
			t.Errorf("folder of %s: kept %v, want %v", id, !kept, kept)
		}
		// The journal's time of the old run is now, so its recording goes with its folder, not before.
		if there(recordings[id]) != kept {
			t.Errorf("recording of %s: kept %v, want %v", id, !kept, kept)
		}
	}
}

// SM-INQ-020: a folder the sweep cannot read is kept, and said so.
func TestSweepInquiriesUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads anything")
	}
	a := restartableAgent(t, t.TempDir())
	var logs bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&logs, nil))
	folder, _ := left(t, a, ids.New(ids.Run), 31*24*time.Hour)
	locked := filepath.Join(folder, "config")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	a.sweepInquiries(context.Background())
	if !there(folder) || !strings.Contains(logs.String(), "cannot be read") {
		t.Fatalf("kept %v, log %q", there(folder), logs.String())
	}
}

// SM-INQ-020: what a purged space's inquiries left goes at once, however new, and nothing else does.
func TestInquiryDiscard(t *testing.T) {
	a := restartableAgent(t, t.TempDir())
	space, run, other := ids.New(ids.Space), ids.New(ids.Run), ids.New(ids.Run)
	folder, recording := left(t, a, run, 0)
	kept, _ := left(t, a, other, 0)
	journal(t, a, other, ids.New(ids.Space), proto.RunExited)
	journal(t, a, run, space, proto.RunRunning)
	payload, _ := json.Marshal(proto.InquiryDiscardPayload{RunIDs: []string{run, other, "../escape"}})
	c := proto.Command{CommandID: ids.New(ids.Command), Kind: proto.CmdInquiryDiscard, SpaceID: space, Generation: 1, IdempotencyKey: "inquiry-discard:" + run, Payload: payload}
	a.command(context.Background(), c)
	a.drain(10 * time.Second)
	if there(folder) || there(recording) || !there(kept) {
		t.Fatalf("folder %v, recording %v, another space's folder %v", there(folder), there(recording), there(kept))
	}
	if r := getRun(t, a, run); !ended(r.State) {
		t.Errorf("the run is %s", r.State)
	}
}

// stuckRunner is a core whose kill fails while stuck is set. The switch is atomic and the agent's runner never changes:
// the recorder that a stop starts reads it from its own goroutine.
type stuckRunner struct {
	*runnertest.Fake
	stuck *atomic.Bool
}

func (s stuckRunner) Kill(ctx context.Context, id string) (*runner.Process, error) {
	if s.stuck.Load() {
		return nil, errors.New("no")
	}
	return s.Fake.Kill(ctx, id)
}

// SM-INQ-020: a discard that leaves something is not reported as done, so that central sends it again. A program that
// could not be killed keeps its folders.
func TestInquiryDiscardFails(t *testing.T) {
	for name, stuck := range map[string]bool{"removal": false, "kill": true} {
		t.Run(name, func(t *testing.T) {
			a := restartableAgent(t, t.TempDir())
			f, broken := runnertest.New(), &atomic.Bool{}
			a.o.Runner = stuckRunner{f, broken}
			space, run := ids.New(ids.Space), ids.New(ids.Run)
			folder, _ := left(t, a, run, 0)
			journal(t, a, run, space, proto.RunExited)
			locked := filepath.Join(folder, "config")
			if stuck {
				p, err := f.Start(context.Background(), runner.Spec{Name: RunName(run), Argv: []string{"/bin/true"}})
				if err != nil {
					t.Fatal(err)
				}
				r := getRun(t, a, run)
				r.State, r.TerminalID = proto.RunRunning, p.ID
				if err := a.j.updateRun(context.Background(), r); err != nil {
					t.Fatal(err)
				}
				broken.Store(true)
			} else {
				if os.Geteuid() == 0 {
					t.Skip("root removes anything")
				}
				if err := os.Chmod(locked, 0o500); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
			}
			payload, _ := json.Marshal(proto.InquiryDiscardPayload{RunIDs: []string{run}})
			c := proto.Command{CommandID: ids.New(ids.Command), Kind: proto.CmdInquiryDiscard, SpaceID: space, Generation: 1, IdempotencyKey: "inquiry-discard:" + run, Payload: payload}
			state := func() (s string) {
				t.Helper()
				if err := a.j.s.ReadDB().QueryRow(`SELECT state FROM commands WHERE id = ?`, c.CommandID).Scan(&s); err != nil {
					t.Fatal(err)
				}
				return s
			}
			a.command(context.Background(), c)
			a.bg.Wait()
			if got := state(); got == "done" || !there(folder) {
				t.Fatalf("command %s, folder kept %v", got, there(folder))
			}
			// The re-send finishes once the cause is gone.
			if stuck {
				broken.Store(false)
			} else if err := os.Chmod(locked, 0o700); err != nil {
				t.Fatal(err)
			}
			a.command(context.Background(), c)
			a.bg.Wait()
			if got := state(); got != "done" || there(folder) {
				t.Fatalf("after the re-send: command %s, folder kept %v", got, there(folder))
			}
		})
	}
}
