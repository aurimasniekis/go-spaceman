package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	rt "github.com/aurimasniekis/go-spaceman/internal/runner/runnertest"
)

// smallScanBudget makes one scan pass read at most n bytes for the test.
func smallScanBudget(t *testing.T, n int64) {
	t.Helper()
	old := limitScanMax
	limitScanMax = n
	t.Cleanup(func() { limitScanMax = old })
}

// v348Limit is a weekly limit record as Claude Code 2.1.348 writes it when the first request of a resumed session is
// refused (docs/contracts/harnesses.md, "Usage limits on 2.1.348"): the top-level keys seen on a node, placeholders
// only. superseding adds supersedesLimitRefusals, which the refusals after the first carry.
func v348Limit(t *testing.T, reset, at time.Time, superseding bool) string {
	t.Helper()
	var r map[string]any
	if err := json.Unmarshal([]byte(rt.LimitRecord(proto.LimitSevenDay, reset, at)), &r); err != nil {
		t.Fatal(err)
	}
	for _, q := range []map[string]any{r["quotaLimits"].(map[string]any), r["apiErrorParams"].(map[string]any)["rate_limit_info"].(map[string]any)} {
		q["overageDisabledReason"] = "out_of_credits"
	}
	r["quotaLimits"].(map[string]any)["upgradePaths"] = []string{"upgrade_plan", "overage"}
	for k, v := range map[string]any{"parentUuid": "00000000-0000-4000-8000-000000000001", "isSidechain": false,
		"uuid": "00000000-0000-4000-8000-000000000002", "apiErrorType": "rate_limit_error", "perTurnEffort": "medium",
		"failedResponseHadNoToolCall": true, "madeBy": "other", "session_id": "00000000-0000-4000-8000-000000000000",
		"userType": "external", "entrypoint": "cli", "cwd": "/work", "sessionId": "00000000-0000-4000-8000-000000000000",
		"version": "2.1.348", "gitBranch": "main", "slug": "placeholder", "dataFlowOn": true} {
		r[k] = v
	}
	if superseding {
		r["supersedesLimitRefusals"] = []string{"00000000-0000-4000-8000-000000000002"}
	}
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A pass that stops at the budget with more of the file left says so and the next pass goes on from its offset; a pass
// that reads to the end, or one that cannot move forward (a wrap-up turn longer than the budget), does not.
func TestLimitScanPassesOverBudget(t *testing.T) {
	at := ago(time.Hour)
	reset := at.Add(30 * time.Hour).Truncate(time.Second)
	var lines []string
	for range 40 {
		lines = append(lines, rt.TypedRecord(at), rt.AssistantRecord("m", at))
	}
	path := writeTranscript(t, append(lines, rt.LimitRecord(proto.LimitSevenDay, reset, at))...)
	fi, _ := os.Stat(path)
	smallScanBudget(t, fi.Size()/3)

	lim, passes := runLimit{}, 0
	for {
		p, err := scanLimit(path, lim, false, limitNow, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		passes++
		if p.lim.Offset <= lim.Offset && p.more {
			t.Fatalf("pass %d asks for more without moving: %d -> %d", passes, lim.Offset, p.lim.Offset)
		}
		lim = p.lim
		if !p.more {
			break
		}
		if passes > 10 {
			t.Fatal("too many passes")
		}
	}
	if passes < 3 || lim.Offset != fi.Size() || lim.Kind != proto.LimitSevenDay || lim.ResetsAt == nil || !lim.ResetsAt.Equal(reset) {
		t.Fatalf("after %d passes: %+v (size %d)", passes, lim, fi.Size())
	}

	// A wrap-up note followed by a turn longer than the budget: the pass restarts at the note and makes no progress, so
	// it does not ask for another pass (which would read the same bytes forever).
	grace := []string{rt.WrapUpRecord(at)}
	for range 80 {
		grace = append(grace, rt.AssistantRecord("grace", at))
	}
	wrap := writeTranscript(t, grace...)
	p, err := scanLimit(wrap, runLimit{}, false, limitNow, time.Time{})
	if err != nil || p.lim.Kind != proto.LimitUnknown || p.lim.Offset != 0 || p.more {
		t.Fatalf("wrap-up over the budget: %+v more=%v %v", p.lim, p.more, err)
	}
}

// Regression (operator report, Claude Code 2.1.348): a control run resumed a long session, its first request was
// refused with a weekly limit, Claude Code showed its limit dialog (no idle status, so no scan on a turn's end), and the
// run was killed and relaunched into the same account, again and again. Every new run starts its scan at offset 0, so
// it reads the whole session history first; one pass reads at most limitScanMax, and the scans such a run gets (the one
// at the end of the run included) stopped before the limit record. A scan now reads on to the end in passes.
func TestUsageLimitFoundPastLongResumedHistory(t *testing.T) {
	for _, final := range []bool{false, true} {
		name := map[bool]string{false: "idle scan", true: "scan at run end"}[final]
		t.Run(name, func(t *testing.T) {
			old := limitSettle
			limitSettle = time.Hour // only the scans the test makes
			t.Cleanup(func() { limitSettle = old })
			dir := t.TempDir()
			a, _ := ccAgent(t, dir, nil, nil)
			fc := newWSCentral(t, proto.MinorUsageLimit)
			clk := clock.NewFake(time.Now().UTC().Truncate(time.Second))
			startAgent(t, a, fc, clk)
			fc.next(t, proto.TypeHello)

			runID := "run_limit_resumed_" + map[bool]string{false: "idle", true: "end"}[final]
			ccLaunch(a, runID)
			row := getRun(t, a, runID)
			launched := time.UnixMicro(row.CreatedAt).UTC()
			transcript := filepath.Join(dir, "spaces", "cc", "instances", "ins_cc", "claude", "projects", "-work", row.SessionID+".jsonl")
			if err := os.MkdirAll(filepath.Dir(transcript), 0o700); err != nil {
				t.Fatal(err)
			}
			// The session's history, written by earlier runs.
			before := launched.Add(-time.Hour).Truncate(time.Second)
			var history []string
			for range 200 {
				history = append(history, rt.TypedRecord(before), rt.AssistantRecord("m", before))
			}
			if err := rt.AppendTranscript(transcript, history...); err != nil {
				t.Fatal(err)
			}
			fi, err := os.Stat(transcript)
			if err != nil {
				t.Fatal(err)
			}
			smallScanBudget(t, fi.Size()/4)
			// This run: the wake prompt, refused at once with the weekly limit, then a second refusal.
			at := launched.Add(time.Second).Truncate(time.Second)
			reset := at.Add(34 * time.Hour).Truncate(time.Second)
			if err := rt.AppendTranscript(transcript, rt.TypedRecord(at), v348Limit(t, reset, at, false),
				rt.TypedRecord(at.Add(time.Minute)), v348Limit(t, reset, at.Add(time.Minute), true)); err != nil {
				t.Fatal(err)
			}

			if !a.limitScan(context.Background(), runID, final) {
				t.Fatal("the transcript was not read")
			}
			got := getRun(t, a, runID).Limit
			end, _ := os.Stat(transcript)
			if got.Kind != proto.LimitSevenDay || got.ResetsAt == nil || !got.ResetsAt.Equal(reset) || got.Offset != end.Size() {
				t.Fatalf("one scan of a resumed session left %+v (transcript %d bytes), want seven_day until %v read to the end",
					got, end.Size(), reset)
			}
			rs := fc.collectAtLeast(t, runID, 1, 300*time.Millisecond)
			if len(rs) == 0 {
				t.Fatal("the limit was not reported")
			}
			wantOpen(t, name, rs[len(rs)-1], proto.LimitSevenDay, reset, at)
			if n := strings.Count(string(mustJSON(t, rs)), rt.TranscriptMarker); n != 0 {
				t.Fatalf("a report carries transcript text")
			}
		})
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
