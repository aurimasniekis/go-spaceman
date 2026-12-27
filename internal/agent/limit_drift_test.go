package agent

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
	rt "github.com/aurimasniekis/go-spaceman/internal/runner/runnertest"
)

// v332 returns a record with the fields Claude Code 2.1.332 writes next to the ones the scan reads
// (docs/contracts/harnesses.md, "Usage limits on 2.1.332"), placeholders only.
func v332(t *testing.T, rec string, extra map[string]any) string {
	t.Helper()
	var r map[string]any
	if err := json.Unmarshal([]byte(rec), &r); err != nil {
		t.Fatal(err)
	}
	r["version"] = "2.1.332"
	for k, v := range map[string]any{"entrypoint": "cli", "userType": "external", "cwd": "/work", "gitBranch": "main",
		"isSidechain": false, "uuid": "00000000-0000-4000-8000-000000000001", "parentUuid": nil} {
		r[k] = v
	}
	for k, v := range extra {
		r[k] = v
	}
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// informational332 is an auto-continue informational record as 2.1.332 writes it; the scan never reads its wording.
func informational332(content string, at time.Time) string {
	b, _ := json.Marshal(map[string]any{"type": "system", "subtype": "informational", "level": "notice", "isMeta": false,
		"content": content + " · " + rt.TranscriptMarker, "timestamp": at.UTC().Format(time.RFC3339Nano), "version": "2.1.332"})
	return string(b)
}

// The record shapes seen on Claude Code 2.1.332 transcripts on a SpaceMan node (2026-11-30): the error record gained
// apiErrorType, madeBy, perTurnEffort, dataFlowOn and session_id, quotaLimits gained the lowPriority* keys, the arm record
// reads "set to continue automatically", and a cancel record follows SpaceMan's interrupt. None of it changes what the
// scan finds: the typed fields it reads are unchanged.
func TestLimitParserClaude2_1_332(t *testing.T) {
	h := time.Hour
	at := ago(2 * h)
	reset := at.Add(3 * h).Truncate(time.Second)
	limit := v332(t, rawLimit(t, at, func(r map[string]any) {
		q := r["quotaLimits"].(map[string]any)
		q["resetsAt"] = reset.Unix()
		q["lowPriorityOffer"] = nil
		q["lowPriorityMaxWaitSeconds"] = 0
		q["lowPriorityRetryAfterSeconds"] = 0
		r["apiErrorParams"].(map[string]any)["rate_limit_info"].(map[string]any)["resetsAt"] = reset.Unix()
	}), map[string]any{"apiErrorType": "rate_limit_error", "madeBy": "other", "perTurnEffort": "medium", "dataFlowOn": true,
		"failedResponseHadNoToolCall": true, "session_id": "00000000-0000-4000-8000-000000000000"})

	errorPath := writeTranscript(t, v332(t, rt.TypedRecord(at), nil), limit,
		informational332("Usage limit reached · set to continue automatically at <t>", at),
		informational332("Automatic continue cancelled · /rate-limit-options to wait again", at.Add(2*time.Second)))
	p, err := scanLimit(errorPath, runLimit{}, false, limitNow, time.Time{})
	if err != nil || p.lim.Kind != proto.LimitFiveHour || p.lim.ResetsAt == nil || !p.lim.ResetsAt.Equal(reset) || p.skipped != 0 {
		t.Fatalf("error path on 2.1.332: %+v %v", p, err)
	}

	wrap := at.Add(10 * time.Minute)
	wrapPath := writeTranscript(t, v332(t, rt.TypedRecord(wrap), nil), v332(t, rt.WrapUpRecord(wrap), nil),
		v332(t, rt.AssistantRecord("m1", wrap.Add(time.Second)), map[string]any{"madeBy": "model", "perTurnEffort": "medium"}),
		informational332("Usage limit reached · set to continue automatically at <t>", wrap.Add(2*time.Second)))
	p, err = scanLimit(wrapPath, runLimit{}, false, limitNow, time.Time{})
	if err != nil || p.lim.Kind != proto.LimitUnknown || p.lim.Since == nil {
		t.Fatalf("wrap-up path on 2.1.332: %+v %v", p, err)
	}
	// The reset fires: the reset notice, the auto-continuation turn, its release note and a reply clear it.
	cont := wrap.Add(2 * h)
	appendRaw(t, wrapPath, strings.Join([]string{informational332("Usage limit reset · Continuing automatically", cont),
		v332(t, rt.AutoContinueRecord(cont), nil), v332(t, rt.ReleaseRecord(cont), nil),
		v332(t, rt.AssistantRecord("m2", cont.Add(time.Second)), map[string]any{"madeBy": "model"})}, "\n")+"\n")
	q, err := scanLimit(wrapPath, p.lim, false, limitNow, time.Time{})
	if err != nil || q.lim.Kind != "" || q.lim.Since == nil {
		t.Fatalf("auto-continuation on 2.1.332 did not clear: %+v %v", q, err)
	}
}

// A StopFailure with error rate_limit whose transcript the scan reads but finds no limit record it recognises (here: a newer
// Claude Code that renamed apiError) is logged as a warning, so a drift of the format does not stop detection silently.
// A recognised record opens the limit and logs nothing. When the scan did not read the transcript (none yet, or it cannot
// be read) there is no format to blame: nothing is logged. The warning carries no transcript text. It waits for a second
// look: a record written after the first scan opens the limit and logs nothing, a run that ended meanwhile still warns.
func TestStopFailureRateLimitWithoutRecordWarns(t *testing.T) {
	old, oldDelay := limitSettle, limitDriftDelay
	limitSettle = time.Hour // only the hook's scans run
	limitDriftDelay = 500 * time.Millisecond
	t.Cleanup(func() { limitSettle, limitDriftDelay = old, oldDelay })
	renamed := func(t *testing.T, transcript string, at time.Time) {
		rec := strings.Replace(rt.LimitRecord(proto.LimitFiveHour, at.Add(time.Hour), at), `"apiError":`, `"apiErrorCode":`, 1)
		if err := rt.AppendTranscript(transcript, rt.TypedRecord(at), rec); err != nil {
			t.Fatal(err)
		}
	}
	typed := func(t *testing.T, transcript string, at time.Time) {
		if err := rt.AppendTranscript(transcript, rt.TypedRecord(at)); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name string
		// write fills the run's transcript; nil leaves no transcript file.
		write func(t *testing.T, transcript string, at time.Time)
		// meanwhile runs between the first scan and the second look.
		meanwhile func(t *testing.T, a *Agent, transcript string, at time.Time)
		wantWarn  bool
		wantLimit bool
	}{
		{"renamed field", renamed, nil, true, false},
		{"record written after the scan", typed, func(t *testing.T, _ *Agent, transcript string, at time.Time) {
			if err := rt.AppendTranscript(transcript, rt.LimitRecord(proto.LimitFiveHour, at.Add(time.Hour), at)); err != nil {
				t.Fatal(err)
			}
		}, false, true},
		{"run ended meanwhile", renamed, func(t *testing.T, a *Agent, _ string, _ time.Time) {
			row := getRun(t, a, "run_drift")
			row.State = proto.RunExited
			if err := a.j.updateRun(context.Background(), row); err != nil {
				t.Fatal(err)
			}
		}, true, false},
		{"transcript gone meanwhile", renamed, func(t *testing.T, _ *Agent, transcript string, _ time.Time) {
			if err := os.Remove(transcript); err != nil {
				t.Fatal(err)
			}
		}, false, false},
		{"run ended and transcript gone", renamed, func(t *testing.T, a *Agent, transcript string, _ time.Time) {
			row := getRun(t, a, "run_drift")
			row.State = proto.RunExited
			if err := a.j.updateRun(context.Background(), row); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(transcript); err != nil {
				t.Fatal(err)
			}
		}, false, false},
		{"recognised record", func(t *testing.T, transcript string, at time.Time) {
			rec := rt.LimitRecord(proto.LimitFiveHour, at.Add(time.Hour), at)
			if err := rt.AppendTranscript(transcript, rt.TypedRecord(at), rec); err != nil {
				t.Fatal(err)
			}
		}, nil, false, true},
		{"no transcript yet", nil, nil, false, false},
		{"unopenable transcript", func(t *testing.T, transcript string, at time.Time) {
			// Stat succeeds but open fails: a scan error. Root opens anything, so the case needs another user.
			if os.Geteuid() == 0 {
				t.Skip("root opens a file whatever its mode")
			}
			if err := os.WriteFile(transcript, nil, 0o000); err != nil {
				t.Fatal(err)
			}
		}, nil, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			logs := &syncBuffer{}
			a, _ := ccAgent(t, t.TempDir(), nil, func(o *Options) { o.Log = slog.New(slog.NewTextHandler(logs, nil)) })
			runID := "run_drift"
			ccLaunchEarlier(t, a, runID)
			row := getRun(t, a, runID)
			transcript := filepath.Join(a.o.DataDir, "spaces", "cc", "instances", "ins_cc", "claude", "projects", "-work", row.SessionID+".jsonl")
			if err := os.MkdirAll(filepath.Dir(transcript), 0o700); err != nil {
				t.Fatal(err)
			}
			at := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
			if c.write != nil {
				c.write(t, transcript, at)
			}
			a.stopFailureIntake(context.Background(), bridgeRequest{Run: runID, Tool: ToolHookStopFailure, Args: json.RawMessage(`{"error":"rate_limit"}`)})
			if c.meanwhile != nil {
				waitFor(t, "the first scan", func() bool { return getRun(t, a, runID).Limit.Offset > 0 })
				if strings.Contains(logs.String(), "no recognised usage-limit record") {
					t.Fatal("warned before the second look")
				}
				c.meanwhile(t, a, transcript, at)
			}
			time.Sleep(3 * limitDriftDelay) // past the second look
			a.drain(10 * time.Second)
			out := logs.String()
			warned := strings.Contains(out, "no recognised usage-limit record")
			if warned != c.wantWarn {
				t.Fatalf("warned %v, want %v; log:\n%s", warned, c.wantWarn, out)
			}
			if strings.Contains(out, rt.TranscriptMarker) {
				t.Fatalf("transcript text in the log:\n%s", out)
			}
			if got := getRun(t, a, runID).Limit.Kind; (got != "") != c.wantLimit {
				t.Fatalf("limit kind %q, want limit %v", got, c.wantLimit)
			}
		})
	}
}

// Only rate_limit is checked: another class (an expired login, an overload) is a health signal, not a limit.
func TestStopFailureOtherClassNoDriftWarning(t *testing.T) {
	logs := &syncBuffer{}
	a, _ := ccAgent(t, t.TempDir(), nil, func(o *Options) { o.Log = slog.New(slog.NewTextHandler(logs, nil)) })
	runID := "run_auth"
	ccLaunchEarlier(t, a, runID)
	a.stopFailureIntake(context.Background(), bridgeRequest{Run: runID, Tool: ToolHookStopFailure, Args: json.RawMessage(`{"error":"authentication_failed"}`)})
	a.drain(10 * time.Second)
	if strings.Contains(logs.String(), "no recognised usage-limit record") {
		t.Fatalf("drift warning for a non-limit class:\n%s", logs.String())
	}
}

// The second look at an ended run's transcript can come after the session was resumed, within limitDriftDelay: what the
// later run wrote, its limit (possibly another account's) included, is not stored on the ended run. What the ended run
// wrote before the resume still is.
func TestEndedRunDoesNotTakeALaterRunsLimit(t *testing.T) {
	old := limitSettle
	limitSettle = time.Hour // only the test's scans
	t.Cleanup(func() { limitSettle = old })
	for _, own := range []bool{false, true} {
		t.Run(map[bool]string{false: "no limit of its own", true: "a limit of its own"}[own], func(t *testing.T) {
			ctx := context.Background()
			a, _ := ccAgent(t, t.TempDir(), nil, nil)
			ccLaunchEarlier(t, a, "run_old")
			row := getRun(t, a, "run_old")
			transcript := filepath.Join(a.o.DataDir, "spaces", "cc", "instances", "ins_cc", "claude", "projects", "-work", row.SessionID+".jsonl")
			if err := os.MkdirAll(filepath.Dir(transcript), 0o700); err != nil {
				t.Fatal(err)
			}
			at := time.Now().UTC().Add(-time.Minute)
			if err := rt.AppendTranscript(transcript, rt.TypedRecord(at)); err != nil {
				t.Fatal(err)
			}
			if own {
				if err := rt.AppendTranscript(transcript, rt.LimitRecord(proto.LimitSevenDay, at.Add(48*time.Hour), at)); err != nil {
					t.Fatal(err)
				}
			}
			row.State = proto.RunExited
			if err := a.j.updateRun(ctx, row); err != nil {
				t.Fatal(err)
			}
			if err := a.j.insertRun(ctx, runRow{RunID: "run_new", SpaceID: ccSpace, Generation: 1, Kind: "worker", Harness: row.Harness,
				InstanceID: "ins_cc", TerminalName: RunName("run_new"), SessionID: row.SessionID}); err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC()
			if err := rt.AppendTranscript(transcript, rt.TypedRecord(now), rt.LimitRecord(proto.LimitFiveHour, now.Add(time.Hour), now)); err != nil {
				t.Fatal(err)
			}
			if !a.limitScan(ctx, "run_old", true) {
				t.Fatal("the transcript was not read")
			}
			want := ""
			if own {
				want = proto.LimitSevenDay
			}
			if got := getRun(t, a, "run_old").Limit.Kind; got != want {
				t.Fatalf("the ended run's limit is %q, want %q", got, want)
			}
		})
	}
}
