// Package retention deletes data whose retention period passed (SM-REC-003, SM-HUI-007, SM-ATT-006, SM-SPACE-001,
// SM-OBS-003; ADR-0045).
//
// Retention periods are limits: an installation default in `limits:` and an optional override per space
// (internal/limits). Audit retention is installation-wide (`retention.audit_days`). One daily pass, driven by central's
// shared deadline timer, applies them all: nothing polls per space. Every deletion is audited and recorded in the change
// feed, in the same transaction as the database change; files are removed before that transaction, never inside it.
//
// The pass never deletes what open work still uses: recordings of active runs, attachments of open inbox items (or of
// items whose task or human action is open), and finished human actions that an open task, an open follow-up, an open
// inbox item or an unacknowledged response still refers to. It does not run at all while a restore has not been
// acknowledged, so a restored installation keeps everything until an administrator has looked at it.
package retention

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/backup"
	"github.com/aurimasniekis/go-spaceman/internal/changefeed"
	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/diskusage"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/limits"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/requesterfiles"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
	"github.com/aurimasniekis/go-spaceman/internal/worktrees"
)

// Triggers and states of a pass.
const (
	TriggerScheduled = "scheduled"
	TriggerManual    = "manual"

	StateRunning     = "running"
	StateSucceeded   = "succeeded"
	StateFailed      = "failed"
	StateInterrupted = "interrupted"
)

// Kinds of deleted data (keys of Counts).
const (
	KindRecordings   = "recordings"
	KindTranscripts  = "transcripts"
	KindAttachments  = "attachments"
	KindHumanActions = "human_actions"
	KindAudit        = "audit_events"
	KindTelegram     = "telegram_messages"
	KindWorktrees    = "worktrees" // worktrees the node removed (ADR-0107 decision 4)

	// The usage ledger and the closed limit rows (ADR-0090, Q9): counts of rows deleted; rolled-up hourly rows count
	// under KindUsageBuckets too.
	KindUsageBuckets    = "usage_buckets"
	KindWindowSamples   = "account_window_samples"
	KindLedgerMarks     = "usage_ledger_marks"
	KindUsageLimits     = "usage_limits"
	KindLimitWaits      = "limit_waits"
	KindAccountSwitches = "account_switches"

	// KindDiskUsageDaily counts the daily disk usage totals deleted (ADR-0121).
	KindDiskUsageDaily = "disk_usage_daily"
	// KindEventFacts counts the event-wait facts deleted after 72 hours (ADR-0123) and the merged pull requests deleted
	// after a year (ADR-0107 decision 10).
	KindEventFacts = "event_facts"
	// KindEventWaitCoverage counts the event-wait repository coverage rows deleted after 30 days (ADR-0123).
	KindEventWaitCoverage = "event_wait_coverage"
	// KindEventWaits counts the agents' event waits deleted 30 days after they resolved (ADR-0123).
	KindEventWaits = "event_waits"
)

// DiskUsageDailyDays is how long the daily disk usage totals are kept (ADR-0121 §9 Q3).
const DiskUsageDailyDays = diskusage.DailyDays

// Bounds of the worktree step of a pass (ADR-0107 decision 4): at most WorktreeBatchPerSpace removals are asked for one
// space and WorktreeBatchPerPass in the whole pass; what is left is picked up by the next daily pass.
const (
	WorktreeBatchPerSpace = 10
	WorktreeBatchPerPass  = 50
)

// InquiryDays is how long central keeps the recording and transcript of an inquiry run after it ended: they hold the
// inquiry's text (SM-INQ-020). A space's own periods don't lengthen it.
const InquiryDays = 30

// Actor is who retention deletions are attributed to.
var Actor = audit.Actor{Type: audit.ActorSystem, ID: "retention"}

// ErrRunning means a pass is already running.
var ErrRunning = apperr.New(apperr.CodeConflict, "a retention pass is already running; wait for it to finish")

// ErrRestorePending means the installation was restored and the restore was not acknowledged yet.
var ErrRestorePending = apperr.New(apperr.CodePrecondition,
	"central was restored from a backup and the restore is not acknowledged yet: retention deletes nothing until an administrator acknowledges it")

// Options configure the service.
type Options struct {
	// AuditDays is the installation's audit retention (0: keep forever).
	AuditDays int64
	// Interval is the time between scheduled passes (default 24 h).
	Interval time.Duration
	// FirstDelay is the wait after start before the first scheduled pass when none ran yet (default 10 minutes).
	FirstDelay time.Duration
	// Batch bounds the candidates of one kind read at once in one space (default 500); a pass loops until done.
	Batch int64
	// DeleteRecording deletes central's copy of a run's recording and records it (fleet.Service.DeleteRecording).
	DeleteRecording func(ctx context.Context, actor audit.Actor, spaceID, runID string, details map[string]any) error
	// DeleteTranscript deletes a run's stored transcript and records it (usage.Service.DeleteTranscript).
	DeleteTranscript func(ctx context.Context, actor audit.Actor, spaceID, runID string) error
	// AfterPass runs after a pass that deleted attachments (attachment content garbage collection), outside any
	// transaction.
	AfterPass func(ctx context.Context)
	// PruneWorktrees asks the space's node to remove up to limit worktrees of finished work that ended at least days ago
	// (worktrees.Service.PruneSpace; ADR-0107 decision 4). Nil: worktrees are not pruned.
	PruneWorktrees func(ctx context.Context, actor audit.Actor, spaceID string, days int64, limit int) (worktrees.PruneSummary, error)
	// NotifyWorktreeCleanup sends the space's control the message that asks it to tidy its repositories, at most once
	// every days days (worktrees.Service.NotifyCleanup; ADR-0107 decision 5). Nil: no message.
	NotifyWorktreeCleanup func(ctx context.Context, spaceID string, days int64) (bool, error)
	// WorktreeBatchPerPass overrides WorktreeBatchPerPass (tests); 0 keeps the constant.
	WorktreeBatchPerPass int
	// PruneEventFacts deletes the event-wait facts and coverage past their retention (eventwaits.Service.Prune,
	// ADR-0123). Nil: they are kept.
	PruneEventFacts func(ctx context.Context) (facts, coverage int64, err error)
	// PruneEventWaits deletes event waits resolved more than 30 days ago (eventwaits.Service.PruneWaits). Nil: kept.
	PruneEventWaits func(ctx context.Context) (int64, error)
	Clock           clock.Clock
	Log             *slog.Logger
}

// Service runs retention passes.
type Service struct {
	s       *store.Store
	audit   *audit.Writer
	changes *changefeed.Recorder
	limits  *limits.Service
	o       Options

	mu        sync.Mutex
	busy      bool
	startedAt time.Time
	wg        sync.WaitGroup
	base      context.Context
	// worktreeFrom is the space the next pass starts its worktree step at: the one after where the last pass spent
	// the whole batch, so spaces late in the list are not starved. In memory: a restart starts at the first space.
	worktreeFrom string
}

// New returns the service.
func New(s *store.Store, aw *audit.Writer, ch *changefeed.Recorder, lim *limits.Service, o Options) *Service {
	if o.Clock == nil {
		o.Clock = clock.System{}
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.Interval <= 0 {
		o.Interval = 24 * time.Hour
	}
	if o.FirstDelay <= 0 {
		o.FirstDelay = 10 * time.Minute
	}
	if o.Batch <= 0 {
		o.Batch = 500
	}
	return &Service{s: s, audit: aw, changes: ch, limits: lim, o: o, startedAt: o.Clock.Now(), base: context.Background()}
}

// Counts are the deletions of a pass by kind.
type Counts map[string]int64

// Pass is one retention pass.
type Pass struct {
	ID          string     `json:"id"`
	Trigger     string     `json:"trigger" enum:"scheduled,manual"`
	RequestedBy string     `json:"requested_by,omitempty"`
	State       string     `json:"state" enum:"running,succeeded,failed,interrupted"`
	StartedAt   time.Time  `json:"started_at"`
	FinishedAt  *time.Time `json:"finished_at,omitempty"`
	Deleted     Counts     `json:"deleted" doc:"Deletions by kind: recordings, transcripts, attachments, human_actions, audit_events"`
	Error       string     `json:"error,omitempty"`
}

func passFromRow(r db.RetentionPass) Pass {
	p := Pass{ID: r.ID, Trigger: r.Trigger, RequestedBy: r.RequestedBy, State: r.State, StartedAt: time.UnixMicro(r.StartedAt).UTC(), Deleted: Counts{},
		Error: r.Error}
	if r.FinishedAt.Valid {
		t := time.UnixMicro(r.FinishedAt.Int64).UTC()
		p.FinishedAt = &t
	}
	_ = json.Unmarshal([]byte(r.DeletedJson), &p.Deleted)
	return p
}

// Default is one retention period's installation default.
type Default struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Days  int64  `json:"days" doc:"0: kept until deleted or the space is purged"`
}

// Status is the retention overview.
type Status struct {
	Interval  string    `json:"interval"`
	AuditDays int64     `json:"audit_days" doc:"Installation-wide audit retention (0: kept forever)"`
	Defaults  []Default `json:"defaults" doc:"Installation defaults of the per-space retention periods (spaces override them in their limits)"`
	// NextAt is when the next scheduled pass is due; absent while a restore is not acknowledged.
	NextAt *time.Time `json:"next_at,omitempty"`
	// Blocked explains why no pass runs (a restore that is not acknowledged).
	Blocked     string        `json:"blocked,omitempty"`
	Busy        bool          `json:"busy"`
	Passes      []Pass        `json:"passes" doc:"Recent passes, newest first"`
	AuditPruned *audit.Pruned `json:"audit_pruned,omitempty" doc:"The audit log's pruned prefix, when retention deleted audit events"`
}

// Status returns the retention overview.
func (svc *Service) Status(ctx context.Context) (*Status, error) {
	out := &Status{Interval: svc.o.Interval.String(), AuditDays: svc.o.AuditDays, Defaults: []Default{}, Passes: []Pass{}}
	for _, d := range limits.Defs {
		for _, k := range limits.RetentionKeys {
			if d.Key == k {
				out.Defaults = append(out.Defaults, Default{Key: k, Label: d.Label, Days: svc.limits.Default(k)})
			}
		}
	}
	svc.mu.Lock()
	out.Busy = svc.busy
	svc.mu.Unlock()
	blocked, err := svc.restorePending(ctx)
	if err != nil {
		return nil, err
	}
	if blocked {
		out.Blocked = ErrRestorePending.Error()
	} else if next, err := svc.nextAt(ctx); err == nil {
		out.NextAt = &next
	}
	rows, err := svc.s.R().ListRetentionPasses(ctx, 20)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		out.Passes = append(out.Passes, passFromRow(r))
	}
	if out.AuditPruned, err = audit.PrunedPrefix(ctx, svc.s.R()); err != nil {
		return nil, err
	}
	return out, nil
}

func (svc *Service) restorePending(ctx context.Context) (bool, error) {
	rs, err := backup.LoadRestoreState(ctx, svc.s.R())
	if err != nil {
		return false, err
	}
	return rs != nil && rs.AcknowledgedAt == nil, nil
}

// nextAt is an interval after the last pass started, or FirstDelay after start when none ran.
func (svc *Service) nextAt(ctx context.Context) (time.Time, error) {
	last, err := svc.s.R().LastRetentionPass(ctx)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		svc.mu.Lock()
		defer svc.mu.Unlock()
		return svc.startedAt.Add(svc.o.FirstDelay), nil
	case err != nil:
		return time.Time{}, err
	}
	return time.UnixMicro(last.StartedAt).UTC().Add(svc.o.Interval), nil
}

// Next is when the next scheduled pass is due (zero while a restore is not acknowledged or a pass runs). It is one of
// the jobs of central's single deadline timer.
func (svc *Service) Next(ctx context.Context) (time.Time, error) {
	svc.mu.Lock()
	busy := svc.busy
	svc.mu.Unlock()
	if busy {
		return time.Time{}, nil
	}
	if blocked, err := svc.restorePending(ctx); err != nil || blocked {
		return time.Time{}, err
	}
	return svc.nextAt(ctx)
}

// Due starts the scheduled pass in the background when it is due. It returns 1 when it started one.
func (svc *Service) Due(ctx context.Context) (int, error) {
	next, err := svc.Next(ctx)
	if err != nil || next.IsZero() || svc.o.Clock.Now().Before(next) {
		return 0, err
	}
	p, err := svc.begin(ctx, audit.System, TriggerScheduled)
	if errors.Is(err, ErrRunning) || errors.Is(err, ErrRestorePending) {
		return 0, nil
	} else if err != nil {
		return 0, err
	}
	svc.wg.Add(1)
	go func() { //nolint:contextcheck // the pass outlives the timer round; it runs under the service context (ends at shutdown)
		defer svc.wg.Done()
		_, _ = svc.finish(svc.baseCtx(), p)
	}()
	return 1, nil
}

// Bind sets the context background passes run under (it ends at shutdown).
func (svc *Service) Bind(ctx context.Context) {
	svc.mu.Lock()
	svc.base, svc.startedAt = ctx, svc.o.Clock.Now()
	svc.mu.Unlock()
}

func (svc *Service) baseCtx() context.Context {
	svc.mu.Lock()
	defer svc.mu.Unlock()
	return svc.base
}

// Wait blocks until background passes started so far have finished (tests and shutdown).
func (svc *Service) Wait() { svc.wg.Wait() }

// Recover marks passes that a restart interrupted.
func (svc *Service) Recover(ctx context.Context) error {
	return svc.s.W().TxNamed(ctx, "retention.recover", func(tx *store.Tx) error {
		_, err := tx.Q.InterruptRetentionPasses(ctx, sql.NullInt64{Int64: tx.NowMicros(), Valid: true})
		return err
	})
}

// Run runs a pass now and returns it when it has finished (an administrator's manual pass).
func (svc *Service) Run(ctx context.Context, actor audit.Actor) (*Pass, error) {
	p, err := svc.begin(ctx, actor, TriggerManual)
	if err != nil {
		return nil, err
	}
	return svc.finish(ctx, p)
}

// begin claims the service and records a running pass.
func (svc *Service) begin(ctx context.Context, actor audit.Actor, trigger string) (*Pass, error) {
	if blocked, err := svc.restorePending(ctx); err != nil {
		return nil, err
	} else if blocked {
		return nil, ErrRestorePending
	}
	svc.mu.Lock()
	if svc.busy {
		svc.mu.Unlock()
		return nil, ErrRunning
	}
	svc.busy = true
	svc.mu.Unlock()
	p := &Pass{ID: ids.New(ids.Retention), Trigger: trigger, RequestedBy: actor.ID, State: StateRunning, Deleted: Counts{}}
	err := svc.s.W().TxNamed(ctx, "retention.start", func(tx *store.Tx) error {
		p.StartedAt = tx.Now
		if err := tx.Q.InsertRetentionPass(ctx, db.InsertRetentionPassParams{ID: p.ID, Trigger: trigger, RequestedBy: actor.ID, StartedAt: tx.NowMicros()}); err != nil {
			return err
		}
		if err := svc.changes.Record(ctx, tx, "", "retention_pass", p.ID, changefeed.Created, 0); err != nil {
			return err
		}
		_, err := svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: "retention.started", Target: audit.Target{Type: "retention_pass", ID: p.ID},
			Details: map[string]any{"trigger": trigger}})
		return err
	})
	if err != nil {
		svc.release()
		return nil, err
	}
	return p, nil
}

func (svc *Service) release() {
	svc.mu.Lock()
	svc.busy = false
	svc.mu.Unlock()
}

// finish does the pass's work and records its outcome.
func (svc *Service) finish(ctx context.Context, p *Pass) (*Pass, error) {
	defer svc.release()
	log := svc.o.Log.With(slog.String("retention.pass", p.ID))
	counts, werr := svc.work(ctx)
	p.Deleted, p.State = counts, StateSucceeded
	if werr != nil {
		p.State, p.Error = StateFailed, truncate(werr.Error(), 1000)
		log.Warn("retention pass failed", obs.Err(werr))
	} else {
		log.Info("retention pass finished", slog.Any("deleted", map[string]int64(counts)))
	}
	if counts[KindAttachments] > 0 && svc.o.AfterPass != nil {
		svc.o.AfterPass(ctx)
	}
	js, _ := json.Marshal(counts)
	err := svc.s.W().TxNamed(context.WithoutCancel(ctx), "retention.finish", func(tx *store.Tx) error {
		t := tx.Now
		p.FinishedAt = &t
		if err := tx.Q.FinishRetentionPass(ctx, db.FinishRetentionPassParams{State: p.State, FinishedAt: sql.NullInt64{Int64: tx.NowMicros(), Valid: true},
			DeletedJson: string(js), Error: p.Error, ID: p.ID}); err != nil {
			return err
		}
		if err := svc.changes.Record(ctx, tx, "", "retention_pass", p.ID, changefeed.Updated, 0); err != nil {
			return err
		}
		outcome := audit.OutcomeSuccess
		if p.State != StateSucceeded {
			outcome = audit.OutcomeFailure
		}
		d := map[string]any{"trigger": p.Trigger}
		for k, v := range counts {
			d[k] = v
		}
		_, err := svc.audit.Append(ctx, tx, audit.Event{Actor: audit.System, Action: "retention.finished", Target: audit.Target{Type: "retention_pass", ID: p.ID},
			Outcome: outcome, Details: d})
		return err
	})
	if err != nil {
		return p, err
	}
	return p, werr
}

// rotate starts the space list at the space the last pass's worktree budget ran out before (worktreeFrom).
func (svc *Service) rotate(spaces []db.ListRetentionSpacesRow) []db.ListRetentionSpacesRow {
	svc.mu.Lock()
	from := svc.worktreeFrom
	svc.mu.Unlock()
	for i, sp := range spaces {
		if sp.ID == from && i > 0 {
			return append(slices.Clone(spaces[i:]), spaces[:i]...)
		}
	}
	return spaces
}

// work applies every space's retention and the audit retention. It continues past a failing space and reports the
// first error.
func (svc *Service) work(ctx context.Context) (Counts, error) {
	counts := Counts{}
	spaces, err := svc.s.R().ListRetentionSpaces(ctx)
	if err != nil {
		return counts, err
	}
	var errs []error
	worktreeBudget := WorktreeBatchPerPass
	if svc.o.WorktreeBatchPerPass > 0 {
		worktreeBudget = svc.o.WorktreeBatchPerPass
	}
	spaces = svc.rotate(spaces)
	for i, sp := range spaces {
		if ctx.Err() != nil {
			return counts, ctx.Err()
		}
		before := worktreeBudget
		c, err := svc.space(ctx, sp.ID, &worktreeBudget)
		if before > 0 && worktreeBudget <= 0 {
			svc.mu.Lock()
			svc.worktreeFrom = spaces[(i+1)%len(spaces)].ID
			svc.mu.Unlock()
		}
		for k, v := range c {
			counts[k] += v
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	if svc.o.AuditDays > 0 {
		n, err := svc.pruneAudit(ctx)
		counts[KindAudit] += n
		if err != nil {
			errs = append(errs, err)
		}
	}
	if err := svc.pruneInquiryRuns(ctx, counts); err != nil {
		errs = append(errs, err)
	}
	n, err := svc.pruneTelegramMessages(ctx)
	counts[KindTelegram] += n
	if err != nil {
		errs = append(errs, err)
	}
	if err := svc.pruneUsageLedger(ctx, counts); err != nil {
		errs = append(errs, err)
	}
	n, err = svc.pruneDiskUsageDaily(ctx)
	counts[KindDiskUsageDaily] += n
	if err != nil {
		errs = append(errs, err)
	}
	if svc.o.PruneEventFacts != nil {
		facts, coverage, err := svc.o.PruneEventFacts(ctx)
		counts[KindEventFacts] += facts
		counts[KindEventWaitCoverage] += coverage
		if err != nil {
			errs = append(errs, err)
		}
	}
	if svc.o.PruneEventWaits != nil {
		n, err := svc.o.PruneEventWaits(ctx)
		counts[KindEventWaits] += n
		if err != nil {
			errs = append(errs, err)
		}
	}
	return counts, errors.Join(errs...)
}

// TelegramMessageDays is how long the bot keeps the (chat, message) mappings of its cards (ADR-0083); the mappings only
// let a card be edited, and an older card is sent again instead.
const TelegramMessageDays = 30

// telegramPruneBatch bounds the rows one write transaction deletes.
const telegramPruneBatch = 200

// pruneTelegramMessages deletes the bot's message mappings older than TelegramMessageDays, in short transactions.
func (svc *Service) pruneTelegramMessages(ctx context.Context) (int64, error) {
	cutoff := svc.o.Clock.Now().Add(-TelegramMessageDays * 24 * time.Hour).UnixMicro()
	var total int64
	for ctx.Err() == nil {
		var n int64
		err := svc.s.W().TxNamed(ctx, "retention.telegram_messages", func(tx *store.Tx) error {
			var err error
			n, err = tx.Q.PruneTelegramMessages(ctx, db.PruneTelegramMessagesParams{Cutoff: cutoff, Lim: telegramPruneBatch})
			return err
		})
		if err != nil {
			return total, err
		}
		total += n
		if n < telegramPruneBatch {
			break
		}
	}
	return total, nil
}

// space applies one space's retention periods.
// budget is what is left of the pass's worktree removals (WorktreeBatchPerPass); the worktree step spends from it.
func (svc *Service) space(ctx context.Context, spaceID string, budget *int) (Counts, error) {
	counts := Counts{}
	v, err := svc.limits.For(ctx, svc.s.R(), spaceID)
	if err != nil {
		return counts, err
	}
	now := svc.o.Clock.Now()
	cutoff := func(key string) (int64, int64, bool) {
		days := v.Get(key)
		if days <= 0 {
			return 0, 0, false
		}
		return now.Add(-time.Duration(days) * 24 * time.Hour).UnixMicro(), days, true
	}
	details := func(days int64, extra map[string]any) map[string]any {
		d := map[string]any{"reason": "retention", "retention_days": days}
		maps.Copy(d, extra)
		return d
	}
	var errs []error
	if c, days, ok := cutoff(limits.RetainRecordings); ok && svc.o.DeleteRecording != nil {
		n, err := svc.loop(ctx, func() ([]string, error) {
			return svc.s.R().RetainableRecordings(ctx, db.RetainableRecordingsParams{SpaceID: spaceID, Cutoff: sql.NullInt64{Int64: c, Valid: true}, Lim: svc.o.Batch})
		}, func(id string) error { return svc.o.DeleteRecording(ctx, Actor, spaceID, id, details(days, nil)) })
		counts[KindRecordings] += n
		errs = append(errs, err)
	}
	if c, _, ok := cutoff(limits.RetainTranscripts); ok && svc.o.DeleteTranscript != nil {
		n, err := svc.loop(ctx, func() ([]string, error) {
			return svc.s.R().RetainableTranscripts(ctx, db.RetainableTranscriptsParams{SpaceID: spaceID, Cutoff: c, Lim: svc.o.Batch})
		}, func(id string) error { return svc.o.DeleteTranscript(ctx, Actor, spaceID, id) })
		counts[KindTranscripts] += n
		errs = append(errs, err)
	}
	if c, days, ok := cutoff(limits.RetainHumanActions); ok {
		n, err := svc.humanActions(ctx, spaceID, c, days)
		counts[KindHumanActions] += n
		errs = append(errs, err)
	}
	if c, days, ok := cutoff(limits.RetainAttachments); ok {
		n, err := svc.attachments(ctx, spaceID, c, days)
		counts[KindAttachments] += n
		errs = append(errs, err)
	}
	if days := v.Get(limits.WorktreeRetention); days > 0 && svc.o.PruneWorktrees != nil && *budget > 0 {
		sum, err := svc.o.PruneWorktrees(ctx, Actor, spaceID, days, min(WorktreeBatchPerSpace, *budget))
		*budget -= sum.Requested
		counts[KindWorktrees] += int64(sum.Removed)
		errs = append(errs, err)
	}
	if days := v.Get(limits.WorktreeCleanupMessage); days > 0 && svc.o.NotifyWorktreeCleanup != nil {
		if _, err := svc.o.NotifyWorktreeCleanup(ctx, spaceID, days); err != nil {
			errs = append(errs, err)
		}
	}
	return counts, errors.Join(errs...)
}

// loop deletes the candidates list returns, batch after batch, until a batch deletes nothing new. A candidate that
// fails to delete is skipped for the rest of the pass.
func (svc *Service) loop(ctx context.Context, list func() ([]string, error), del func(id string) error) (int64, error) {
	var n int64
	failed := map[string]bool{}
	var errs []error
	for ctx.Err() == nil {
		ids, err := list()
		if err != nil {
			return n, err
		}
		progress := false
		for _, id := range ids {
			if failed[id] {
				continue
			}
			if err := del(id); err != nil {
				if apperr.CodeOf(err) != apperr.CodeNotFound {
					errs = append(errs, err)
				}
				failed[id] = true
				continue
			}
			n++
			progress = true
		}
		if !progress || int64(len(ids)) < svc.o.Batch {
			break
		}
	}
	return n, errors.Join(errs...)
}

func (svc *Service) humanActions(ctx context.Context, spaceID string, cutoff, days int64) (int64, error) {
	versions := map[string]int64{}
	return svc.loop(ctx, func() ([]string, error) {
		rows, err := svc.s.R().RetainableHumanActions(ctx, db.RetainableHumanActionsParams{SpaceID: spaceID, Cutoff: cutoff, Lim: svc.o.Batch})
		out := make([]string, 0, len(rows))
		for _, r := range rows {
			versions[r.ID] = r.Version
			out = append(out, r.ID)
		}
		return out, err
	}, func(id string) error {
		return svc.s.W().TxNamed(ctx, "retention.human_action", func(tx *store.Tx) error {
			cur, err := tx.Q.GetHumanAction(ctx, id)
			if err != nil {
				return err
			}
			// Re-checked inside the transaction: still finished, unchanged since it was listed, and referred to by nothing open.
			still, err := tx.Q.RetainableHumanActions(ctx, db.RetainableHumanActionsParams{SpaceID: spaceID, OnlyID: sql.NullString{String: id, Valid: true},
				Cutoff: cutoff, Lim: 1})
			if err != nil {
				return err
			}
			if len(still) == 0 {
				return apperr.New(apperr.CodeNotFound, "in use again")
			}
			n, err := tx.Q.DeleteFinishedHumanAction(ctx, db.DeleteFinishedHumanActionParams{ID: id, Version: versions[id]})
			if err != nil {
				return err
			}
			if n == 0 {
				return apperr.New(apperr.CodeNotFound, "changed meanwhile")
			}
			if err := svc.changes.Record(ctx, tx, spaceID, "human_action", id, changefeed.Deleted, cur.Version); err != nil {
				return err
			}
			_, err = svc.audit.Append(ctx, tx, audit.Event{Actor: Actor, Action: "human_action.deleted", Target: audit.Target{Type: "human_action", ID: id},
				Details: map[string]any{"space_id": spaceID, "reason": "retention", "retention_days": days, "status": cur.Status, "type": cur.Type}})
			return err
		})
	})
}

func (svc *Service) attachments(ctx context.Context, spaceID string, cutoff, days int64) (int64, error) {
	sizes := map[string]int64{}
	// A file handed to a requester stays at least requesterfiles.MinRetention, however short the space's period (ADR-0132).
	handed := svc.o.Clock.Now().Add(-requesterfiles.MinRetention).UnixMicro()
	return svc.loop(ctx, func() ([]string, error) {
		rows, err := svc.s.R().RetainableAttachments(ctx, db.RetainableAttachmentsParams{SpaceID: spaceID, Cutoff: cutoff, HandedBefore: handed, Lim: svc.o.Batch})
		out := make([]string, 0, len(rows))
		for _, r := range rows {
			sizes[r.ID] = r.Size
			out = append(out, r.ID)
		}
		return out, err
	}, func(id string) error {
		return svc.s.W().TxNamed(ctx, "retention.attachment", func(tx *store.Tx) error {
			// Re-checked inside the transaction: an item may have been reopened since the attachment was listed.
			still, err := tx.Q.RetainableAttachments(ctx, db.RetainableAttachmentsParams{SpaceID: spaceID, OnlyID: sql.NullString{String: id, Valid: true},
				Cutoff: cutoff, HandedBefore: handed, Lim: 1})
			if err != nil {
				return err
			}
			if len(still) == 0 {
				return apperr.New(apperr.CodeNotFound, "in use again")
			}
			if n, err := tx.Q.DeleteAttachment(ctx, id); err != nil || n == 0 {
				return err
			}
			if err := svc.changes.Record(ctx, tx, spaceID, "attachment", id, changefeed.Deleted, 0); err != nil {
				return err
			}
			_, err = svc.audit.Append(ctx, tx, audit.Event{Actor: Actor, Action: "attachment.deleted", Target: audit.Target{Type: "attachment", ID: id},
				Details: map[string]any{"space_id": spaceID, "reason": "retention", "retention_days": days, "size": sizes[id]}})
			return err
		})
	})
}

// pruneAudit deletes audit events older than the installation's audit retention, in batches.
func (svc *Service) pruneAudit(ctx context.Context) (int64, error) {
	cutoff := svc.o.Clock.Now().Add(-time.Duration(svc.o.AuditDays) * 24 * time.Hour).UnixMicro()
	var total int64
	for ctx.Err() == nil {
		var n, through int64
		err := svc.s.W().TxNamed(ctx, "retention.audit", func(tx *store.Tx) error {
			var err error
			if n, through, err = svc.audit.Prune(ctx, tx, cutoff, Actor); err != nil || n == 0 {
				return err
			}
			return svc.changes.Record(ctx, tx, "", "audit", strconv.FormatInt(through, 10), changefeed.Deleted, 0)
		})
		if err != nil {
			return total, err
		}
		total += n
		if n < audit.PruneBatch {
			break
		}
	}
	return total, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
