package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/auth"
	"github.com/aurimasniekis/go-spaceman/internal/authz"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/recording"
)

// RecordingRules are the authorization rules of the recording operations (recordings are a separate permission from
// terminals and runs, SM-AUTH-004; they may contain secrets, SM-REC-004).
var RecordingRules = map[string]Rule{
	"get-recording":    InSpace(authz.RecordingRead),
	"delete-recording": {Perm: authz.RecordingDelete, Space: true, Reauth: true, MFA: true},
}

// RecordingPage is a page of recording records.
type RecordingPage struct {
	Records   []recording.Record `json:"records"`
	Truncated bool               `json:"truncated" doc:"A segment read for this page ended in an incomplete frame (interrupted writer)"`
	Gaps      int                `json:"gaps" doc:"Sequence discontinuities and explicit gap records up to the end of this page (the read stops after it)"`
	NextAfter uint64             `json:"next_after" doc:"Pass as after= to continue"`
	More      bool               `json:"more"`
	Tail      *RecordingTail     `json:"tail,omitempty" doc:"Set when the page is a tail (tail=): what comes before its records"`
}

// errPageFull stops a page's read at the first record past the page.
var errPageFull = errors.New("page full")

// RecordingTail describes the output a tail leaves out (ADR-0081): a viewer draws the tail on a fresh terminal of
// cols×rows after setting or resetting the modes, in order.
type RecordingTail struct {
	From         uint64           `json:"from" doc:"Sequence number of the tail's first record (0 when the recording is empty)"`
	SkippedBytes int64            `json:"skipped_bytes" doc:"Bytes of output before the tail; 0 when the tail is the whole recording"`
	Cols         int              `json:"cols" doc:"Terminal columns where the tail starts (0 when no size was recorded before it)"`
	Rows         int              `json:"rows" doc:"Terminal rows where the tail starts"`
	Modes        []recording.Mode `json:"modes" doc:"DEC private modes the output before the tail set (on) or reset, in the order they last changed"`
	Gaps         int              `json:"gaps" doc:"Gap records before the tail"`
	Truncated    bool             `json:"truncated" doc:"Whether a truncation record comes before the tail"`
}

func tailOf(res recording.TailResult) *RecordingTail {
	t := &RecordingTail{SkippedBytes: res.Skipped, Cols: res.Cols, Rows: res.Rows, Modes: res.Modes, Gaps: res.SkippedGaps, Truncated: res.SkippedTrunc}
	if t.Modes == nil {
		t.Modes = []recording.Mode{}
	}
	if len(res.Records) > 0 {
		t.From = res.Records[0].Seq
	}
	return t
}

// RegisterRecordings registers recording replay operations.
func RegisterRecordings(f *fleet.Service) func(api huma.API, d *Deps) {
	return func(api huma.API, d *Deps) {
		tags := []string{"recordings"}
		huma.Register(api, huma.Operation{OperationID: "get-recording", Method: http.MethodGet, Path: "/spaces/{space_id}/runs/{run_id}/recording",
			Summary: "Replay a run's terminal recording", Description: "Records are output (base64), size, gap, close and truncation markers in sequence order. A run whose recording was deleted returns 410 (code recording_deleted): its output is gone for good, so a client does not retry it.",
			Tags: tags},
			func(ctx context.Context, in *struct {
				RunPath
				After uint64 `query:"after" doc:"Return records with seq greater than this"`
				Limit int    `query:"limit" minimum:"1" maximum:"5000" default:"1000"`
				Tail  int64  `query:"tail" minimum:"0" maximum:"16777216" doc:"Return only the end of the recording: the records whose output adds up to at most this many bytes, in one page (limit and after do not apply), with what comes before them in tail (ADR-0081). 0 returns pages from after."`
			}) (*struct{ Body RecordingPage }, error) {
				if _, p := d.recordingRun(ctx, f, in.SpaceID, in.RunID); p != nil {
					return nil, p
				}
				release, ok := d.acquireCatchUp(ctx)
				if !ok {
					return nil, catchUpBusy()
				}
				defer release()
				if in.Tail > 0 {
					res, err := f.Recordings().Tail(ctx, in.RunID, in.Tail)
					if err != nil {
						return nil, d.fail(ctx, "recordings.get", err)
					}
					return &struct{ Body RecordingPage }{Body: RecordingPage{Records: res.Records, Truncated: res.Truncated, Gaps: res.Gaps,
						NextAfter: res.LastSeq, Tail: tailOf(res)}}, nil
				}
				if in.Limit == 0 {
					in.Limit = 1000
				}
				// Only the page is held in memory, and the read stops at the first record past it.
				out := &struct{ Body RecordingPage }{Body: RecordingPage{Records: []recording.Record{}, NextAfter: in.After}}
				res, err := f.Recordings().Scan(ctx, in.RunID, in.After, func(r recording.Record) error {
					if len(out.Body.Records) == in.Limit {
						out.Body.More = true
						return errPageFull
					}
					out.Body.Records = append(out.Body.Records, r)
					out.Body.NextAfter = r.Seq
					return nil
				})
				if err != nil && !errors.Is(err, errPageFull) {
					return nil, d.fail(ctx, "recordings.get", err)
				}
				out.Body.Truncated, out.Body.Gaps = res.Truncated, res.Gaps
				return out, nil
			})
		huma.Register(api, huma.Operation{OperationID: "delete-recording", Method: http.MethodDelete, Path: "/spaces/{space_id}/runs/{run_id}/recording",
			Summary: "Delete central's copy of a run's recording", Description: "The run must have ended (409 otherwise). The deletion is audited " +
				"and recorded in the change feed; the node's own copy is not deleted, but central then acknowledges its recording without storing it, so the node's journal prune may remove it.", Tags: tags, DefaultStatus: http.StatusNoContent},
			func(ctx context.Context, in *RunPath) (*struct{}, error) {
				if _, err := d.spaceRun(ctx, f, in.SpaceID, in.RunID); err != nil {
					return nil, err
				}
				if err := f.DeleteRecording(ctx, Actor(ctx), in.SpaceID, in.RunID, nil); err != nil {
					return nil, d.fail(ctx, "recordings.delete", err)
				}
				return &struct{}{}, nil
			})
	}
}

// RecordingStreams returns the raw (non-huma) recording endpoints: the live terminal stream (SSE) and the download.
// Both answer 410 (code recording_deleted) for a run whose recording was deleted, before any stream or body starts.
func RecordingStreams(f *fleet.Service) []RawRoute {
	return []RawRoute{
		{Pattern: "GET " + Prefix + "/spaces/{space_id}/runs/{run_id}/terminal", Perm: authz.TerminalWatch, Handler: func(d *Deps) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) { d.terminalStream(w, r, f) }
		}, Telegram: TelegramMiniApp, TelegramFeature: TelegramFeatureTerminalWatch},
		{Pattern: "GET " + Prefix + "/spaces/{space_id}/runs/{run_id}/recording/download", Perm: authz.RecordingRead, Handler: func(d *Deps) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) { d.recordingDownload(w, r, f) }
		}, Telegram: TelegramExcluded},
	}
}

// terminalStream serves a live, watch-only terminal (SM-UI-004): stored records first (catch-up), then live records.
// A run whose recording was deleted answers 410 (code recording_deleted) before the stream starts; it never streams.
// A viewer that falls behind is told about the gap and re-reads from storage; it never slows the node (SM-REC-004).
// The catch-up is read one record at a time, so a long recording is never held in memory.
//
// With tail=<bytes> (and no after or Last-Event-ID), the catch-up is only the end of the recording, the records whose
// output adds up to at most that many bytes, preceded by a "tail" event (RecordingTail) that says what comes before it
// (ADR-0081): the current screen shows without the whole history. A reconnect resumes after the last record as usual.
//
// Events: "tail", "record" (data: recording.Record JSON, id: seq), "gap", "heartbeat", and "end": data {} when the run ended, or
// {"reason":"unauthenticated"|"forbidden"} when the viewer's credential stopped being valid or no longer grants
// terminal:watch in the space. The stream guard re-authorizes at once after a committed revocation or grant change and
// every StreamRevalidate otherwise (SM-AUTH-007, ADR-0033).
func (d *Deps) terminalStream(w http.ResponseWriter, r *http.Request, f *fleet.Service) {
	ctx := r.Context()
	spaceID, runID := r.PathValue("space_id"), r.PathValue("run_id")
	run, p := d.recordingRun(ctx, f, spaceID, runID)
	if p != nil {
		writeProblem(w, p)
		return
	}
	fl, ok := w.(http.Flusher)
	if !ok {
		writeProblem(w, newProblem(http.StatusInternalServerError, "internal_error", "streaming unsupported", nil))
		return
	}
	after, _ := strconv.ParseUint(r.URL.Query().Get("after"), 10, 64)
	if v := r.Header.Get("Last-Event-ID"); v != "" {
		after, _ = strconv.ParseUint(v, 10, 64)
	}
	var tail int64
	if after == 0 {
		tail, _ = strconv.ParseInt(r.URL.Query().Get("tail"), 10, 64)
		tail = min(max(tail, 0), recording.MaxTailBytes)
	}
	// Guard from the start, so a revocation committed during catch-up is not missed.
	guard := d.guardStream(r, PrincipalFrom(ctx), func(p *auth.Principal) bool {
		// A Telegram link also needs the space's terminal_watch setting, so turning it off ends a live stream at the
		// next re-check (the opening request checks it too, in authorizeRaw).
		if p.ViaTelegram() && !d.telegramFeature(ctx, spaceID, TelegramFeatureTerminalWatch) {
			return false
		}
		return d.mayWatchTerminal(p, spaceID, run.Kind)
	})
	defer guard.close()
	// The stored output is read under one of central's catch-up slots, taken before the stream starts so a refusal is
	// a plain 503 the browser retries.
	release, ok := d.acquireCatchUp(ctx)
	if !ok {
		writeProblem(w, catchUpBusy())
		return
	}
	v := f.Recordings().Subscribe(runID)
	defer f.Recordings().Unsubscribe(v)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	d.Metrics.SSEClientConnected()
	defer d.Metrics.SSEClientDisconnected()

	send := func(rec recording.Record) error {
		b, _ := json.Marshal(rec)
		_, err := fmt.Fprintf(w, "event: record\nid: %d\ndata: %s\n\n", rec.Seq, b)
		return err
	}
	catchUp := func() bool {
		_, err := f.Recordings().Scan(ctx, runID, after, func(rec recording.Record) error {
			if err := send(rec); err != nil {
				return err
			}
			after = rec.Seq
			return nil
		})
		if err != nil {
			return false
		}
		fl.Flush()
		return true
	}
	catchUpTail := func() bool {
		res, err := f.Recordings().Tail(ctx, runID, tail)
		if err != nil {
			return false
		}
		b, _ := json.Marshal(tailOf(res))
		if _, err := fmt.Fprintf(w, "event: tail\ndata: %s\n\n", b); err != nil {
			return false
		}
		for _, rec := range res.Records {
			if send(rec) != nil {
				return false
			}
		}
		after = res.LastSeq
		fl.Flush()
		return true
	}
	caughtUp := tail > 0 && catchUpTail() || tail == 0 && catchUp()
	release()
	if !caughtUp {
		return
	}
	if ended(run.Observed) {
		_, _ = fmt.Fprint(w, "event: end\ndata: {}\n\n")
		fl.Flush()
		return
	}
	heartbeat := time.NewTicker(d.streamHeartbeat())
	defer heartbeat.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case rec := <-v.C:
			if rec.Seq <= after {
				continue
			}
			if v.TakeLagged() || rec.Seq != after+1 {
				_, _ = fmt.Fprintf(w, "event: gap\ndata: {\"after\":%d}\n\n", after)
				// No slot: the stream ends, and the browser reconnects after the last record it got.
				release, ok := d.acquireCatchUp(ctx)
				if !ok {
					return
				}
				caughtUp := catchUp()
				release()
				if !caughtUp {
					return
				}
				continue
			}
			if send(rec) != nil {
				return
			}
			after = rec.Seq
			fl.Flush()
			if rec.Kind == recording.KindClose {
				_, _ = fmt.Fprint(w, "event: end\ndata: {}\n\n")
				fl.Flush()
				return
			}
		case <-heartbeat.C:
			if _, err := fmt.Fprint(w, "event: heartbeat\ndata: {}\n\n"); err != nil {
				return
			}
			fl.Flush()
		case <-guard.revoked():
			if reason := guard.check(ctx); reason != "" {
				endStream(w, fl, reason)
				return
			}
		case <-guard.due():
			if reason := guard.check(ctx); reason != "" {
				endStream(w, fl, reason)
				return
			}
		}
	}
}

// recordingRun is spaceRun for the operations that serve a recording, live or stored. An inquiry run's is refused to
// everyone but a reviewer in the web UI (mayReadOutput). A run whose recording was deleted is gone (410),
// whatever a spool folder an older release recreated or an object it uploaded still holds.
func (d *Deps) recordingRun(ctx context.Context, f *fleet.Service, spaceID, runID string) (*fleet.Run, *Problem) {
	r, err := d.spaceRun(ctx, f, spaceID, runID)
	if err != nil {
		return nil, newProblem(http.StatusNotFound, "not_found", "run not found", nil)
	}
	if !d.mayReadOutput(PrincipalFrom(ctx), spaceID, r.Kind) {
		return nil, errInquiryOutput()
	}
	if r.RecordingDeleted {
		return nil, newProblem(http.StatusGone, "recording_deleted", "this run's recording was deleted", nil)
	}
	return r, nil
}

func ended(observed string) bool {
	return observed == "exited" || observed == "failed" || observed == "lost"
}

// recordingDownload streams central's segments as one zstd stream (concatenated frames of JSONL records). A run whose
// recording was deleted answers 410 (code recording_deleted) instead.
func (d *Deps) recordingDownload(w http.ResponseWriter, r *http.Request, f *fleet.Service) {
	ctx := r.Context()
	spaceID, runID := r.PathValue("space_id"), r.PathValue("run_id")
	if _, p := d.recordingRun(ctx, f, spaceID, runID); p != nil {
		writeProblem(w, p)
		return
	}
	segs, err := f.Recordings().Segments(ctx, runID)
	if err != nil || len(segs) == 0 {
		writeProblem(w, newProblem(http.StatusNotFound, "not_found", "no recording stored for this run", nil))
		return
	}
	w.Header().Set("Content-Type", "application/zstd")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", runID+".smrec.zst"))
	for _, s := range segs {
		fh, err := f.Recordings().OpenSegment(ctx, runID, s)
		if err != nil {
			return
		}
		_, _ = io.Copy(w, fh)
		_ = fh.Close()
	}
}

// RawRoute is a plain net/http route (streams, downloads) with the same authorization as huma operations.
type RawRoute struct {
	Pattern string
	Perm    authz.Permission
	// Own, when set, opens the route to an API token that lacks Perm but holds Own, limited to what that token filed, as
	// Rule.Own does for operations: the handler filters by ReadScopeFrom.
	Own     authz.Permission
	Handler func(d *Deps) http.HandlerFunc
	// Telegram is the route's Telegram class (ADR-0083 §3.3); unclassified refuses Telegram.
	Telegram TelegramClass
	// TelegramFeature is the per-space Telegram setting a Telegram principal additionally needs ("" none).
	TelegramFeature string
}

// authorizeRaw applies a space-scoped permission to a raw route, and its Telegram class and feature to a Telegram
// principal.
func (d *Deps) authorizeRaw(rt RawRoute) http.Handler {
	h := rt.Handler(d)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := PrincipalFrom(r.Context())
		if p == nil {
			writeProblem(w, errUnauthenticated())
			return
		}
		if p.Limited {
			writeProblem(w, errLimited())
			return
		}
		ch := telegramChannelFrom(r.Context())
		if prob := telegramGate(ch, p, rt.Telegram); prob != nil {
			writeProblem(w, prob)
			return
		}
		space := r.PathValue("space_id")
		valid := authz.ValidDomain(space) && space != authz.Global && d.Authz != nil
		full := valid && d.Authz.AllowedAll(p.Subjects(), space, rt.Perm)
		own := valid && !full && rt.Own != (authz.Permission{}) && p.TokenID != "" && p.User != nil && d.Authz.AllowedAll(p.Subjects(), space, rt.Own)
		if !full && !own {
			writeProblem(w, newProblem(http.StatusNotFound, "not_found", "run not found", nil))
			return
		}
		if p.ViaTelegram() && rt.TelegramFeature != "" && !d.telegramFeature(r.Context(), space, rt.TelegramFeature) {
			// Checked after the permission, so it never tells a caller without access what a space has turned on.
			writeProblem(w, newProblem(http.StatusForbidden, apperr.CodeForbidden, "this space does not allow this from Telegram", nil))
			return
		}
		if rt.Own != (authz.Permission{}) {
			sc := ReadScope{Full: true}
			if own {
				sc = ReadScope{UserID: p.User.ID, TokenID: p.TokenID}
			}
			r = r.WithContext(context.WithValue(r.Context(), readScopeKey{}, sc))
		}
		h(w, r)
	})
}
