package events

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/attachments"
	"github.com/aurimasniekis/go-spaceman/internal/events/template"
	"github.com/aurimasniekis/go-spaceman/internal/eventwaits"
	"github.com/aurimasniekis/go-spaceman/internal/inbox"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/obs/metrics"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
	"github.com/aurimasniekis/go-spaceman/internal/webhooks/gitlab"
)

// The delivery of stored webhook events (ADR-0129 decisions 2, 6 and 8): one worker per running subscription takes what
// waits for it, oldest first, through the same path as a Pulse event. AcceptWebhook wakes the workers after its commit; a
// worker reads the database when it starts, and the manager wakes all that have something waiting on every round, so
// neither a restart nor a lost wake-up strands an event.

const (
	// webhookSlots bounds the events handled at once over all subscriptions, because each holds a body of up to 1 MiB.
	webhookSlots = 4
	// webhookPause is how long a worker waits when its subscription is over its ingestion rate or the database fails.
	webhookPause = 5 * time.Second
	// webhookSweepExpiry bounds the targets one round of the manager expires.
	webhookSweepExpiry = 1000
)

// webhookBackoff is the wait after each failed attempt; the last one repeats until the event is too old.
var webhookBackoff = []time.Duration{time.Second, 5 * time.Second, 30 * time.Second, time.Minute, 5 * time.Minute, 10 * time.Minute}

const (
	webhookEventType   = "gitlab.webhook."
	webhookEventSource = "gitlab-webhook"
	// webhookBodyMissing is the detail of a target whose event has no body to deliver.
	webhookBodyMissing = "body_missing"
	// webhookFailedState is a subscription's last error while an event is retried. It names no cause: that is in the log.
	webhookFailedState = "an event could not be processed; it is retried"

	// The states of a delivery target that the worker tells apart.
	webhookTargetWaiting = "waiting"
	webhookTargetDone    = "done"
)

// webhookRefusal is why a stored event is not for a space. The reason says nothing about the event.
type webhookRefusal struct{ reason string }

func (r *webhookRefusal) Error() string { return "events: refused: " + r.reason }

var (
	errWebhookUngranted    = &webhookRefusal{"the space may not see the event's project: no grant covers it (any more)"}
	errWebhookConfidential = &webhookRefusal{"the event is confidential, and the subscription does not include confidential events"}
	errWebhookSubject      = &webhookRefusal{"the subscription's subject does not match the event any more"}
	errWebhookDamaged      = &webhookRefusal{"the stored event is damaged"}
	// errWebhookSubscriptionGone ends the making of an item for a subscription deleted meanwhile.
	errWebhookSubscriptionGone = &webhookRefusal{"the subscription was deleted"}
)

// webhookView is what one subscription may see of its source's events now.
type webhookView struct {
	scope        *WebhookScope // nil: nothing
	confidential bool
}

func webhookViewOf(ctx context.Context, q *db.Queries, r db.EventSubscription) (webhookView, error) {
	scope, err := WebhookAccess(ctx, q, r.ConnectionID, r.SpaceID)
	if err != nil && apperr.CodeOf(err) != apperr.CodeNotFound {
		return webhookView{}, err
	}
	return webhookView{scope: scope, confidential: r.IncludeConfidential == 1}, nil
}

// open is the only way from a stored event to its content: it checks the grant and include_confidential, and removes the
// references to projects outside the grant. A refusal is a *webhookRefusal.
func (v webhookView) open(stored gitlab.Stored) ([]byte, error) {
	h, err := stored.Header()
	switch {
	case err != nil:
		return nil, errWebhookDamaged
	case !v.scope.Covers(h.Project, h.ProjectID):
		return nil, errWebhookUngranted
	case h.Confidential && !v.confidential:
		return nil, errWebhookConfidential
	}
	data, err := stored.Filter(v.scope.KeepsReference)
	if err != nil {
		return nil, errWebhookDamaged
	}
	return data, nil
}

// openWebhook gives e the data the subscription's space may see, read from its stored form. Process calls it for every
// origin before anything else sees the event, and again in the transaction that makes the item (q).
func openWebhook(ctx context.Context, q *db.Queries, r db.EventSubscription, e template.Event, stored gitlab.Stored, o Origin) (template.Event, error) {
	// A changed subject starts afresh, as a Pulse consumer would; reprocessing is a person's decision.
	if o.Kind != OriginReprocess && !eventwaits.SubjectMatches(r.EffectiveSubject, e.Subject) {
		return e, errWebhookSubject
	}
	view, err := webhookViewOf(ctx, q, r)
	if err != nil {
		return e, err
	}
	e.Data, err = view.open(stored)
	return e, err
}

// createWebhookItem makes the item of a webhook event, whose data e holds as the space could see it. The item's
// transaction checks that again and records the payload's attachment, so a revocation before it counts, and a failed or
// interrupted attempt leaves no item and no attachment: at most content that no attachment records, which the attachment
// garbage collection removes.
func (svc *Service) createWebhookItem(ctx context.Context, r db.EventSubscription, e template.Event, stored gitlab.Stored, o Origin, in inbox.CreateInput) (*inbox.Item, bool, error) {
	return svc.createEventItem(ctx, r, e, in, func(ctx context.Context, tx *store.Tx) error {
		cur, err := tx.Q.GetEventSubscription(ctx, r.ID)
		if errors.Is(err, sql.ErrNoRows) {
			return errWebhookSubscriptionGone
		} else if err != nil {
			return err
		}
		now, err := openWebhook(ctx, tx.Q, cur, e, stored, o)
		if err != nil {
			return err
		}
		if !bytes.Equal(now.Data, e.Data) {
			return errors.New("events: what the space may see of the event changed while it was processed")
		}
		return nil
	})
}

// createEventItem adds an event's item with the raw payload as its attachment (SM-INBOX-002, SM-EVT-008), recorded in the
// item's own transaction: an item that is refused, or exists already, leaves no attachment behind. check, when set, runs
// first in that transaction.
func (svc *Service) createEventItem(ctx context.Context, r db.EventSubscription, e template.Event, in inbox.CreateInput, check func(context.Context, *store.Tx) error) (*inbox.Item, bool, error) {
	var payload *attachments.Attachment
	if len(e.Data) > 0 && svc.att != nil {
		if c, err := svc.att.WriteContent(ctx, bytes.NewReader(e.Data)); err == nil {
			payload = svc.att.Prepare(ingestActor, r.SpaceID, payloadName(e), c, "")
			withPayload(&in, payload.ID)
		} else {
			in.Trusted["payload_error"] = err.Error()
		}
	}
	var unrecorded error // why the payload's attachment could not be recorded
	in.Check = func(ctx context.Context, tx *store.Tx) error {
		unrecorded = nil
		if check != nil {
			if err := check(ctx, tx); err != nil {
				return err
			}
		}
		if payload != nil {
			unrecorded = svc.att.RegisterTx(ctx, tx, ingestActor, payload)
		}
		return unrecorded
	}
	it, created, err := svc.inbox.Create(ctx, ingestActor, r.SpaceID, in)
	// A payload the space has no room for does not hold the item back.
	if apperr.CodeOf(unrecorded) == apperr.CodePrecondition {
		payload = nil
		in.AttachmentIDs, in.PayloadRef = nil, ""
		delete(in.Trusted, "payload")
		in.Trusted["payload_error"] = unrecorded.Error()
		return svc.inbox.Create(ctx, ingestActor, r.SpaceID, in)
	}
	return it, created, err
}

// webhookQuarantine is what a quarantine entry keeps of a webhook event: the stored form with its marks, so that every
// read filters it by the grants of that moment, and the cause. A cause can quote the event, and text cannot be filtered
// later, so it is left out when the event names a project that only the grant lets the space see.
func webhookQuarantine(e template.Event, stored gitlab.Stored, cause error) (payload []byte, recorded error) {
	bare, err := stored.Filter(func(string) bool { return false })
	if err != nil || !bytes.Equal(bare, e.Data) {
		cause = errors.New("the event does not fit the subscription's definition (it names another project, so the details are left out)")
	}
	return stored.ForStorage(), cause
}

// showQuarantine replaces the stored form in a webhook subscription's entry with what the space may see now. When that is
// nothing, the entry says why instead of its error, which can quote the event.
func (v webhookView) showQuarantine(q *QuarantineEntry, stored gitlab.Stored) {
	data, err := v.open(stored)
	q.Payload = string(data)
	if refusal := (*webhookRefusal)(nil); errors.As(err, &refusal) {
		q.Payload, q.Error = "", "withheld: "+refusal.reason
	}
}

// webhookWakers wakes the workers by subscription.
type webhookWakers struct {
	mu sync.Mutex
	m  map[string]chan struct{}
}

func (w *webhookWakers) add(subID string) <-chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.m == nil {
		w.m = map[string]chan struct{}{}
	}
	ch := make(chan struct{}, 1)
	w.m[subID] = ch
	return ch
}

func (w *webhookWakers) remove(subID string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.m, subID)
}

func (w *webhookWakers) wake(subIDs ...string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, id := range subIDs {
		select {
		case w.m[id] <- struct{}{}:
		default: // no worker (a nil channel), or already woken
		}
	}
}

// webhookSource delivers the stored events of webhook sources.
type webhookSource struct{ m *Manager }

func (webhookSource) Delivery() string { return DeliveryDurable }

func (s webhookSource) Start(ctx context.Context, _ *connRun, sub db.EventSubscription, key string) (*subRun, error) {
	w := &webhookWorker{m: s.m, subID: sub.ID, spaceID: sub.SpaceID, wake: s.m.svc.webhookWakers.add(sub.ID), done: make(chan struct{})}
	// halt ends both: a shutdown must not cut off the event being handled, and ctx has ended by then.
	base := context.WithoutCancel(ctx)
	w.taking, w.stopTaking = context.WithCancel(base)
	w.handling, w.stopHandling = context.WithCancel(base)
	go w.run() //nolint:contextcheck // its two contexts derive from ctx, and halt ends them
	return &subRun{key: key, id: sub.ID, subject: sub.EffectiveSubject, stop: w.stopHandling, drainTimeout: s.m.drainTimeout, webhook: w}, nil
}

// webhookWorker delivers one subscription's events, one at a time.
type webhookWorker struct {
	m              *Manager
	subID, spaceID string
	wake           <-chan struct{}
	done           chan struct{}
	// taking ends when the worker is to take no further event, handling when it must also give up the current one.
	taking, handling         context.Context
	stopTaking, stopHandling context.CancelFunc
	// troubled: the subscription's state shows an error that the next delivered event clears.
	troubled bool
}

// halt stops the worker: it finishes its current event, and is cut off after the timeout. That event is then handled again.
func (w *webhookWorker) halt(timeout time.Duration) {
	if timeout <= 0 {
		timeout = defaultDrainTimeout
	}
	w.stopTaking()
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case <-w.done:
	case <-t.C:
	}
	w.stopHandling()
	<-w.done // two workers never handle the same subscription
	w.m.svc.webhookWakers.remove(w.subID)
}

// pause is how long a worker rests before it looks again.
type pause struct {
	d time.Duration // 0: not at all; untilWoken: until something arrives
	// deaf: an arriving event does not end it.
	deaf bool
}

const untilWoken = time.Duration(-1)

func (w *webhookWorker) run() {
	defer close(w.done)
	for w.taking.Err() == nil {
		p, err := w.next()
		if w.taking.Err() != nil {
			return
		}
		if err != nil {
			w.trouble("webhook delivery failed", "", err)
			p = pause{d: w.m.webhookPause, deaf: true}
		}
		w.rest(p)
	}
}

func (w *webhookWorker) rest(p pause) {
	if p.d == 0 {
		return
	}
	var after <-chan time.Time
	if p.d > 0 {
		t := time.NewTimer(p.d)
		defer t.Stop()
		after = t.C
	}
	wake := w.wake
	if p.deaf {
		wake = nil
	}
	select {
	case <-w.taking.Done():
	case <-wake:
	case <-after:
	}
}

// trouble reports a failure in the log and, without its cause, in the subscription's state.
func (w *webhookWorker) trouble(msg, eventID string, err error) {
	w.troubled = true
	w.m.svc.setState(w.subID, "running", webhookFailedState)
	w.m.log.Warn(msg, slog.String("subscription", w.subID), slog.String("event_id", eventID), obs.Err(err))
}

// recovered clears the error the subscription's state shows, if it shows one.
func (w *webhookWorker) recovered() {
	if w.troubled {
		w.troubled = false
		w.m.svc.setState(w.subID, "running", "")
	}
}

// next takes the oldest event that is due and handles it. An error is the database's: nothing was recorded.
func (w *webhookWorker) next() (pause, error) {
	svc := w.m.svc
	now := svc.o.Clock.Now()
	t, err := svc.s.R().NextWebhookTarget(w.taking, db.NextWebhookTargetParams{SubscriptionID: w.subID, Now: now.UnixMicro()})
	if errors.Is(err, sql.ErrNoRows) {
		at, err := svc.s.R().NextWebhookRetry(w.taking, w.subID)
		if err != nil || at == 0 {
			return pause{d: untilWoken}, err
		}
		return pause{d: max(fromMicros(at).Sub(now), time.Millisecond)}, nil
	} else if err != nil {
		return pause{}, err
	}
	if cutoff := now.Add(-svc.webhookBudgets.age).UnixMicro(); t.QueuedAt < cutoff {
		_, err := svc.expireOldWebhooks(w.taking, w.subID, cutoff)
		return pause{}, err
	}
	// The same rate limit as a Pulse event's. One that must wait stays stored and counts as no attempt.
	if err := w.m.throttle(w.taking, w.subID, w.spaceID, false); err != nil {
		if w.taking.Err() == nil {
			svc.observe(DeliveryDurable, OriginLive, "", err, -1)
			w.troubled = true
		}
		return pause{d: w.m.webhookPause, deaf: true}, nil
	}
	select {
	case w.m.webhookSlots <- struct{}{}:
	case <-w.taking.Done():
		return pause{}, nil
	}
	quarantined, err := func() (bool, error) {
		defer func() { <-w.m.webhookSlots }()
		return w.handle(t.DeliveryID)
	}()
	// Outside the slot: it reads the space's whole quarantine, and the slots are shared by every subscription.
	if quarantined {
		w.trimQuarantine(w.handling)
	}
	return pause{}, err
}

// handle processes one event and records what became of it. quarantined says that it made a quarantine entry.
func (w *webhookWorker) handle(eventID string) (quarantined bool, err error) {
	svc, ctx := w.m.svc, w.handling
	row, err := svc.s.R().GetWaitingWebhookEvent(ctx, db.GetWaitingWebhookEventParams{DeliveryID: eventID, SubscriptionID: w.subID})
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil // it expired or went meanwhile
	} else if err != nil {
		return false, err
	}
	target := webhookTarget{eventID: eventID, subID: w.subID}
	if len(row.Body) == 0 {
		return false, svc.settleWebhook(ctx, target, func(tx *store.Tx) error {
			_, err := tx.Q.ExpireWebhookTarget(ctx, db.ExpireWebhookTargetParams{DeliveryID: eventID, SubscriptionID: w.subID,
				Now: sql.NullInt64{Int64: tx.NowMicros(), Valid: true}, Detail: webhookBodyMissing})
			return err
		})
	}
	// No depth: GitLab does not know SpaceMan's. No stream sequence either: a restore would take it for a Pulse cursor.
	err = svc.processWebhook(ctx, w.subID, template.Event{ID: eventID, Subject: row.Subject, Type: webhookEventType + row.Event + "." + row.Action + ".v1",
		Source: webhookEventSource, ContentType: "application/json", Time: fromMicros(row.ReceivedAt)}, gitlab.FromStorage(row.Body), Origin{target: &target})
	var entry *QuarantinedError
	var refused *webhookRefusal
	switch {
	case err == nil, errors.As(err, &entry):
		if !target.ended {
			if err := svc.settleWebhook(ctx, target, func(tx *store.Tx) error { return finishWebhookTarget(ctx, tx, target) }); err != nil {
				return false, err
			}
		}
		if entry != nil {
			svc.o.Metrics.WebhookDelivery(metrics.WebhookQuarantined)
		} else {
			svc.o.Metrics.WebhookDelivery(metrics.WebhookDelivered)
		}
		w.recovered()
		return entry != nil, nil
	case errors.As(err, &refused):
		if refused == errWebhookDamaged {
			w.m.log.Warn("webhook event dropped: its stored form is damaged", slog.String("subscription", w.subID), slog.String("event_id", eventID))
		}
		svc.o.Metrics.WebhookDelivery(metrics.WebhookDropped)
		return false, svc.settleWebhook(ctx, target, func(tx *store.Tx) error {
			_, err := tx.Q.DeleteWebhookTarget(ctx, db.DeleteWebhookTargetParams{DeliveryID: eventID, SubscriptionID: w.subID})
			return err
		})
	case ctx.Err() != nil:
		return false, nil //nolint:nilerr // cut off by a halt, not failed: the next worker handles it again
	}
	// A failure can follow the commit that ended the target, such as of reading the new item back. Nothing is retried then.
	state, serr := svc.s.R().GetWebhookTargetState(ctx, db.GetWebhookTargetStateParams{DeliveryID: eventID, SubscriptionID: w.subID})
	switch {
	case errors.Is(serr, sql.ErrNoRows): // the subscription or the event went meanwhile
		return false, nil
	case serr != nil:
		return false, errors.Join(err, serr)
	case state == webhookTargetDone:
		w.m.log.Warn("webhook event failed after it was delivered", slog.String("subscription", w.subID), slog.String("event_id", eventID), obs.Err(err))
		svc.o.Metrics.WebhookDelivery(metrics.WebhookDelivered)
		w.recovered()
		return false, nil
	case state != webhookTargetWaiting:
		// Given up while it was being handled, and counted then. It was not delivered, so the state keeps what it shows.
		w.m.log.Warn("webhook event failed after it was given up", slog.String("subscription", w.subID), slog.String("event_id", eventID), obs.Err(err))
		return false, nil
	}
	svc.o.Metrics.WebhookDelivery(metrics.WebhookRetried)
	delay := webhookBackoff[min(int(row.Attempts), len(webhookBackoff)-1)]
	w.trouble("webhook event not delivered; it is retried", eventID, err)
	return false, svc.s.W().TxNamed(ctx, "events.webhook_retry", func(tx *store.Tx) error {
		_, err := tx.Q.RetryWebhookTarget(ctx, db.RetryWebhookTargetParams{DeliveryID: eventID, SubscriptionID: w.subID,
			NextAttemptAt: sql.NullInt64{Int64: tx.Now.Add(delay).UnixMicro(), Valid: true}})
		return err
	})
}

// webhookTarget is the target a worker handles. ended: it was ended in the transaction that recorded the delivery.
type webhookTarget struct {
	eventID, subID string
	ended          bool
}

func finishWebhookTarget(ctx context.Context, tx *store.Tx, t webhookTarget) error {
	_, err := tx.Q.FinishWebhookTarget(ctx, db.FinishWebhookTargetParams{DeliveryID: t.eventID, SubscriptionID: t.subID,
		Now: sql.NullInt64{Int64: tx.NowMicros(), Valid: true}})
	return err
}

// settleWebhook ends a target, and with it the body when nobody else waits for it.
func (svc *Service) settleWebhook(ctx context.Context, t webhookTarget, end func(tx *store.Tx) error) error {
	return svc.s.W().TxNamed(ctx, "events.webhook_settle", func(tx *store.Tx) error { return settleWebhookTx(ctx, tx, t, end) })
}

func settleWebhookTx(ctx context.Context, tx *store.Tx, t webhookTarget, end func(tx *store.Tx) error) error {
	if err := end(tx); err != nil {
		return err
	}
	_, err := tx.Q.ClearFinishedWebhookBody(ctx, t.eventID)
	return err
}

// expireOldWebhooks expires one batch of what a subscription has waited for since before cutoff, and returns how many.
func (svc *Service) expireOldWebhooks(ctx context.Context, subID string, cutoff int64) (int, error) {
	n := 0
	err := svc.s.W().TxNamed(ctx, "events.webhook_expire", func(tx *store.Tx) error {
		x := &webhookExpiry{tx: tx, left: webhookExpiryBatch, metrics: svc.o.Metrics}
		err := x.expireOld(ctx, subID, cutoff)
		n = webhookExpiryBatch - x.left
		return err
	})
	return n, err
}

// sweepWebhooks is the safety net behind the wake-ups, and expires what has waited too long, also where no worker runs: for
// a disabled subscription or source and an archived space.
func (m *Manager) sweepWebhooks(ctx context.Context) {
	backlogs, err := m.svc.s.R().ListWebhookBacklogs(ctx)
	if err != nil {
		m.log.Warn("list waiting webhook events", obs.Err(err))
		return
	}
	var oldest int64
	for _, b := range backlogs {
		if b.Oldest > 0 && (oldest == 0 || b.Oldest < oldest) {
			oldest = b.Oldest
		}
	}
	m.svc.observeWebhooks(ctx, oldest)
	cutoff := m.svc.o.Clock.Now().Add(-m.svc.webhookBudgets.age).UnixMicro()
	left := webhookSweepExpiry
	for _, b := range backlogs {
		for b.Oldest > 0 && b.Oldest < cutoff && left > 0 {
			n, err := m.svc.expireOldWebhooks(ctx, b.SubscriptionID, cutoff)
			if err != nil {
				m.log.Warn("expire waiting webhook events", slog.String("subscription", b.SubscriptionID), obs.Err(err))
				return
			}
			left -= n
			if n < webhookExpiryBatch {
				break
			}
		}
		m.svc.webhookWakers.wake(b.SubscriptionID)
	}
}

// clearWebhookBodies clears the stored bodies that the targets of a deleted subscription leave behind, in batches, unless
// somebody else waits for them.
func (svc *Service) clearWebhookBodies(ctx context.Context, left []db.ListWaitingWebhookTargetsRow) error {
	for len(left) > 0 {
		n, size := 0, int64(0)
		for n < len(left) && int64(n) < min(svc.webhookBatchSize(), 250) && (n == 0 || size+left[n].BodyBytes <= svc.webhookBatchByteLimit()) {
			size += left[n].BodyBytes
			n++
		}
		if err := svc.s.W().TxNamed(ctx, "events.webhook_clear", func(tx *store.Tx) error {
			for _, t := range left[:n] {
				if _, err := tx.Q.ClearFinishedWebhookBody(ctx, t.DeliveryID); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
		left = left[n:]
	}
	return nil
}
