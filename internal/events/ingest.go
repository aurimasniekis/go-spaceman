package events

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aurimasniekis/go-pulse/pkg/pulse"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"golang.org/x/time/rate"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/attachments"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/events/template"
	"github.com/aurimasniekis/go-spaceman/internal/eventwaits"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/inbox"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/obs/metrics"
	"github.com/aurimasniekis/go-spaceman/internal/outbox"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
	"github.com/aurimasniekis/go-spaceman/internal/webhooks/gitlab"
)

// Delivery outcomes.
const (
	OutcomeAccepted    = "accepted"
	OutcomeDuplicate   = "duplicate"
	OutcomeFiltered    = "filtered"
	OutcomeQuarantined = "quarantined"
	OutcomeReplayed    = "replayed"
)

// MaxQuarantinePayload bounds a quarantined payload (Pulse messages are at most 1 MiB).
const MaxQuarantinePayload = 1 << 20

var ingestActor = audit.Actor{Type: audit.ActorSystem, ID: "event-ingest"}

func fromPulse(e pulse.Event) template.Event {
	return template.Event{ID: e.ID, Subject: e.Subject, Type: e.Type, Source: e.Source, ContentType: e.ContentType, Time: e.Time, Data: e.Data,
		Depth: e.Extra.Get(outbox.HeaderDepth)}
}

// DefaultMaxDepth is the automation depth limit when none is configured (the limit event_depth's default).
const DefaultMaxDepth = 8

// maxHeaderDepth bounds a spaceman-depth value that is accepted as a number at all.
const maxHeaderDepth = 1_000_000

// parseDepth reads a spaceman-depth header: absent is 0 (an event from a source that is not SpaceMan); anything but a
// plain non-negative decimal number is invalid.
func parseDepth(s string) (int64, error) {
	if s == "" {
		return 0, nil
	}
	if len(s) > 7 || strings.TrimLeft(s, "0123456789") != "" {
		return 0, fmt.Errorf("the spaceman-depth header %q is not a number", truncate(s, 32))
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n > maxHeaderDepth {
		return 0, fmt.Errorf("the spaceman-depth header %q is out of range", s)
	}
	return n, nil
}

func (svc *Service) depthLimit(ctx context.Context, spaceID string) int64 {
	if svc.o.DepthFor != nil {
		if n := svc.o.DepthFor(ctx, spaceID); n > 0 {
			return n
		}
	}
	return DefaultMaxDepth
}

// errTooDeep explains a quarantine for automation depth (SM-EVT-016).
func errTooDeep(depth, limit int64) error {
	return fmt.Errorf("automation depth: this event already passed through %d SpaceMan ingestions (spaceman-depth %d), at or over this space's "+
		"event_depth limit of %d; quarantined to stop an event loop between installations. Reprocess it to ingest it anyway", depth, depth, limit)
}

// Process handles one delivered event for a subscription and says how to acknowledge it (SM-EVT-011/013):
//   - nil: the inbox item is committed, or the event was filtered or is a duplicate: ack;
//   - pulse.Terminal: the event is invalid and recorded in quarantine: terminate, never redeliver;
//   - any other error: transient (storage): nak, the SDK backs off and redelivers.
//
// The origin says why the event is handled; every delivery records it with its attempt number, so a replay is never
// confused with a retry (SM-EVT-015). Core NATS subscriptions (DeliveryCore) use the same path; nothing acknowledges
// their messages, so a transient error loses the message.
//
// An event of a webhook source goes through processWebhook instead: Process refuses one, because its data has not been
// through the space boundary.
func (svc *Service) Process(ctx context.Context, subID string, e template.Event, seq uint64, o Origin) error {
	return svc.process(ctx, subID, e, nil, seq, o)
}

// processWebhook is Process for an event of a webhook source, given in its stored form (ADR-0129). It is the third place
// that checks the grant, after subscribing and assigning, and the one that enforces include_confidential, for every
// origin. An event the space may not see returns a *webhookRefusal and leaves nothing in the space.
func (svc *Service) processWebhook(ctx context.Context, subID string, e template.Event, stored gitlab.Stored, o Origin) error {
	return svc.process(ctx, subID, e, &stored, 0, o)
}

// process handles an event; stored is nil for one that came over Pulse.
func (svc *Service) process(ctx context.Context, subID string, e template.Event, stored *gitlab.Stored, seq uint64, o Origin) (err error) {
	r, err := svc.s.R().GetEventSubscription(ctx, subID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // deleted while consuming
	} else if err != nil {
		return err
	}
	webhook, err := isWebhookConnection(ctx, svc.s.R(), r.ConnectionID)
	if err != nil {
		return err
	}
	if webhook != (stored != nil) {
		return errors.New("events: a webhook event and only that is processed from its stored form")
	}
	if webhook {
		if e, err = openWebhook(ctx, svc.s.R(), r, e, *stored, o); err != nil {
			return err
		}
	}
	start, outcome := time.Now(), ""
	defer func() {
		// What the space turns out not to see is not counted, as when it is refused above.
		if refused := (*webhookRefusal)(nil); !errors.As(err, &refused) {
			svc.observe(r.Delivery, o.Kind, outcome, err, time.Since(start))
		}
	}()
	prior, err := svc.s.R().CountEventDeliveriesOf(ctx, db.CountEventDeliveriesOfParams{SubscriptionID: subID, EventID: e.ID})
	if err != nil {
		return err
	}
	o.attempt = prior + 1
	if o.Kind == "" {
		o.Kind = OriginLive
		if prior > 0 {
			o.Kind = OriginRedelivery
		}
	}
	def, ref, err := svc.definitionOf(ctx, svc.s.R(), r)
	if err != nil {
		return err
	}
	vars := map[string]string{}
	_ = jsonUnmarshal(r.VarsJson, &vars)
	bound, err := def.Bind(vars)
	if err != nil {
		return svc.quarantine(ctx, r, e, stored, seq, o, fmt.Errorf("the subscription no longer binds: %w", err))
	}
	res, err := bound.Apply(e)
	if errors.Is(err, template.ErrInvalid) {
		return svc.quarantine(ctx, r, e, stored, seq, o, err)
	} else if err != nil {
		return err
	}
	if !res.Accepted {
		outcome = OutcomeFiltered
		if o.target == nil {
			err = svc.deliver(ctx, r, e, seq, o, OutcomeFiltered, "", res.SkipReason)
		} else {
			err = svc.deliverTarget(ctx, r, bound, e, o, OutcomeFiltered, "", res.SkipReason)
		}
		if err != nil || (o.target != nil && o.target.ended) {
			return err
		}
		// A filtered event skipped the depth check above; the wait side applies it itself.
		if svc.o.Waits == nil {
			return nil
		}
		if depth, err := parseDepth(e.Depth); err == nil && (o.Kind == OriginReprocess || depth < svc.depthLimit(ctx, r.SpaceID)) {
			return svc.observeWaits(ctx, r, bound, e, o, OutcomeFiltered, "")
		}
		return nil
	}
	// Bounded automation (SM-EVT-016, ADR-0049): an event that already went through too many SpaceMan ingestions is
	// quarantined, not turned into an item. Reprocessing it is an operator's decision and is not checked again.
	depth, err := parseDepth(e.Depth)
	if err != nil {
		return svc.quarantine(ctx, r, e, stored, seq, o, err)
	}
	if limit := svc.depthLimit(ctx, r.SpaceID); depth >= limit && o.Kind != OriginReprocess {
		return svc.quarantine(ctx, r, e, stored, seq, o, errTooDeep(depth, limit))
	}
	trusted := map[string]any{"event_id": e.ID, "subject": e.Subject, "type": e.Type, "source": e.Source, "time": e.Time.UTC().Format(time.RFC3339Nano),
		"stream_seq": seq, "subscription_id": r.ID, "subscription": r.Name, "connection_id": r.ConnectionID, "instructions": res.Instructions}
	if ref != nil {
		trusted["template_id"], trusted["template_slug"], trusted["template_version"] = ref.TemplateID, ref.TemplateSlug, ref.Version
	} else {
		trusted["template"] = "custom"
	}
	trusted["delivery_origin"], trusted["attempt"] = o.Kind, o.attempt
	dedup := r.ID + ":" + e.ID
	if o.Kind == OriginReplay {
		trusted["replay_id"] = o.ReplayID
		if o.Fresh {
			dedup += ":" + o.ReplayID // a fresh-items replay makes one new item per event, once per replay
		}
	}
	// The publisher chooses the event ID, so the key is bounded.
	dedup = template.BoundKey(dedup)
	in := inbox.CreateInput{SourceKind: "event", SourceID: r.ID, SourceLabel: r.Name, Title: res.Title, ContentType: inbox.Markdown, Body: res.Body,
		CorrelationID: res.Correlation, DedupKey: dedup, Subscription: r.ID, Urgency: res.Urgency, Trusted: trusted, CausationID: e.ID,
		// While the space is paused, control hears of the item when it resumes unless the subscription says wake
		// (SM-EVT-014). A stop subscription's stragglers (delivered before its consumer stopped) are deferred too.
		AutomationDepth: depth + 1, DeferNoticeWhilePaused: r.WhilePaused != PausedWake}
	var it *inbox.Item
	var created bool
	// A webhook worker's delivery is recorded in the item's own transaction: recorded says that it was, ended that the
	// target ended with it.
	recorded, ended := false, false
	if o.target != nil {
		in.Then = func(ctx context.Context, tx *store.Tx, itemID string) (err error) {
			recorded = true
			ended, err = svc.deliverTargetTx(ctx, tx, r, bound, e, o, OutcomeAccepted, itemID, "")
			return err
		}
	}
	if stored != nil {
		it, created, err = svc.createWebhookItem(ctx, r, e, *stored, o, in)
		// The same event would be refused again, so it is not retried but kept for a person.
		if apperr.CodeOf(err) == apperr.CodeInvalid {
			return svc.quarantine(ctx, r, e, stored, seq, o, err)
		}
	} else {
		// The raw payload is retained as an attachment of the item (SM-INBOX-002, SM-EVT-008).
		if len(e.Data) > 0 && svc.att != nil {
			if a, err := svc.att.Upload(ctx, ingestActor, r.SpaceID, payloadName(e), bytes.NewReader(e.Data)); err == nil {
				withPayload(&in, a.ID)
			} else {
				trusted["payload_error"] = err.Error()
			}
		}
		it, created, err = svc.inbox.Create(ctx, ingestActor, r.SpaceID, in)
	}
	if err != nil {
		return err
	}
	outcome = OutcomeAccepted
	switch {
	case !created:
		outcome = OutcomeDuplicate
	case o.Kind == OriginReplay:
		outcome = OutcomeReplayed
	}
	// An item that existed already ran nothing in a transaction, so its delivery is still to be recorded.
	switch {
	case created && recorded:
		if ended {
			o.target.ended = true
		}
	case o.target != nil:
		err = svc.deliverTarget(ctx, r, bound, e, o, outcome, it.ID, "")
	default:
		err = svc.deliver(ctx, r, e, seq, o, outcome, it.ID, "")
	}
	if err != nil {
		return err
	}
	if outcome == OutcomeAccepted && svc.o.OnAccepted != nil {
		slug := ""
		if ref != nil {
			slug = ref.TemplateSlug
		}
		svc.o.OnAccepted(slug, e)
	}
	if o.target != nil && o.target.ended {
		return nil // no event wait is left to hear of it
	}
	return svc.observeWaits(ctx, r, bound, e, o, outcome, it.ID)
}

// payloadName names the attachment that retains an event's payload.
func payloadName(e template.Event) string { return "event-" + e.ID + ".json" }

// withPayload makes the attachment the item's payload.
func withPayload(in *inbox.CreateInput, attachmentID string) {
	in.AttachmentIDs, in.PayloadRef = []string{attachmentID}, attachments.URIScheme+attachmentID
	in.Trusted["payload"] = in.PayloadRef
}

// maxObserveAttempts bounds how often a failing Observe naks one event on one subscription (ADR-0123 §5.1): from this
// delivery attempt on, the failure is logged and counted and the event is acknowledged, so ingestion never stalls on the
// wait feature.
const maxObserveAttempts = 5

// observeWaits hands a delivered event to the event-wait observer, which records facts. It runs after the delivery is
// recorded, never for a quarantined event. A storage error is returned (the event is redelivered, and a redelivery
// records a duplicate and runs this again) up to maxObserveAttempts; on a core subscription, which cannot be redelivered,
// and from the last attempt on, it is only logged and counted.
func (svc *Service) observeWaits(ctx context.Context, r db.EventSubscription, bound *template.Bound, e template.Event, o Origin, outcome, itemID string) error {
	if svc.o.Waits == nil {
		return nil
	}
	err := svc.hookAfterDeliver
	if err == nil {
		err = svc.o.Waits.Observe(ctx, observation(r, bound, e, o, outcome, itemID))
	}
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		// Cancelled (a halt's drain timeout, shutdown), not failed: a durable event is nak'd so it is redelivered and its fact
		// is not lost; a core one cannot be redelivered. Neither is counted or logged.
		if r.Delivery != DeliveryCore {
			return err
		}
		return nil
	}
	if r.Delivery != DeliveryCore && o.attempt < maxObserveAttempts {
		return err
	}
	svc.o.Metrics.EventWaitObserveFailure()
	if svc.o.Log != nil {
		svc.o.Log.Warn("event wait observe failed", slog.String("subscription", r.ID), slog.String("event_id", e.ID), obs.Err(err))
	}
	return nil
}

// OwnOriginDetail is the delivery detail of an event this installation published itself (loop guard, SM-EVT-016).
const OwnOriginDetail = "published by this SpaceMan (spaceman-origin); not re-ingested"

// OwnCausedDetail is the delivery detail of an own event that a subscription with ingest_own still does not ingest:
// its spaceman-depth says an ingestion led to it (ADR-0104).
const OwnCausedDetail = "published by this SpaceMan with a spaceman-depth that is not 0 (an ingestion led to it) or not readable; ingest_own admits own events at depth 0 only"

// OwnOtherSpaceDetail is the delivery detail of an own event that a subscription with ingest_own does not ingest: its
// data.space_id is not the subscription's space, or is missing or unreadable (ADR-0104); for a node event, the
// subscription's space is not among its data.spaces, or its data.node_id is missing or unreadable (ADR-0108).
const OwnOtherSpaceDetail = "published by this SpaceMan for another space (or a node this space is not pinned to), or with no readable data.space_id (data.node_id for a node event); ingest_own admits an own event only for the subscription's own space"

// OwnFleetUngrantedDetail is the delivery detail of another space's own dialog event on a subscription with
// ingest_own_scope fleet whose space no longer holds the fleet-scope grant (ADR-0106): the scope fails closed.
const OwnFleetUngrantedDetail = "published by this SpaceMan for another space; ingest_own_scope is fleet but this space holds no fleet-scope grant (revoked), so only its own space's events are admitted"

// ownEvent reports whether e carries this installation's spaceman-origin header.
func (svc *Service) ownEvent(e pulse.Event) bool {
	return svc.o.Origin != "" && e.Extra.Get(outbox.HeaderOrigin) == svc.o.Origin
}

// admitOwn decides on one of SpaceMan's own events (ownEvent) before anything else handles it. It is ingested (true)
// only when all of these hold (ADR-0104):
//   - the subscription opts in (ingest_own), read now, not when its consumer started;
//   - the event's subject is on the allow-list (ownIngestSubjects), whatever the subscription's filter;
//   - its data.space_id equals the subscription's space (missing or unreadable means not admitted): one space never
//     ingests another space's run dialogs, unless the subscription's ingest_own_scope is fleet and its space holds the
//     operator's fleet-scope grant, read now (ADR-0106); a revoked grant fails closed. A node event (ADR-0108) has no
//     data.space_id: it counts as the subscription's space's when that space is among its data.spaces (pinned to the
//     node), and otherwise needs the same fleet scope and grant;
//   - its spaceman-depth is absent or 0: no ingestion led to it. Everything an ingestion causes (the item, a task made
//     from it, their events) carries depth 1 or more, so an own event caused by ingestion is never ingested again.
//
// Otherwise it is acknowledged and recorded as filtered (false). An admitted event then goes through the same rate
// limit, depth limit (event_depth), filtering, deduplication and quarantine as any other. It is returned as it is to
// be processed: on a fleet-scoped subscription with its data reduced to fleetDataFields (fleetNodeFields for a node
// event), and on a space-scoped one with a node event's data.spaces reduced to the subscription's own space.
func (svc *Service) admitOwn(ctx context.Context, subID string, e template.Event, seq uint64) (template.Event, bool, error) {
	r, err := svc.s.R().GetEventSubscription(ctx, subID)
	if errors.Is(err, sql.ErrNoRows) {
		return e, false, nil
	} else if err != nil {
		return e, false, err
	}
	detail, err := svc.ownDetail(ctx, r, e)
	if err != nil {
		return e, false, err
	}
	if detail == "" {
		if r.IngestOwnScope != ScopeFleet {
			if nodeSubject(e.Subject) {
				// A space-scoped subscription learns nothing about the other spaces pinned to the node (ADR-0108).
				if e.Data, err = ownSpaceOnly(e.Data, r.SpaceID); err != nil {
					return e, false, err
				}
			}
			return e, true, nil
		}
		if e.Data, err = fleetData(e.Subject, e.Data); err == nil {
			return e, true, nil
		}
		detail = OwnOtherSpaceDetail // unreachable: ownDetail read the data as an object
	}
	start := time.Now()
	err = svc.deliver(ctx, r, e, seq, Origin{Kind: OriginLive, attempt: 1}, OutcomeFiltered, "", detail)
	svc.observe(r.Delivery, OriginLive, OutcomeFiltered, err, time.Since(start))
	return e, false, err
}

// ownDetail returns why admitOwn filters e on subscription r, or "" when it is admitted.
func (svc *Service) ownDetail(ctx context.Context, r db.EventSubscription, e template.Event) (string, error) {
	if r.IngestOwn != 1 || !ownIngestAllowed(e.Subject) {
		return OwnOriginDetail, nil
	}
	var d struct {
		SpaceID string `json:"space_id"`
		NodeID  string `json:"node_id"`
		Spaces  []struct {
			SpaceID string `json:"space_id"`
		} `json:"spaces"`
	}
	readable := json.Unmarshal(e.Data, &d) == nil
	inSpace := d.SpaceID == r.SpaceID
	if nodeSubject(e.Subject) {
		// A node event names no single space (ADR-0108): it is this space's when this space is pinned to the node.
		readable = readable && d.NodeID != ""
		inSpace = false
		for _, s := range d.Spaces {
			inSpace = inSpace || s.SpaceID == r.SpaceID
		}
	} else {
		readable = readable && d.SpaceID != ""
	}
	if !readable {
		return OwnOtherSpaceDetail, nil
	}
	if !inSpace {
		if r.IngestOwnScope != ScopeFleet {
			return OwnOtherSpaceDetail, nil
		}
		// The grant is read for every event, so a revocation applies to the next one.
		if _, err := svc.s.R().GetEventFleetScopeGrant(ctx, r.SpaceID); errors.Is(err, sql.ErrNoRows) {
			return OwnFleetUngrantedDetail, nil
		} else if err != nil {
			return "", err
		}
	}
	if !depthZero(e.Depth) {
		return OwnCausedDetail, nil
	}
	return "", nil
}

// depthZero reports whether a spaceman-depth header says no ingestion led to the event: absent or 0. An unreadable
// one is not zero.
func depthZero(s string) bool {
	depth, err := parseDepth(s)
	return err == nil && depth == 0
}

// observe records one handled event in the ingestion metrics: the delivery mode, the origin and what came of it
// (an error wins over the outcome: the delivery was not recorded). took < 0 skips the latency histogram.
func (svc *Service) observe(delivery, origin, outcome string, err error, took time.Duration) {
	if svc.o.Metrics == nil {
		return
	}
	var qe *QuarantinedError
	res := metrics.IngestError
	switch {
	case errors.As(err, &qe):
		res = metrics.IngestQuarantined
	case errors.Is(err, errThrottled):
		res = metrics.IngestRateLimited
	case err != nil:
	case outcome == OutcomeAccepted || outcome == OutcomeReplayed:
		res = metrics.IngestCreated
	case outcome == OutcomeDuplicate:
		res = metrics.IngestDuplicate
	case outcome == OutcomeFiltered:
		res = metrics.IngestFiltered
	}
	if origin == "" {
		origin = OriginLive
	}
	svc.o.Metrics.IngestProcessed(metrics.IngestDelivery(delivery), metrics.IngestOrigin(origin), res, took)
}

func (svc *Service) deliver(ctx context.Context, r db.EventSubscription, e template.Event, seq uint64, o Origin, outcome, itemID, detail string) error {
	return svc.s.W().TxNamed(ctx, "events.delivery", func(tx *store.Tx) error {
		return deliverTx(ctx, tx, r, e, seq, o, outcome, itemID, detail)
	})
}

func deliverTx(ctx context.Context, tx *store.Tx, r db.EventSubscription, e template.Event, seq uint64, o Origin, outcome, itemID, detail string) error {
	if err := tx.Q.InsertEventDelivery(ctx, db.InsertEventDeliveryParams{SubscriptionID: r.ID, EventID: e.ID, Subject: e.Subject, Type: e.Type,
		StreamSeq: int64(seq), Outcome: outcome, InboxItemID: itemID, Detail: truncate(detail, 1000), At: tx.NowMicros(), //nolint:gosec // stream sequences fit int64
		Origin: o.Kind, Attempt: o.attempt, ReplayID: o.ReplayID}); err != nil {
		return err
	}
	return tx.Q.TouchSubscription(ctx, db.TouchSubscriptionParams{LastEventAt: sql.NullInt64{Int64: tx.NowMicros(), Valid: true}, ID: r.ID})
}

// deliverTarget is deliver for a webhook worker's target (o.target), which it ends too when it can.
func (svc *Service) deliverTarget(ctx context.Context, r db.EventSubscription, bound *template.Bound, e template.Event, o Origin, outcome, itemID, detail string) error {
	ended := false
	err := svc.s.W().TxNamed(ctx, "events.delivery", func(tx *store.Tx) (err error) {
		ended, err = svc.deliverTargetTx(ctx, tx, r, bound, e, o, outcome, itemID, detail)
		return err
	})
	if err == nil {
		o.target.ended = ended
	}
	return err
}

// waitFilter is a WaitObserver that can tell whether it has anything to do with a delivery.
type waitFilter interface {
	Concerns(ctx context.Context, tx *store.Tx, o eventwaits.Observation) (bool, error)
}

var _ waitFilter = (*eventwaits.Service)(nil)

// deliverTargetTx records the delivery of a webhook worker's target and, in the same transaction, ends the target,
// unless an event wait is still to hear of the event. Then the target ends only after the observation, so that a failure
// or a stop in between has the event handled again. It says whether the target ended.
func (svc *Service) deliverTargetTx(ctx context.Context, tx *store.Tx, r db.EventSubscription, bound *template.Bound, e template.Event, o Origin, outcome, itemID, detail string) (bool, error) {
	if err := deliverTx(ctx, tx, r, e, 0, o, outcome, itemID, detail); err != nil {
		return false, err
	}
	// An earlier attempt may have left the event in quarantine; it is delivered now.
	if n, err := tx.Q.ResolveDeliveredWebhookQuarantine(ctx, db.ResolveDeliveredWebhookQuarantineParams{SubscriptionID: r.ID, EventID: e.ID,
		Now: sql.NullInt64{Int64: tx.NowMicros(), Valid: true}}); err != nil {
		return false, err
	} else if n > 0 {
		if err := svc.changes.Record(ctx, tx, r.SpaceID, "event_subscription", r.ID, "updated", r.Version); err != nil {
			return false, err
		}
	}
	if concerned, err := svc.waitsConcerned(ctx, tx, observation(r, bound, e, o, outcome, itemID)); err != nil || concerned {
		return false, err
	}
	t := *o.target
	return true, settleWebhookTx(ctx, tx, t, func(tx *store.Tx) error { return finishWebhookTarget(ctx, tx, t) })
}

// waitsConcerned reports whether the event-wait observer is still to hear of a delivery.
func (svc *Service) waitsConcerned(ctx context.Context, tx *store.Tx, o eventwaits.Observation) (bool, error) {
	if svc.o.Waits == nil {
		return false, nil
	}
	f, ok := svc.o.Waits.(waitFilter)
	if !ok {
		return true, nil // it cannot tell
	}
	return f.Concerns(ctx, tx, o)
}

// observation is what the event-wait observer learns of a delivery.
func observation(r db.EventSubscription, bound *template.Bound, e template.Event, o Origin, outcome, itemID string) eventwaits.Observation {
	return eventwaits.Observation{SpaceID: r.SpaceID, SubscriptionID: r.ID, Event: e, Outcome: outcome, InboxItemID: itemID,
		InScope: bound.InScope(e), AccountWide: bound.AccountWide(), Origin: o.Kind}
}

func (svc *Service) quarantine(ctx context.Context, r db.EventSubscription, e template.Event, stored *gitlab.Stored, seq uint64, o Origin, cause error) error {
	payload := e.Data
	detail := cause.Error()
	if stored != nil {
		payload, cause = webhookQuarantine(e, *stored, cause)
		detail = "see the quarantine entry" // which is filtered on every read; the delivery history is not
	} else if len(payload) > MaxQuarantinePayload {
		payload = payload[:MaxQuarantinePayload]
	}
	depth, _ := parseDepth(e.Depth) // an unreadable header is kept as 0: reprocessing then starts a new chain
	err := svc.s.W().TxNamed(ctx, "events.quarantine", func(tx *store.Tx) error {
		if _, err := tx.Q.InsertQuarantine(ctx, db.InsertQuarantineParams{ID: ids.New(ids.Quarantine), SubscriptionID: r.ID, EventID: e.ID, Subject: e.Subject,
			Type: e.Type, Source: e.Source, EventTime: e.Time.UnixMicro(), ContentType: e.ContentType, Payload: append([]byte{}, payload...),
			Error: truncate(cause.Error(), 2000), CreatedAt: tx.NowMicros(), Depth: depth}); err != nil {
			return err
		}
		if err := tx.Q.InsertEventDelivery(ctx, db.InsertEventDeliveryParams{SubscriptionID: r.ID, EventID: e.ID, Subject: e.Subject, Type: e.Type,
			StreamSeq: int64(seq), Outcome: OutcomeQuarantined, Detail: truncate(detail, 1000), At: tx.NowMicros(), //nolint:gosec // stream sequences fit int64
			Origin: o.Kind, Attempt: o.attempt, ReplayID: o.ReplayID}); err != nil {
			return err
		}
		return svc.changes.Record(ctx, tx, r.SpaceID, "event_subscription", r.ID, "updated", r.Version)
	})
	if err != nil {
		return err // not recorded: let the SDK redeliver rather than lose the event
	}
	return pulse.Terminal(&QuarantinedError{Cause: cause})
}

// QuarantinedError is returned (inside pulse.Terminal) for an event that was recorded in quarantine.
type QuarantinedError struct{ Cause error }

func (e *QuarantinedError) Error() string { return "quarantined: " + e.Cause.Error() }
func (e *QuarantinedError) Unwrap() error { return e.Cause }

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// runState is a subscription's runtime state, as the manager last saw it.
type runState struct {
	state string
	err   string
}

// SourceState is a subscription's runtime state and last error, for the result of a wait that timed out. A subscription
// the manager has not recorded a state for yet (central just started) is "unknown", not "stopped".
func (svc *Service) SourceState(subID string) (string, string) {
	svc.stateMu.Lock()
	st, ok := svc.states[subID]
	svc.stateMu.Unlock()
	if !ok {
		return "unknown", ""
	}
	return st.state, st.err
}

func (svc *Service) setState(subID, state, errText string) {
	svc.stateMu.Lock()
	defer svc.stateMu.Unlock()
	svc.states[subID] = runState{state: state, err: errText}
}

func (svc *Service) runtimeState(subID string, enabled bool) (string, string) {
	if !enabled {
		return "disabled", ""
	}
	svc.stateMu.Lock()
	defer svc.stateMu.Unlock()
	st, ok := svc.states[subID]
	if !ok {
		return "stopped", ""
	}
	return st.state, st.err
}

// Manager runs the durable consumers and core NATS subscriptions of every enabled subscription (one goroutine set for
// the process; SDK consumers are push-driven, nothing polls). Configuration changes wake it; failed connections and
// subscriptions are retried periodically, and every round refreshes the ingestion gauges.
type Manager struct {
	svc   *Service
	log   *slog.Logger
	retry time.Duration
	// drainTimeout bounds each halt's drain (tests lower it).
	drainTimeout time.Duration
	// onHalt is a test seam: nil in production, called with the subscription's ID and its pulse subscription
	// after each halt of a durable subscription.
	onHalt func(id string, sub *pulse.Subscription)
	conns  map[string]*connRun
	subs   map[string]*subRun
	limMu  sync.Mutex
	lims   map[string]*limiter
	// coreMu guards core, the running core subscriptions by their NATS subscription (read by NATS's error callback).
	coreMu sync.Mutex
	core   map[*nats.Subscription]*subRun
	// sources are the inbound event sources of Pulse connections by delivery mode (SM-ARCH-003), and webhooks the one of
	// webhook sources.
	sources  map[string]Source
	webhooks Source
	// webhookSlots holds a token for every webhook event being handled; webhookPause is the constant, tests lower it.
	webhookSlots chan struct{}
	webhookPause time.Duration
}

type limiter struct {
	perMinute int64
	l         *rate.Limiter
}

// throttleWait bounds how long one event waits for the subscription's ingestion rate before it is left in the
// stream (negative acknowledgement, redelivered later): well below the stream's acknowledgement timeout.
const throttleWait = 10 * time.Second

// throttle holds an event until the subscription's ingestion rate allows it (limits model, ADR-0036). For a durable
// subscription nothing is dropped: an event that cannot be admitted within throttleWait stays in the stream. A core
// NATS message that cannot be admitted is dropped (nothing could redeliver it).
func (m *Manager) throttle(ctx context.Context, subID, spaceID string, core bool) error {
	if m.svc.o.RateFor == nil {
		return nil
	}
	n := m.svc.o.RateFor(ctx, spaceID)
	if n <= 0 {
		return nil
	}
	m.limMu.Lock()
	lim := m.lims[subID]
	if lim == nil || lim.perMinute != n {
		lim = &limiter{perMinute: n, l: rate.NewLimiter(rate.Limit(float64(n)/60), int(max(1, n/6)))}
		m.lims[subID] = lim
	}
	m.limMu.Unlock()
	wctx, cancel := context.WithTimeout(ctx, throttleWait)
	defer cancel()
	if err := lim.l.Wait(wctx); err != nil {
		if ctx.Err() != nil {
			// Cancelled, not throttled: a halt whose drain timed out cancels the handlers, and the events still buffered
			// then reach this point. They must neither report the subscription as running (the manager has just set
			// paused or stopped) nor count as rate limited; the stream redelivers them.
			return ctx.Err()
		}
		msg := fmt.Sprintf("throttled: over the ingestion rate of %d events per minute; events wait in the stream", n)
		if core {
			msg = fmt.Sprintf("throttled: over the ingestion rate of %d events per minute; core NATS messages over it are dropped", n)
		}
		m.svc.setState(subID, "running", msg)
		return errThrottled
	}
	return nil
}

var errThrottled = errors.New("ingestion rate limit: left in the stream")

// connRun is a connection as of version. A webhook source has no client: its events are in the database.
type connRun struct {
	version int64
	webhook bool
	client  *pulse.Client
	row     db.EventConnection
	err     error
}

// subRun is a running subscription: a durable consumer (sub), a core NATS subscription (nsub) or a webhook source's worker.
type subRun struct {
	key     string
	id      string
	subject string
	stop    context.CancelFunc
	// drainTimeout bounds halt's drain; zero means defaultDrainTimeout.
	drainTimeout time.Duration
	// Durable.
	sub    *pulse.Subscription
	js     jetstream.JetStream
	stream string
	// Core.
	nsub    *nats.Subscription
	nc      *nats.Conn
	dropped int
	// Webhook source.
	webhook *webhookWorker
	// failed is set (by NATS's error callback) when the server refused the core subscription; the next round retries it.
	failed atomic.Bool
}

// defaultDrainTimeout (Manager.drainTimeout) bounds how long halting a durable subscription waits for the events already delivered to it to be
// handled and acknowledged (pulse Subscription.Drain). Handling one event is a few database writes, well under a
// second; the bound only matters for a handler held by the ingestion rate limit (throttleWait), which the drain then
// cancels: that event is negatively acknowledged and redelivered. It is below throttleWait so a pause or a
// reconfiguration never waits on the rate limit, and well below the stream's AckWait, which a Stop would cost instead.
const defaultDrainTimeout = 5 * time.Second

// halt stops a running subscription. A durable consumer is drained, not stopped. Stop returns before the consumer
// has unsubscribed (nats.go unsubscribes later and does not flush), so the server can still deliver an event to the
// old consumer's pending pull request after Stop returned: it is dropped unacknowledged, and the consumer started
// next (after a resume or a reconfiguration) receives it only once AckWait expires. Drain returns once the
// unsubscribe reached the server and every event delivered before it was handled and acknowledged; after
// the drain timeout (Manager.drainTimeout) it cancels the handlers' context and gives up waiting. halt holds no lock a handler takes (stateMu,
// limMu, coreMu, the store writer), so a draining handler can always finish.
func (r *subRun) halt(ctx context.Context) {
	if r.webhook != nil {
		r.webhook.halt(r.drainTimeout)
		return
	}
	drain(ctx, r.sub, r.drainTimeout)
	r.stop()
	if r.nsub != nil {
		_ = r.nsub.Unsubscribe() // fails harmlessly when the connection was already closed
	}
}

// drain drains a durable subscription for at most timeout (see halt). It is safe on nil. ctx carries values
// only: a shutdown has already cancelled it, and the subscription still gets its full drain timeout.
func drain(ctx context.Context, sub *pulse.Subscription, timeout time.Duration) {
	if timeout <= 0 {
		timeout = defaultDrainTimeout
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	_ = sub.Drain(ctx) // on a timeout Drain already cancelled the handlers: nothing more to do
}

// NewManager returns the ingestion manager.
func NewManager(svc *Service, log *slog.Logger) *Manager {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	m := &Manager{svc: svc, log: obs.Component(log, "events"), retry: 30 * time.Second, drainTimeout: defaultDrainTimeout, conns: map[string]*connRun{}, subs: map[string]*subRun{},
		lims: map[string]*limiter{}, core: map[*nats.Subscription]*subRun{}, webhookSlots: make(chan struct{}, webhookSlots), webhookPause: webhookPause}
	m.sources = map[string]Source{DeliveryDurable: durableSource{m}, DeliveryCore: coreSource{m}}
	m.webhooks = webhookSource{m}
	return m
}

// Run reconciles consumers until ctx ends.
func (m *Manager) Run(ctx context.Context) {
	t := time.NewTicker(m.retry)
	defer t.Stop()
	defer m.stopAll(ctx)
	for {
		m.reconcile(ctx)
		select {
		case <-ctx.Done():
			return
		case <-m.svc.changed:
		case <-t.C:
		}
	}
}

func (m *Manager) stopAll(ctx context.Context) {
	// Halted together, so a shutdown waits at most one drainTimeout however many subscriptions run.
	var wg sync.WaitGroup
	for id := range m.subs {
		run := m.detachSub(id)
		wg.Go(func() { m.halt(ctx, id, run) })
	}
	wg.Wait()
	for id, c := range m.conns {
		if c.client != nil {
			c.client.Close()
		}
		delete(m.conns, id)
	}
}

// reconcile halts subscriptions one at a time (stopSub), so a pass can wait up to drainTimeout for each subscription
// whose handler is held by the ingestion rate limit: K such subscriptions stall it for up to K*drainTimeout (stopAll
// halts them together).
func (m *Manager) reconcile(ctx context.Context) {
	conns, err := m.svc.s.R().ListEventConnections(ctx)
	if err != nil {
		m.log.Warn("list connections", obs.Err(err))
		return
	}
	live := map[string]bool{}
	for _, c := range conns {
		live[c.ID] = true
		cur := m.conns[c.ID]
		if cur != nil && cur.version == c.Version && (cur.client != nil || c.Enabled == 0) {
			continue
		}
		if cur != nil && cur.client != nil {
			cur.client.Close()
		}
		run := &connRun{version: c.Version, row: c}
		if c.Enabled == 1 {
			run.client, run.err = m.connect(c)
			if run.err != nil {
				m.log.Warn("event connection failed", slog.String("connection", c.Name), obs.Err(run.err))
			}
		}
		m.conns[c.ID] = run
	}
	hooks, err := m.svc.s.R().ListWebhookSources(ctx)
	if err != nil {
		m.log.Warn("list webhook sources", obs.Err(err))
		return
	}
	for _, h := range hooks {
		live[h.ID] = true
		m.conns[h.ID] = &connRun{version: h.Version, webhook: true, row: db.EventConnection{ID: h.ID, Name: h.Name, Kind: h.Kind, Enabled: h.Enabled,
			Version: h.Version, SpaceID: h.SpaceID}}
	}
	for id, c := range m.conns {
		if !live[id] {
			if c.client != nil {
				c.client.Close()
			}
			delete(m.conns, id)
		}
	}
	subs, err := m.svc.s.R().ListEventSubscriptions(ctx)
	if err != nil {
		m.log.Warn("list subscriptions", obs.Err(err))
		return
	}
	pausedIDs, err := m.svc.s.R().ListPausedSpaceIDs(ctx)
	if err != nil {
		m.log.Warn("list paused spaces", obs.Err(err))
		return
	}
	paused := map[string]bool{}
	for _, id := range pausedIDs {
		paused[id] = true
	}
	archivedIDs, err := m.svc.s.R().ListArchivedSpaceIDs(ctx)
	if err != nil {
		m.log.Warn("list archived spaces", obs.Err(err))
		return
	}
	want := map[string]bool{}
	for _, s := range subs {
		c := m.conns[s.ConnectionID]
		if s.Enabled == 0 || c == nil || c.row.Enabled == 0 {
			continue
		}
		if c.webhook && slices.Contains(archivedIDs, s.SpaceID) {
			continue // an archived space takes no items: its events wait, and expire, until it is restored
		}
		if s.WhilePaused == PausedStop && paused[s.SpaceID] {
			// Stopped until the space resumes (SM-EVT-014); a durable consumer keeps its position on the server.
			m.stopSub(ctx, s.ID)
			m.svc.setState(s.ID, "paused", "")
			continue
		}
		key := fmt.Sprintf("%d|%s|%d|%d", c.version, s.EffectiveSubject, s.CursorGeneration, s.Version)
		if c.client == nil && !c.webhook {
			m.svc.setState(s.ID, "error", "connection: "+errText(c.err))
			continue
		}
		want[s.ID] = true
		if cur := m.subs[s.ID]; cur != nil && cur.key == key && !cur.failed.Load() {
			continue
		}
		m.stopSub(ctx, s.ID)
		src := m.sources[s.Delivery]
		if c.webhook {
			src = m.webhooks
		}
		if src == nil {
			m.svc.setState(s.ID, "error", fmt.Sprintf("no inbound event source for delivery %q", s.Delivery))
			continue
		}
		run, err := src.Start(ctx, c, s, key)
		if err != nil {
			m.svc.setState(s.ID, "error", err.Error())
			m.log.Warn("event subscription failed", slog.String("subscription", s.ID), obs.Err(err))
			continue
		}
		m.subs[s.ID] = run
		m.svc.setState(s.ID, "running", "")
	}
	for id := range m.subs {
		if !want[id] {
			m.stopSub(ctx, id)
			m.svc.setState(id, "stopped", "")
		}
	}
	m.sweepWebhooks(ctx)
	m.refreshMetrics(ctx, subs)
}

func errText(err error) string {
	if err == nil {
		return "not connected"
	}
	return err.Error()
}

func (m *Manager) stopSub(ctx context.Context, id string) {
	if s := m.detachSub(id); s != nil {
		m.halt(ctx, id, s)
	}
}

// halt halts run and then reports it to the onHalt test seam.
func (m *Manager) halt(ctx context.Context, id string, run *subRun) {
	run.halt(ctx)
	if m.onHalt != nil && run.sub != nil {
		m.onHalt(id, run.sub)
	}
}

// detachSub removes a running subscription from the manager's maps and returns it (nil when none runs), for the
// caller to halt.
func (m *Manager) detachSub(id string) *subRun {
	s := m.subs[id]
	if s == nil {
		return nil
	}
	delete(m.subs, id)
	if s.nsub != nil {
		m.coreMu.Lock()
		delete(m.core, s.nsub)
		m.coreMu.Unlock()
	}
	return s
}

func (m *Manager) connect(c db.EventConnection) (*pulse.Client, error) {
	creds, err := m.svc.credentials(c)
	if err != nil {
		return nil, err
	}
	opts := []pulse.Option{pulse.WithCreds(creds), pulse.WithStream(c.Stream), pulse.WithName("spaceman"),
		pulse.WithNATSOptions(nats.ErrorHandler(m.natsError))}
	if c.CaPem != "" {
		opts = append(opts, pulse.WithCA([]byte(c.CaPem)))
	}
	return pulse.Connect(c.Url, opts...)
}

// start runs a subscription's durable consumer. A pending cursor change deletes the consumer first, so the SDK
// creates it again at the chosen position (ADR-0011: an existing durable is bound without updating its config).
func (m *Manager) start(ctx context.Context, c *connRun, s db.EventSubscription, key string) (*subRun, error) {
	opts := []pulse.SubOption{pulse.Durable(s.Durable), pulse.FromStream(c.row.Stream)}
	var boundary time.Time
	if s.AppliedGeneration < s.CursorGeneration {
		dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := c.client.JetStream().DeleteConsumer(dctx, c.row.Stream, c.client.ClientID()+"_"+s.Durable)
		cancel()
		if err != nil && !errors.Is(err, jetstream.ErrConsumerNotFound) {
			return nil, fmt.Errorf("reset consumer: %w", err)
		}
		switch s.StartPolicy {
		case StartNew:
			opts = append(opts, pulse.OnlyNew())
		case StartTime:
			opts = append(opts, pulse.Since(fromMicros(s.StartTime.Int64)))
		case StartSeq:
			opts = append(opts, pulse.FromSeq(uint64(s.StartSeq.Int64))) //nolint:gosec // stored from a uint64
		}
		if s.Replay == 1 {
			boundary = m.svc.o.Clock.Now()
		}
	}
	// A replay keeps its boundary across restarts: events stored before it are replayed ones, whenever they arrive.
	var rp *db.SubscriptionReplay
	if r, err := m.svc.s.R().GetSubscriptionReplayByGeneration(ctx, db.GetSubscriptionReplayByGenerationParams{SubscriptionID: s.ID, Generation: s.CursorGeneration}); err == nil {
		rp = &r
		if r.BoundaryAt.Valid {
			boundary = fromMicros(r.BoundaryAt.Int64)
		} else if boundary.IsZero() {
			boundary = m.svc.o.Clock.Now()
		}
	}
	origin := Origin{}
	if rp != nil {
		origin = Origin{Kind: OriginReplay, ReplayID: rp.ID, Fresh: rp.FreshItems == 1}
	} else if !boundary.IsZero() {
		origin = Origin{Kind: OriginReplay}
	}
	spaceID := s.SpaceID
	sctx, stop := context.WithCancel(ctx)
	subID := s.ID
	opts = append(opts, pulse.OnError(func(_ pulse.Event, err error) {
		var qe *QuarantinedError
		if errors.As(err, &qe) {
			return // expected and recorded in quarantine, not a subscription error
		}
		if errors.Is(err, context.Canceled) {
			return // the handler was cancelled by a halt's drain timeout: not a subscription error, and the state is no longer ours
		}
		m.svc.setState(subID, "running", err.Error())
	}))
	sub, err := c.client.Subscribe(sctx, s.EffectiveSubject, func(hctx context.Context, e pulse.Event) error {
		ev := fromPulse(e)
		if m.svc.ownEvent(e) {
			te, ok, err := m.svc.admitOwn(hctx, subID, fromPulse(e), e.Sequence)
			if !ok {
				return err
			}
			ev = te
		}
		if err := m.throttle(hctx, subID, spaceID, false); err != nil {
			if hctx.Err() == nil {
				m.svc.observe(DeliveryDurable, OriginLive, "", err, -1)
			}
			return err // left in the stream: redelivered after a backoff
		}
		o := Origin{}
		if !boundary.IsZero() && e.StreamTime.Before(boundary) {
			o = origin
		}
		return m.svc.Process(hctx, subID, ev, e.Sequence, o)
	}, opts...)
	if err != nil {
		stop()
		return nil, err
	}
	if s.AppliedGeneration < s.CursorGeneration {
		if err := m.svc.s.W().TxNamed(ctx, "events.cursor_applied", func(tx *store.Tx) error {
			if rp != nil {
				if err := tx.Q.SetSubscriptionReplayBoundary(ctx, db.SetSubscriptionReplayBoundaryParams{BoundaryAt: sql.NullInt64{Int64: boundary.UnixMicro(), Valid: true},
					SubscriptionID: s.ID, Generation: s.CursorGeneration}); err != nil {
					return err
				}
			}
			return tx.Q.MarkSubscriptionApplied(ctx, db.MarkSubscriptionAppliedParams{AppliedGeneration: s.CursorGeneration, ID: s.ID})
		}); err != nil {
			drain(ctx, sub, m.drainTimeout)
			stop()
			return nil, err
		}
	}
	return &subRun{key: key, id: s.ID, subject: s.EffectiveSubject, sub: sub, stop: stop, drainTimeout: m.drainTimeout, js: c.client.JetStream(), stream: c.row.Stream}, nil
}
