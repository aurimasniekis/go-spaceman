package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/harness"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// Usage-limit detection (ADR-0079 decision 1). When a Claude Code run's status turns idle or error, once when it
// ends, and while a run with an open limit is working (when it starts working or is adopted so, then every limitPoll),
// the agent scans the run's transcript from the offset it reached last time and reads only typed fields. The
// limit it finds is journaled with that offset (a restarted agent resumes the scan and re-reports the same since) and
// rides on every run report. Nothing read from the transcript is logged or sent except the allowlisted kind, the
// reset epoch and the record's timestamp, all normalized (proto.RunLimit.Normalized).
//
// Signals (docs/contracts/harnesses.md, "Claude Code usage limits"):
//   - set: an assistant record with apiError "usage_limit_reached" (kind rateLimitType, reset resetsAt in epoch
//     seconds); a meta user record with usageLimitNote "wrap_up" (no kind, no reset); a Harbor Pilot 429 API-error
//     record whose message starts with one of Harbor Pilot's two anchored refusals (gateway_quota, gateway_budget).
//   - cleared: an auto-continuation turn (origin.kind "auto-continuation"), or an assistant message with non-zero
//     usage after the limit, outside the turn the wrap-up note was written in (that turn finishes on a grace allowance).
//
// The auto-continue "armed" and "reset" informational records are not used: they share their type and subtype and
// differ only in display wording, which is never parsed (SM-RUN-002).

const (
	// limitLineMax is the longest record the scan decodes; longer ones (large tool results) are skipped unread.
	limitLineMax = 1 << 20
	// limitTextMax bounds the API-error text compared with Harbor Pilot's refusals.
	limitTextMax = 512
	// gatewayRefusal is Claude Code's prefix for an API error it shows with the gateway's own message.
	gatewayRefusal = "API Error: Request rejected (429) · "
)

// limitScanMax bounds the bytes one pass of the scan reads while it holds the node-wide scan lock. A scan that stops
// there with more of the file left runs another pass at once (limitScan), so a long transcript is read to its end
// in several passes, never left for a later status change. A variable for tests.
var limitScanMax int64 = 64 << 20

// limitSettle is how long after an idle or error status the scan waits (debounced per run), so the records Claude Code
// writes as the turn ends are on disk. A variable for tests.
var limitSettle = 2 * time.Second

// limitPoll is how often the scan repeats while a run with an open limit is working: the record that ends the limit
// (the auto-continuation turn, the first reply after it) is written while the turn runs, and a long turn would
// otherwise leave the limit open until it ends. A variable for tests.
var limitPoll = 30 * time.Second

// gatewayBudget is Harbor Pilot's blocking-budget refusal (harbor-pilot.md): "budget <name> is exhausted …".
var gatewayBudget = regexp.MustCompile(`^budget .+ is exhausted `)

// runLimit is a run's usage limit as journaled. Kind "" with Since set is a limit that cleared; Since nil is none ever
// seen. Offset is how far the transcript has been scanned.
type runLimit struct {
	Kind     string
	ResetsAt *time.Time
	Since    *time.Time
	Offset   int64
}

// same reports whether two limits report the same thing (the offset aside).
func (l runLimit) same(o runLimit) bool {
	eq := func(a, b *time.Time) bool { return (a == nil) == (b == nil) && (a == nil || a.Equal(*b)) }
	return l.Kind == o.Kind && eq(l.ResetsAt, o.ResetsAt) && eq(l.Since, o.Since)
}

// wire returns the limit as a run report carries it, normalized at now; nil when the run never had one.
func (l runLimit) wire(now time.Time) *proto.RunLimit {
	if l.Since == nil {
		return nil
	}
	out, ok := proto.RunLimit{Kind: l.Kind, ResetsAt: l.ResetsAt, Since: *l.Since, Cleared: l.Kind == ""}.Normalized(now)
	if !ok {
		return nil
	}
	return &out
}

// normalized returns l as it is journaled: bounded like the wire form, so what a restarted agent re-reports is what
// it reported before.
func (l runLimit) normalized(now time.Time) runLimit {
	w := l.wire(now)
	if w == nil {
		return runLimit{Offset: l.Offset}
	}
	since := w.Since
	return runLimit{Kind: w.Kind, ResetsAt: w.ResetsAt, Since: &since, Offset: l.Offset}
}

type quotaInfo struct {
	ResetsAt      *float64 `json:"resetsAt"`
	RateLimitType string   `json:"rateLimitType"`
}

// limitRecord is the typed part of a transcript record the scan reads. Message content is kept raw and only decoded
// for a 429 API-error record.
type limitRecord struct {
	Type              string `json:"type"`
	IsMeta            bool   `json:"isMeta"`
	IsAPIErrorMessage bool   `json:"isApiErrorMessage"`
	APIError          string `json:"apiError"`
	APIErrorStatus    int    `json:"apiErrorStatus"`
	APIErrorParams    *struct {
		RateLimitInfo *quotaInfo `json:"rate_limit_info"`
	} `json:"apiErrorParams"`
	QuotaLimits    *quotaInfo `json:"quotaLimits"`
	UsageLimitNote string     `json:"usageLimitNote"`
	Origin         *struct {
		Kind string `json:"kind"`
	} `json:"origin"`
	ToolUseResult json.RawMessage `json:"toolUseResult"`
	Timestamp     string          `json:"timestamp"`
	Message       struct {
		Content json.RawMessage `json:"content"`
		Usage   *struct {
			Input      float64 `json:"input_tokens"`
			Output     float64 `json:"output_tokens"`
			CacheWrite float64 `json:"cache_creation_input_tokens"`
			CacheRead  float64 `json:"cache_read_input_tokens"`
		} `json:"usage"`
	} `json:"message"`
}

// limitParser folds transcript records into a run's limit.
type limitParser struct {
	lim runLimit
	// wrapUp is set while the turn a wrap-up note was written in is still running; wrapAt is where that note's line
	// starts. A scan that ends inside such a turn stops its offset there, so the next scan reads the note again and
	// the turn's grace-allowance replies still don't clear the limit. Replaying from it is idempotent: until the turn
	// ends, the records after the note don't change the limit.
	wrapUp bool
	wrapAt int64
	now    time.Time
	// notBefore is when the run started; zero disables the check. A resumed session shares its transcript with the run
	// it continues (an account switch starts a new run on the same session), so the limit records written before this
	// run started belong to the previous run and, for a switch, to the previous account. They are read past, not applied.
	notBefore time.Time
	// notAfter is when a later run of the same session was journaled; zero when there is none. An ended run can be
	// scanned again (limitDrift's second look) after the session was resumed: what was written from then on is the later
	// run's, possibly on another account, and says nothing about this one, a clear included.
	notAfter time.Time
	// records counts the records decoded; skipped those that were not JSON objects or too long.
	records, skipped int
	// more is set when the pass stopped at limitScanMax with more of the file left and its offset moved forward: the
	// caller scans again from the new offset.
	more bool
}

func (p *limitParser) set(kind string, reset *time.Time, ts string) {
	if p.lim.Kind == "" {
		since := p.now
		if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
			since = t.UTC()
		}
		p.lim.Since = &since
	}
	p.lim.Kind, p.lim.ResetsAt = kind, reset
}

// stale reports whether a record's timestamp is before the run started. A record without a readable timestamp is not.
func (p *limitParser) stale(ts string) bool {
	if p.notBefore.IsZero() {
		return false
	}
	t, err := time.Parse(time.RFC3339Nano, ts)
	return err == nil && t.Before(p.notBefore)
}

// later reports whether a record's timestamp is at or after the start of a later run of the session. A record without a
// readable timestamp is not.
func (p *limitParser) later(ts string) bool {
	if p.notAfter.IsZero() {
		return false
	}
	t, err := time.Parse(time.RFC3339Nano, ts)
	return err == nil && !t.Before(p.notAfter)
}

func (p *limitParser) clear() {
	if p.lim.Kind != "" {
		p.lim.Kind, p.lim.ResetsAt = "", nil
	}
}

// resetOf returns a reset epoch in seconds as a time; anything that is not a plausible epoch in seconds (a
// millisecond value, a negative one) is unknown. Normalized bounds it further against since.
func resetOf(q ...*quotaInfo) (*time.Time, string) {
	for _, v := range q {
		if v == nil {
			continue
		}
		var reset *time.Time
		if r := v.ResetsAt; r != nil && *r > 0 && *r < 1e11 {
			t := time.Unix(int64(*r), 0).UTC()
			reset = &t
		}
		return reset, v.RateLimitType
	}
	return nil, ""
}

// gatewayKind classifies a Harbor Pilot 429 by its message (anchored); "" is not a limit.
func gatewayKind(content json.RawMessage) string {
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(content, &blocks) != nil || len(blocks) == 0 || blocks[0].Type != "text" {
		return ""
	}
	text, ok := strings.CutPrefix(blocks[0].Text, gatewayRefusal)
	if !ok {
		return ""
	}
	if len(text) > limitTextMax {
		text = text[:limitTextMax]
	}
	switch {
	case strings.HasPrefix(text, "no eligible account is available for model "):
		return proto.LimitGatewayQuota
	case gatewayBudget.MatchString(text):
		return proto.LimitGatewayBudget
	}
	return ""
}

// turnStart reports whether a user record starts a turn: typed input or a task notification, not a tool result or a
// meta record.
func (r *limitRecord) turnStart() bool {
	if r.IsMeta || len(r.ToolUseResult) > 0 {
		return false
	}
	var blocks []struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(r.Message.Content, &blocks) == nil {
		for _, b := range blocks {
			if b.Type == "tool_result" {
				return false
			}
		}
	}
	return true
}

// feed folds one transcript line into the limit.
func (p *limitParser) feed(line []byte) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return
	}
	var r limitRecord
	if json.Unmarshal(line, &r) != nil {
		p.skipped++
		return
	}
	p.records++
	if p.later(r.Timestamp) {
		return
	}
	switch r.Type {
	case "assistant":
		u := r.Message.Usage
		switch {
		case r.APIError == "usage_limit_reached":
			if p.stale(r.Timestamp) {
				return
			}
			reset, kind := resetOf(r.QuotaLimits, rateLimitInfo(&r))
			p.set(proto.LimitKind(kind), reset, r.Timestamp)
			p.wrapUp = false
		case r.IsAPIErrorMessage && r.APIErrorStatus == 429 && r.APIError == "":
			if k := gatewayKind(r.Message.Content); k != "" && !p.stale(r.Timestamp) {
				p.set(k, nil, r.Timestamp)
				p.wrapUp = false
			}
		case !r.IsAPIErrorMessage && u != nil && u.Input+u.Output+u.CacheWrite+u.CacheRead > 0 && !p.wrapUp:
			p.clear()
		}
	case "user":
		switch {
		case r.UsageLimitNote == "wrap_up":
			if p.stale(r.Timestamp) {
				return
			}
			if p.lim.Kind == "" {
				p.set(proto.LimitUnknown, nil, r.Timestamp)
			}
			p.wrapUp = true
		case r.Origin != nil && r.Origin.Kind == "auto-continuation":
			p.clear()
			p.wrapUp = false
		case r.turnStart():
			p.wrapUp = false
		}
	}
}

func rateLimitInfo(r *limitRecord) *quotaInfo {
	if r.APIErrorParams == nil {
		return nil
	}
	return r.APIErrorParams.RateLimitInfo
}

// scanLimit reads path from lim.Offset (from the start when the file is shorter, so truncated or replaced) and
// returns the limit after the complete lines read, with the offset after the last of them. replaced forces a scan
// from the start. Limit records before notBefore (the run's start) are read past, not applied. It reads at most limitScanMax bytes and keeps at most one line of limitLineMax in memory.
func scanLimit(path string, lim runLimit, replaced bool, now, notBefore time.Time) (limitParser, error) {
	return scanLimitWithin(path, lim, replaced, now, notBefore, time.Time{})
}

// scanLimitWithin is scanLimit that also reads past every record written at or after notAfter (zero: no bound), the start
// of a later run of the same session.
func scanLimitWithin(path string, lim runLimit, replaced bool, now, notBefore, notAfter time.Time) (limitParser, error) {
	p := limitParser{lim: lim, now: now, notBefore: notBefore, notAfter: notAfter}
	f, err := os.Open(path) //nolint:gosec // the run's own transcript in its instance folder
	if err != nil {
		return p, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return p, err
	}
	if replaced || fi.Size() < p.lim.Offset || p.lim.Offset < 0 {
		p.lim.Offset = 0
	}
	if _, err := f.Seek(p.lim.Offset, io.SeekStart); err != nil {
		return p, err
	}
	begin := p.lim.Offset
	br := bufio.NewReaderSize(io.LimitReader(f, limitScanMax), 64<<10)
	var line []byte
	var n, read int64 // bytes of the current line, and of the whole scan
	long := false     // inside a line longer than limitLineMax: skipped up to its newline
	for {
		chunk, err := br.ReadSlice('\n')
		n += int64(len(chunk))
		read += int64(len(chunk))
		if !long {
			if len(line)+len(chunk) > limitLineMax {
				long, line = true, line[:0]
			} else {
				line = append(line, chunk...)
			}
		}
		switch {
		case err == nil:
			start := p.lim.Offset
			p.lim.Offset += n
			if long {
				p.skipped++
			} else {
				was := p.wrapUp
				p.feed(line)
				if p.wrapUp && !was {
					p.wrapAt = start
				}
			}
			line, n, long = line[:0], 0, false
		case errors.Is(err, bufio.ErrBufferFull):
		default:
			// EOF: an unterminated last line is read again next time, unless it is an over-long one that used up
			// the whole scan budget (it would never be passed otherwise).
			if long && read >= limitScanMax {
				p.lim.Offset += n
				p.skipped++
			}
			if p.wrapUp {
				p.lim.Offset = p.wrapAt
			}
			// Stopped by the budget, not the file's end. A pass that made no progress (a wrap-up turn longer than the
			// budget restarts at its note) is not repeated: the next status change scans again.
			p.more = read >= limitScanMax && p.lim.Offset > begin && p.lim.Offset < fi.Size()
			return p, nil
		}
	}
}

// limitScanned reports whether a status ends a turn, so the transcript may hold a new limit record.
func limitScanned(status string) bool {
	return status == "idle" || status == "done" || status == "error"
}

// limitKick schedules a run's limit scan limitSettle after its status turned idle, done or error (debounced per run).
func (a *Agent) limitKick(ctx context.Context, runID string) {
	a.limitKickIn(ctx, runID, limitSettle, false)
}

// limitKickIn is limitKick with its own delay. keep leaves a scan that is already pending as it is (a re-arm never
// pushes an earlier scan out).
func (a *Agent) limitKickIn(ctx context.Context, runID string, d time.Duration, keep bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if t, ok := a.limitTimers[runID]; ok {
		if !keep {
			t.Reset(d)
		}
		return
	}
	if a.limitTimers == nil {
		a.limitTimers = map[string]*time.Timer{}
	}
	var self *time.Timer
	self = time.AfterFunc(d, func() {
		a.mu.Lock()
		if a.limitTimers[runID] == self { // not a newer timer's entry
			delete(a.limitTimers, runID)
		}
		a.mu.Unlock()
		a.track(func() { a.limitScan(ctx, runID, false) })
	})
	a.limitTimers[runID] = self
}

// limitRearm schedules the next scan of a working run whose journaled limit is open.
func (a *Agent) limitRearm(ctx context.Context, runID string) {
	if cur, err := a.j.getRun(ctx, runID); err == nil && cur.State == proto.RunRunning && cur.Status == "working" && cur.Limit.Kind != "" {
		a.limitKickIn(ctx, runID, limitPoll, true)
	}
}

// limitScan scans a run's transcript from its journaled offset to its end, journals the limit and the new offset, and
// sends one run report when the limit changed. final is the scan at run end: it replaces a pending one. It reports
// whether the transcript was read (false: no transcript yet, a stat error or a scan error).
//
// A transcript longer than limitScanMax past the offset is read in several passes, each under the node-wide scan lock
// and journaled. Every pass is needed: a run that resumes a long session starts at offset 0 and reads past the whole
// history before its own records, and a run killed at a dialog gets no other scan than its final one (a weekly limit
// hit at the first request of a resumed session was missed this way).
func (a *Agent) limitScan(ctx context.Context, runID string, final bool) bool {
	return a.limitScanSend(ctx, runID, final, true)
}

// limitEndBound is how long a run's end waits for its final limit scan before the ended report goes out without it. A
// variable for tests.
var limitEndBound = 5 * time.Second

// endWaitBudget bounds the total time the runner monitor spends waiting for end scans. The monitor ends runs one after
// another, so a restart that ends many runs at once would otherwise wait for each run's end scan in turn, up to
// limitEndBound each. It is a token bucket of wait time: it holds at most limitEndBound, every wait is charged for the
// time it actually waited (a scan that finishes at once costs nothing), and it refills in real time, but only while no
// end scan is being waited for.
//
// The guarantee: over any stretch of time, the time spent waiting for end scans is at most limitEndBound plus the time
// in that stretch during which none was waited for. So runs that end together wait about limitEndBound in total,
// however many they are and however slow each scan (a stuck scan lock, or scans that each finish just under the
// bound), and a run that ends limitEndBound or more after the last end-scan wait finished gets the full limitEndBound
// for its own scan, as does any run while earlier end scans finished quickly. A run that gets no wait, or whose scan
// outlasts its share, sends its ended report without the scan's result; runEndHooks scans it again and reports a
// limit it finds.
type endWaitBudget struct {
	mu      sync.Mutex
	started bool          // left has been filled once
	left    time.Duration // wait time available now
	last    time.Time     // when left was last brought up to date
	waiting int           // end scans being waited for: no refill while > 0
	total   time.Duration // all the wait charged (tests)
}

// refill brings left up to date at now (b.mu held).
func (b *endWaitBudget) refill(now time.Time) {
	switch {
	case !b.started:
		b.started, b.left = true, limitEndBound
	case b.waiting == 0:
		if d := now.Sub(b.last); d > 0 {
			b.left = min(limitEndBound, b.left+d)
		}
	}
	b.last = now
}

// take returns how long an end scan may wait now (zero: do not wait). A positive wait must be followed by spent.
func (b *endWaitBudget) take(now time.Time) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refill(now)
	if b.left <= 0 {
		return 0
	}
	b.waiting++
	return b.left
}

// spent charges an end scan's wait, taken by take, that ended at now after waiting waited.
func (b *endWaitBudget) spent(now time.Time, waited time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refill(now)
	b.waiting--
	b.left = max(0, b.left-waited)
	b.total += waited
}

// limitScanBeforeEnd is the final scan of a run that just ended, run before its ended report is sent: central's
// OnRunEnded (a relaunch after a watchdog kill, a recovery) acts on that report, and a limit that only the end's scan
// finds (a run killed at Claude Code's limit prompt) would otherwise reach central after the relaunch was placed on
// the same account. The scan journals the limit without reporting it; the ended report that follows carries it. The
// wait is bounded by what endWaitBudget allows (at most limitEndBound): past it the report goes without the limit,
// and the end's own scan (runEndHooks) repeats the scan and reports a limit it finds.
func (a *Agent) limitScanBeforeEnd(ctx context.Context, runID string) {
	wait := a.endWait.take(time.Now())
	if wait <= 0 {
		return
	}
	start := time.Now()
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), wait)
	defer cancel()
	done := make(chan struct{})
	if !a.goTrack(func() {
		defer close(done)
		a.limitScanSend(sctx, runID, true, false)
	}) {
		a.endWait.spent(time.Now(), 0)
		return // draining: nothing will run, so nothing to wait for
	}
	select {
	case <-done:
	case <-sctx.Done():
	}
	now := time.Now()
	a.endWait.spent(now, now.Sub(start))
}

// limitStartOffset starts a run's limit scan at the end of its transcript as it is before the program starts. A
// resumed session shares its transcript with the runs before it, and the limit records they wrote are read past, not
// applied (notBefore), so reading the history again changes nothing and costs a whole pass over it. Taken before the
// program starts, so nothing the run writes is skipped. A transcript that does not exist yet starts at 0.
func (a *Agent) limitStartOffset(ctx context.Context, row runRow) {
	if row.Harness != harness.KindClaude || row.Limit.Offset != 0 {
		return
	}
	abs, _ := a.transcriptOf(ctx, row)
	if abs == "" {
		return
	}
	fi, err := os.Stat(abs)
	if err != nil || fi.Size() <= 0 {
		return
	}
	if err := a.j.setRunLimit(ctx, row.RunID, runLimit{Offset: fi.Size()}); err != nil {
		a.log.Debug("usage-limit start offset not journaled", slog.String(obs.FieldRunID, row.RunID))
	}
}

// limitScanSend is limitScan; send false journals a changed limit without sending a run report.
func (a *Agent) limitScanSend(ctx context.Context, runID string, final, send bool) bool {
	for {
		read, more := a.limitScanPass(ctx, runID, final, send)
		if !read || !more || ctx.Err() != nil {
			return read
		}
	}
}

// limitScanPass is one pass of limitScan: at most limitScanMax bytes. more reports that the pass stopped at the budget
// with more of the transcript left.
func (a *Agent) limitScanPass(ctx context.Context, runID string, final, send bool) (read, more bool) {
	if final {
		a.mu.Lock()
		if t, ok := a.limitTimers[runID]; ok {
			t.Stop()
			delete(a.limitTimers, runID)
		}
		a.mu.Unlock()
	}
	a.limitMu.Lock()
	defer a.limitMu.Unlock()
	if a.beforeLimitPass != nil {
		a.beforeLimitPass(runID, final, send)
	}
	r, err := a.j.getRun(ctx, runID)
	if err != nil || r.Harness != harness.KindClaude || (!final && ended(r.State)) {
		return false, false
	}
	if !final {
		// A run that is working with a limit still open is scanned again: its turn may be the auto-continuation that
		// ends the limit, and observe only kicks a scan when a turn ends.
		defer a.limitRearm(ctx, runID)
	}
	abs, _ := a.transcriptOf(ctx, r)
	if abs == "" {
		return false, false
	}
	fi, err := os.Stat(abs)
	if err != nil {
		return false, false
	}
	prev, seen := a.limitFiles[runID]
	replaced := seen && !os.SameFile(prev, fi)
	now := a.now()
	var notAfter time.Time
	if ended(r.State) {
		next, err := a.j.laterRunOfSession(ctx, r)
		if err != nil {
			return false, false // whose records these are is unknown
		}
		notAfter = next
	}
	p, err := scanLimitWithin(abs, r.Limit, replaced, now, time.UnixMicro(r.CreatedAt), notAfter)
	if err != nil {
		a.log.Debug("usage-limit scan failed", slog.String(obs.FieldRunID, runID))
		return false, false
	}
	if final {
		delete(a.limitFiles, runID)
	} else {
		if a.limitFiles == nil {
			a.limitFiles = map[string]os.FileInfo{}
		}
		a.limitFiles[runID] = fi
	}
	next := p.lim.normalized(now)
	if next.same(r.Limit) && next.Offset == r.Limit.Offset {
		return true, p.more
	}
	a.limitSend.Lock()
	defer a.limitSend.Unlock()
	if err := a.j.setRunLimit(ctx, runID, next); err != nil {
		return true, false // the offset did not move: another pass would read the same bytes again
	}
	if next.same(r.Limit) || !send {
		return true, p.more
	}
	// Shapes and counts only: never the transcript's text.
	a.log.Info("usage limit changed", slog.String(obs.FieldRunID, runID), slog.Bool("open", next.Kind != ""),
		slog.Bool("reset_known", next.ResetsAt != nil), slog.Int("records", p.records), slog.Int("skipped", p.skipped))
	// A central below minor 12 would get the report without its limit: nothing to tell it. A disconnected node's
	// next hello carries the journaled limit.
	if !a.protocolAtLeast(proto.MinorUsageLimit) {
		// Between the hello and the welcome the hello is already built: sendReport holds the run for the welcome.
		if a.holdingReports() {
			if cur, err := a.j.getRun(ctx, runID); err == nil {
				a.sendReport(ctx, cur)
			}
		}
		return true, p.more
	}
	if cur, err := a.j.getRun(ctx, runID); err == nil {
		a.sendReport(ctx, cur)
	}
	return true, p.more
}
