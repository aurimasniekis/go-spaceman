package messages

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// NoticeQueue queues idle-gated terminal input for a run (fleet.Service).
type NoticeQueue interface {
	// QueueNotice queues the notice; working lets the node also type it into a Claude Code turn, which queues it (ADR-0110).
	QueueNotice(ctx context.Context, tx *store.Tx, runID, text string, working bool) (string, error)
	KickRun(ctx context.Context, runID string)
}

// Notifier is the terminal-notice delivery adapter (SM-COMM-003): when a run's program is idle and something waits for
// it, it types a one-line notice into the terminal through safe input (refused by the node while the program is
// busy). The notice only says that something is waiting; the content is read through the agent's tools, and
// acknowledgement happens there too. It is event-driven (new messages, new human responses, a run turning idle) with a
// slow sweep for retries; nothing polls per space.
type Notifier struct {
	svc   *Service
	q     NoticeQueue
	log   *slog.Logger
	clock clock.Clock
	wake  chan struct{}

	mu   sync.Mutex
	last map[string]time.Time
	// queued holds, per run, the notice queued into its current turn that the node has not answered yet (ADR-0110,
	// ADR-0119): no other notice goes to the run while it is in flight. The node's answer releases it (accepted: the
	// next new batch may be noticed; refused: the same items are noticed again), and so do a new turn, the run at its
	// prompt again, or a fetch of its messages. Held in memory: a central restart may add one more.
	queued map[string]queuedNotice
	// errored holds, per run stopped at an API error (status error), the notices the node refused there: an agent that
	// doesn't type into such a run refuses every one, so they are spaced by noticeRetry, and after errorNoticeMax
	// refusals by errorNoticeSlow, until the run's next turn (ADR-0128). The pace doesn't stop, since a refusal may also
	// have a passing cause. Held in memory: a central restart starts over.
	errored map[string]erroredNotice

	// WhileWorking reports whether the space's notice_while_working is on (ADR-0110): a Claude Code run in the middle
	// of a turn is then a notice candidate, and its notice is queued into the turn. Nil: off.
	WhileWorking func(ctx context.Context, spaceID string) bool

	// ControlWanted is called from the sweep for each active space where something waits for control that no control
	// has seen and no control run is live (control auto-start, ADR-0056). Nil: nothing is started.
	ControlWanted func(ctx context.Context, spaceID string)
}

// Notice timing.
const (
	noticeEvery  = time.Minute     // at most one notice per run per minute
	noticeRetry  = 5 * time.Minute // a pending item (not yet delivered: neither accepted by the terminal nor fetched) is noticed again after this; delivered ones are not
	sweepEvery   = time.Minute
	noticePrefix = "SpaceMan:"
	// errorNoticeMax is how many refused notices one run stopped at an error gets noticeRetry apart; from then on
	// notices to it are errorNoticeSlow apart.
	errorNoticeMax  = 3
	errorNoticeSlow = time.Hour
)

// NewNotifier returns a notifier; Run starts it.
func NewNotifier(svc *Service, q NoticeQueue, log *slog.Logger, c clock.Clock) *Notifier {
	if c == nil {
		c = clock.System{}
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	n := &Notifier{svc: svc, q: q, log: obs.Component(log, "notifier"), clock: c, wake: make(chan struct{}, 1), last: map[string]time.Time{}, queued: map[string]queuedNotice{},
		errored: map[string]erroredNotice{}}
	svc.Kick = n.Kick
	svc.fetched = n.fetched
	return n
}

// queuedNotice is a notice queued into a working turn and not answered by the node yet.
type queuedNotice struct {
	turn int64
	cmd  string
}

// erroredNotice is what became of the notices for a run stopped at an error at one turn.
type erroredNotice struct {
	turn    int64
	cmd     string // the latest one
	refused int
	at      time.Time // when the latest notice was queued or refused
}

// refused counts a refused notice of a run stopped at an error.
func (n *Notifier) refused(commandID string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for id, e := range n.errored {
		if e.cmd == commandID {
			e.refused, e.at = e.refused+1, n.clock.Now()
			n.errored[id] = e
		}
	}
}

// answered forgets the notice a node command carried once the node has answered it (accepted or refused).
func (n *Notifier) answered(commandID string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for id, q := range n.queued {
		if q.cmd == commandID {
			delete(n.queued, id)
		}
	}
}

// fetched forgets a notice queued into the run's turn: the run has read its messages.
func (n *Notifier) fetched(runID string) {
	n.mu.Lock()
	delete(n.queued, runID)
	n.mu.Unlock()
}

// Kick asks for a sweep soon.
func (n *Notifier) Kick() {
	select {
	case n.wake <- struct{}{}:
	default:
	}
}

// Run sweeps until ctx ends: when kicked, every sweepEvery, and when the next scheduled message is due (ADR-0065).
func (n *Notifier) Run(ctx context.Context) {
	t := time.NewTimer(sweepEvery)
	defer t.Stop()
	for {
		if err := n.Sweep(ctx); err != nil && ctx.Err() == nil {
			n.log.Warn("notice sweep", obs.Err(err))
		}
		if !t.Stop() {
			select {
			case <-t.C:
			default:
			}
		}
		t.Reset(n.nextSweep(ctx))
		select {
		case <-ctx.Done():
			return
		case <-n.wake:
		case <-t.C:
		}
	}
}

// nextSweep is the time until the next sweep: sweepEvery, or sooner when a scheduled message falls due before then.
func (n *Notifier) nextSweep(ctx context.Context) time.Duration {
	now := n.svc.now()
	next, err := n.svc.s.R().NextScheduledMessage(ctx, micros(now))
	if err != nil || next == 0 {
		return sweepEvery
	}
	d := time.UnixMicro(next).Sub(now) + 10*time.Millisecond // a little after it is due
	return min(max(d, 10*time.Millisecond), sweepEvery)
}

// Sweep notifies every idle run that has something waiting.
func (n *Notifier) Sweep(ctx context.Context) error {
	runs, err := n.svc.s.R().ListNoticeCandidates(ctx)
	if err != nil {
		return err
	}
	if n.ControlWanted != nil {
		spaces, err := n.svc.s.R().ListSpacesWantingControl(ctx, micros(n.svc.now()))
		if err != nil {
			return err
		}
		for _, id := range spaces {
			n.ControlWanted(ctx, id)
		}
	}
	now := n.clock.Now()
	// Forget runs that are no longer candidates (ended, limited, blocked): the map keeps only live ones.
	cand := make(map[string]bool, len(runs))
	for _, r := range runs {
		cand[r.ID] = true
	}
	n.mu.Lock()
	for id := range n.queued {
		if !cand[id] {
			delete(n.queued, id)
		}
	}
	for id := range n.errored {
		if !cand[id] {
			delete(n.errored, id)
		}
	}
	n.mu.Unlock()
	for _, r := range runs {
		// A Claude Code run in the middle of a turn (working, no kind) takes a notice only where notice_while_working
		// is on, and none while one queued into the same turn waits for the node's answer (ADR-0110, ADR-0119). Each
		// notice names only items not announced before, so a turn gets one per new batch, at most one per minute. A run
		// seen at its prompt took any notice queued into its last turn.
		working := r.Status == "working" && r.StatusKind == ""
		if working && (r.Harness != "claude-code" || n.WhileWorking == nil || !n.WhileWorking(ctx, r.SpaceID)) {
			n.log.Debug("notice held: the run is in the middle of a turn", slog.String(obs.FieldRunID, r.ID), slog.String("harness", r.Harness))
			continue
		}
		n.mu.Lock()
		recent := now.Sub(n.last[r.ID]) < noticeEvery
		q, outstanding := n.queued[r.ID]
		if !working || outstanding && q.turn != r.Turn {
			delete(n.queued, r.ID)
			outstanding = false
		}
		e, held := n.errored[r.ID]
		if held && (r.Status != "error" || e.turn != r.Turn) {
			delete(n.errored, r.ID)
			held = false
		}
		wait := noticeRetry
		if e.refused >= errorNoticeMax {
			wait = errorNoticeSlow
		}
		held = held && e.refused > 0 && now.Sub(e.at) < wait
		n.mu.Unlock()
		if held {
			n.log.Debug("notice held: the node refuses input to the run stopped at an error", slog.String(obs.FieldRunID, r.ID), slog.Int("refused", e.refused))
			continue
		}
		if recent || outstanding {
			n.log.Debug("notice held", slog.String(obs.FieldRunID, r.ID), slog.Bool("rate_limited", recent), slog.Bool("in_flight", outstanding),
				slog.Bool("working", working))
			continue
		}
		cmd, err := n.notify(ctx, r, now, working) // marks the run's notice in flight inside its transaction
		if errors.Is(err, fleet.ErrTakenOver) {
			continue // an operator has taken over the terminal: the notice waits until the takeover ends (SM-UI-004)
		}
		if errors.Is(err, fleet.ErrLimitWaiting) {
			continue // the run reached a usage limit after the candidates were read: the notice waits for the clear
		}
		if err != nil {
			n.log.Warn("notice", slog.String(obs.FieldRunID, r.ID), obs.Err(err))
			continue
		}
		if cmd != "" {
			n.mu.Lock()
			n.last[r.ID] = now
			n.mu.Unlock()
			n.q.KickRun(ctx, r.ID)
		}
	}
	return nil
}

func due(noticed sql.NullInt64, now time.Time) bool {
	return !noticed.Valid || now.Sub(time.UnixMicro(noticed.Int64)) >= noticeRetry
}

// before reports whether a notice was never given or was given before t (a run's start).
func before(noticed sql.NullInt64, t int64) bool { return !noticed.Valid || noticed.Int64 < t }

// inherited reports whether m was made available (noticed or fetched) before the run started and is still not
// acknowledged: an earlier run of the same addressee saw it and ended without acknowledging it (for example a control
// whose account was refused). The run never saw it, so it is noticed once (SM-COMM-003); a refused notice clears
// noticed_at, so it is tried again.
func inherited(m db.Message, since int64) bool {
	return m.State == Available && m.AvailableAt.Valid && m.AvailableAt.Int64 < since && before(m.NoticedAt, since)
}

// humanNoticeable reports whether a human response needs a notice typed for it: it wakes the run and is pending and due
// (or a refused notice cleared it), or it was fetched before the run started and never acknowledged (the inherit case,
// as for messages). One fetched by the run itself, or one whose notice was accepted, has been shown. since is the
// run's start; zero disables the inherit case (Waiting).
func humanNoticeable(x db.ListHumanNotificationsForRow, now time.Time, since int64) bool {
	if x.Wake != 1 {
		return false // the policy says not to type into the terminal for it; the run reads it when it checks its messages
	}
	switch x.State {
	case "pending":
		return due(x.NoticedAt, now) || before(x.NoticedAt, since)
	case "delivered":
		return since > 0 && x.DeliveredAt.Valid && x.DeliveredAt.Int64 < since && before(x.NoticedAt, since)
	}
	return false
}

// notify queues one notice for the items waiting for r and returns its command ID ("": nothing waits).
func (n *Notifier) notify(ctx context.Context, r db.ListNoticeCandidatesRow, now time.Time, working bool) (string, error) {
	sent := ""
	err := n.svc.s.W().TxNamed(ctx, "messages.notice", func(tx *store.Tx) error {
		if sent != "" {
			// An earlier attempt was retried on ErrBusy: its command never committed, so its queued mark goes too.
			n.answered(sent)
			sent = ""
		}
		msgs, err := tx.Q.ListMessagesFor(ctx, Recipient{SpaceID: r.SpaceID, RunID: r.ID, Role: r.Role, InstanceID: r.InstanceID, Control: r.Kind == "control"}.listParams(n.svc.now(), 100))
		if err != nil {
			return err
		}
		var mids []string
		for _, m := range msgs {
			if !sentBy(m, r.ID) && (m.State == Stored && (due(m.NoticedAt, now) || before(m.NoticedAt, r.Since)) || inherited(m, r.Since)) {
				mids = append(mids, m.ID)
			}
		}
		ns, err := tx.Q.ListHumanNotificationsFor(ctx, db.ListHumanNotificationsForParams{SpaceID: r.SpaceID, RunID: r.ID, IsControl: b2i(r.Kind == "control"), Lim: 100})
		if err != nil {
			return err
		}
		var nids []string
		for _, x := range ns {
			if humanNoticeable(x, now, r.Since) {
				nids = append(nids, x.ID)
			}
		}
		if len(mids) == 0 && len(nids) == 0 {
			return nil
		}
		cmd, err := n.q.QueueNotice(ctx, tx, r.ID, noticeText(len(mids), len(nids)), working)
		if err != nil {
			return err
		}
		at := sql.NullInt64{Int64: tx.NowMicros(), Valid: true}
		if len(mids) > 0 {
			if err := tx.Q.SetMessageNotice(ctx, db.SetMessageNoticeParams{Command: cmd, Now: at, Ids: mids}); err != nil {
				return err
			}
		}
		if len(nids) > 0 {
			if err := tx.Q.SetNotificationNotice(ctx, db.SetNotificationNoticeParams{Command: cmd, Now: at, Ids: nids}); err != nil {
				return err
			}
		}
		sent = cmd
		if working {
			// Marked before the commit: the node cannot answer a command that is not committed yet, so its ack always
			// finds the mark (a mark stored after the commit could outlive an ack that landed in between).
			n.mu.Lock()
			n.queued[r.ID] = queuedNotice{turn: r.Turn, cmd: cmd}
			n.mu.Unlock()
		}
		if r.Status == "error" {
			n.mu.Lock()
			e := n.errored[r.ID] // of this turn, or none (Sweep)
			// The command before the commit, so its ack finds it; the time of the notice only once one was queued.
			e.turn, e.cmd = r.Turn, cmd
			n.errored[r.ID] = e
			n.mu.Unlock()
			tx.AfterCommit(func() {
				n.mu.Lock()
				defer n.mu.Unlock()
				if e, ok := n.errored[r.ID]; ok && e.cmd == cmd {
					e.at = now
					n.errored[r.ID] = e
				}
			})
		}
		tx.AfterCommit(func() {
			n.log.Info("notice queued", slog.String(obs.FieldRunID, r.ID), slog.String("command.id", cmd), slog.Bool("working", working),
				slog.Int("messages", len(mids)), slog.Int("human", len(nids)))
		})
		return nil
	})
	if err != nil && sent != "" {
		n.answered(sent) // the transaction failed or rolled back: the command never existed
		sent = ""
	}
	return sent, err
}

// noticeText is the single line typed into the terminal: it carries no message content (that is read through the
// tools, as data rather than as a prompt).
func noticeText(msgs, human int) string {
	var parts []string
	if msgs > 0 {
		parts = append(parts, plural(msgs, "new message", "new messages"))
	}
	if human > 0 {
		parts = append(parts, plural(human, "human response", "human responses"))
	}
	return fmt.Sprintf("%s %s waiting for you. Call the spaceman_messages tool to read them, then acknowledge each with spaceman_message_ack.",
		noticePrefix, strings.Join(parts, " and "))
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// OnCommandAck marks the items a notice announced as available once the node accepted it (fleet.Options.OnCommandAck).
// A refused notice (the program was busy) leaves them stored and due again at once: the run's next idle report (or
// the sweep) tries again, instead of waiting out the retry interval meant for notices that were typed.
func (n *Notifier) OnCommandAck(ctx context.Context, tx *store.Tx, commandID, result, reason string) error {
	// The node answered: a notice queued into a working turn is no longer in flight (ADR-0119). Refused, its items are
	// noticed again; accepted, the next new batch may be. Either way the per-run minute still applies.
	tx.AfterCommit(func() {
		n.answered(commandID)
		if result != proto.AckAccepted {
			// The hold of a run found at the agent's start ends in seconds, so it is not a failed delivery.
			if reason != proto.RefusedUnread {
				n.refused(commandID)
			}
			// Only the node's fixed texts (busy, at a dialog, taken over, send failed) are logged, never input text.
			n.log.Info("input refused by the node", slog.String("command.id", commandID), slog.String("result", result),
				slog.String(proto.RefusalKey, proto.KnownRefusal(reason)))
		}
	})
	if result != proto.AckAccepted {
		if err := tx.Q.ClearRefusedMessageNotice(ctx, commandID); err != nil {
			return err
		}
		return tx.Q.ClearRefusedNotificationNotice(ctx, commandID)
	}
	now := sql.NullInt64{Int64: tx.NowMicros(), Valid: true}
	rows, err := tx.Q.ListMessagesByNotice(ctx, commandID)
	if err != nil || len(rows) == 0 {
		if err == nil {
			_, err = tx.Q.MarkNotificationNoticeAccepted(ctx, db.MarkNotificationNoticeAcceptedParams{Now: now, Command: commandID})
		}
		return err
	}
	if _, err := tx.Q.MarkNoticeAccepted(ctx, db.MarkNoticeAcceptedParams{Now: now, Command: commandID}); err != nil {
		return err
	}
	if _, err := tx.Q.MarkNotificationNoticeAccepted(ctx, db.MarkNotificationNoticeAcceptedParams{Now: now, Command: commandID}); err != nil {
		return err
	}
	for _, m := range rows {
		if err := n.svc.changes.Record(ctx, tx, m.SpaceID, "message", m.ID, "updated", m.Version+1); err != nil {
			return err
		}
	}
	return nil
}
