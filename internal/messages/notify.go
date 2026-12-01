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
	QueueNotice(ctx context.Context, tx *store.Tx, runID, text string) (string, error)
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

	// ControlWanted is called from the sweep for each active space where something waits for control that no control
	// has seen and no control run is live (control auto-start, ADR-0056). Nil: nothing is started.
	ControlWanted func(ctx context.Context, spaceID string)
}

// Notice timing.
const (
	noticeEvery  = time.Minute     // at most one notice per run per minute
	noticeRetry  = 5 * time.Minute // an item noticed but not fetched is noticed again after this
	sweepEvery   = time.Minute
	noticePrefix = "SpaceMan:"
)

// NewNotifier returns a notifier; Run starts it.
func NewNotifier(svc *Service, q NoticeQueue, log *slog.Logger, c clock.Clock) *Notifier {
	if c == nil {
		c = clock.System{}
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	n := &Notifier{svc: svc, q: q, log: obs.Component(log, "notifier"), clock: c, wake: make(chan struct{}, 1), last: map[string]time.Time{}}
	svc.Kick = n.Kick
	return n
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
	for _, r := range runs {
		n.mu.Lock()
		recent := now.Sub(n.last[r.ID]) < noticeEvery
		n.mu.Unlock()
		if recent {
			continue
		}
		sent, err := n.notify(ctx, r, now)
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
		if sent {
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

func (n *Notifier) notify(ctx context.Context, r db.ListNoticeCandidatesRow, now time.Time) (bool, error) {
	sent := false
	err := n.svc.s.W().TxNamed(ctx, "messages.notice", func(tx *store.Tx) error {
		msgs, err := tx.Q.ListMessagesFor(ctx, db.ListMessagesForParams{SpaceID: r.SpaceID, Now: micros(n.svc.now()), RunID: r.ID, Role: r.Role, IsControl: b2i(r.Kind == "control"), Lim: 100})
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
		cmd, err := n.q.QueueNotice(ctx, tx, r.ID, noticeText(len(mids), len(nids)))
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
		sent = true
		return nil
	})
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
func (n *Notifier) OnCommandAck(ctx context.Context, tx *store.Tx, commandID, result string) error {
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
