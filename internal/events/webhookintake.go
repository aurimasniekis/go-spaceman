package events

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/netip"
	"slices"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/eventwaits"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/obs/metrics"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
	"github.com/aurimasniekis/go-spaceman/internal/webhooks/gitlab"
)

// The durable intake of webhook events (ADR-0129 decision 6). The public endpoint (internal/webhooks) verifies a request
// and normalises its body, then AcceptWebhook stores it in one transaction, before the sender gets its 200. Once that is
// committed, it wakes the workers that deliver the event (webhookdelivery.go).

// How a message is identified. The kinds never match each other.
const (
	WebhookIDHeader      = "webhook_id"      // webhook-id (GitLab 19.0 and later)
	WebhookIDIdempotency = "idempotency_key" // Idempotency-Key (GitLab 17.4 and later)
	WebhookIDBodyHash    = "body_hash"       // no ID: a hash, which counts as a repeat for webhookHashWindow only
)

const webhookHashWindow = 10 * time.Minute

// Why a waiting event expired, as its target's detail says.
const (
	webhookExpiredAge          = "waited_too_long"
	webhookExpiredSubscription = "subscription_budget"
	webhookExpiredSpace        = "space_budget"
	webhookExpiredSource       = "source_budget"
)

// webhookExpiryBatch is how many of the oldest targets are read at once, and at most expired before the totals are read again.
const webhookExpiryBatch = 100

// webhookBudgets bound what waits (decision 6). A body counts for every subscription that waits for it.
type webhookBudgets struct {
	subscriptionEvents int64
	subscriptionBytes  int64
	spaceBytes         int64
	sourceBytes        int64
	// totalBytes bounds the stored bodies of all sources. Only above it an event is refused.
	totalBytes int64
	age        time.Duration
	// perRequest bounds the targets one request expires, because it holds the only writer meanwhile. What is still over
	// goes with the next request.
	perRequest int
}

func defaultWebhookBudgets() webhookBudgets {
	return webhookBudgets{subscriptionEvents: 10_000, subscriptionBytes: 64 << 20, spaceBytes: 128 << 20, sourceBytes: 256 << 20,
		totalBytes: 1 << 30, age: 7 * 24 * time.Hour, perRequest: 250}
}

var (
	// ErrWebhookInactive means the source is disabled or gone, or its space is archived.
	ErrWebhookInactive = errors.New("events: the webhook source takes no events")
	// ErrWebhookStoreFull means the stored bodies of all sources are at their total limit.
	ErrWebhookStoreFull = errors.New("events: the webhook event store is full")
)

// WebhookEndpoint is what a request is checked against before it is verified. It holds no secret.
type WebhookEndpoint struct {
	SourceID  string
	SourceKey string
	GitLabURL string
	AuthMode  string
	// Active is false for a disabled source and for one of an archived space.
	Active bool
	// AllowedAddresses are the only client addresses accepted; empty: any.
	AllowedAddresses []netip.Prefix
	// LastEventAt is the last verified event; the zero time: none yet.
	LastEventAt time.Time
}

// WebhookEndpoint returns the source whose endpoint has the hook ID, or "not found".
func (svc *Service) WebhookEndpoint(ctx context.Context, hookID string) (*WebhookEndpoint, error) {
	r, err := svc.s.R().GetWebhookEndpoint(ctx, hookID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notFound("webhook source")
	} else if err != nil {
		return nil, err
	}
	ep := &WebhookEndpoint{SourceID: r.ID, SourceKey: r.SourceKey, GitLabURL: r.Url, AuthMode: r.AuthMode, Active: r.Enabled == 1 && r.Archived == 0}
	if r.LastEventAt.Valid {
		ep.LastEventAt = fromMicros(r.LastEventAt.Int64)
	}
	var allowed []string
	if err := json.Unmarshal([]byte(r.AllowedAddressesJson), &allowed); err != nil {
		return nil, err
	}
	for _, a := range allowed {
		p, err := netip.ParsePrefix(a)
		if err != nil {
			ip, err := netip.ParseAddr(a)
			if err != nil {
				// Dropping the entry could leave an empty list, which restricts nothing.
				return nil, errors.New("events: a source's allowed-addresses list is damaged")
			}
			p = netip.PrefixFrom(ip, ip.BitLen())
		}
		ep.AllowedAddresses = append(ep.AllowedAddresses, p)
	}
	return ep, nil
}

// WebhookMessageID identifies a message within its source: Value for the two header kinds, Hash (SHA-256) for
// WebhookIDBodyHash.
type WebhookMessageID struct {
	Kind  string
	Value string
	Hash  []byte
}

// AcceptedWebhook is what became of an accepted event.
type AcceptedWebhook struct {
	// Repeat is true when the message was stored before.
	Repeat bool
	// Queued is how many subscriptions the event now waits for because of this request.
	Queued int
}

// TouchWebhookSource records a verified request that stores nothing, such as an event of an unsupported type.
func (svc *Service) TouchWebhookSource(ctx context.Context, sourceID string) error {
	return svc.s.W().TxNamed(ctx, "events.webhook_touch", func(tx *store.Tx) error {
		return tx.Q.TouchWebhookSource(ctx, db.TouchWebhookSourceParams{Now: tx.NowMicros(), ConnectionID: sourceID})
	})
}

// AcceptWebhook stores a verified and normalised event with one target for every subscription that may see it. When it
// returns without an error the event is committed. A repeat adds targets only for subscriptions that have none or an
// expired one, and never changes a body that is still stored.
func (svc *Service) AcceptWebhook(ctx context.Context, sourceID string, id WebhookMessageID, ev *gitlab.Event) (AcceptedWebhook, error) {
	eventID := ids.New(ids.WebhookEvent)
	var out AcceptedWebhook
	err := svc.s.W().TxNamed(ctx, "events.webhook_accept", func(tx *store.Tx) (err error) {
		out, err = svc.acceptWebhookTx(ctx, tx, sourceID, eventID, id, ev)
		return err
	})
	if err != nil {
		return AcceptedWebhook{}, err
	}
	return out, nil
}

func (svc *Service) acceptWebhookTx(ctx context.Context, tx *store.Tx, sourceID, eventID string, id WebhookMessageID, ev *gitlab.Event) (out AcceptedWebhook, err error) {
	src, err := activeWebhookSource(ctx, tx.Q, sourceID)
	if err != nil {
		return out, err
	}
	now := tx.NowMicros()
	if err := tx.Q.TouchWebhookSource(ctx, db.TouchWebhookSourceParams{Now: now, ConnectionID: sourceID}); err != nil {
		return out, err
	}
	stored, err := storedWebhook(ctx, tx.Q, sourceID, id, now)
	if err != nil {
		return out, err
	}
	out.Repeat = stored != nil

	// GitLab resends the body it logged, so a repeat names the same project. One that does not is a forgery (the message ID
	// of a secret-token source is not authenticated), and must not open the stored event to another project's spaces.
	if stored != nil && (stored.ProjectPath != ev.Project || stored.ProjectID.Int64 != ev.ProjectID) {
		return out, nil
	}
	subject := ev.Subject
	confidential := ev.Confidential
	keepBody := stored != nil && stored.BodyBytes > 0
	if keepBody {
		subject, confidential = stored.Subject, stored.Confidential == 1
	}
	spaces, err := webhookSpaces(ctx, tx.Q, src, ev.Project, ev.ProjectID)
	if err != nil {
		return out, err
	}
	queue, err := webhookSubscribers(ctx, tx.Q, sourceID, stored, spaces, subject, confidential)
	if err != nil {
		return out, err
	}

	data := ev.Data.ForStorage()
	bodyBytes := int64(len(data))
	switch {
	case stored == nil:
		p := db.InsertWebhookDeliveryParams{ID: eventID, ConnectionID: sourceID, IDKind: id.Kind,
			MessageID: sql.NullString{String: id.Value, Valid: id.Kind != WebhookIDBodyHash}, BodyHash: id.Hash, Subject: ev.Subject, Event: ev.Name,
			Action: ev.Action, ProjectPath: ev.Project, ProjectID: sql.NullInt64{Int64: ev.ProjectID, Valid: ev.ProjectID != 0},
			Confidential: b2i(ev.Confidential), Unmatched: b2i(len(spaces) == 0), ReceivedAt: now}
		if len(queue) > 0 {
			p.Body, p.BodyBytes = data, bodyBytes
		}
		if err := tx.Q.InsertWebhookDelivery(ctx, p); err != nil {
			return out, err
		}
		if src.SpaceID.Valid && !ev.Confidential && gitlab.ValidProjectPath(ev.Project) {
			if err := svc.touchWebhookProject(ctx, tx, sourceID, ev.Project, now); err != nil {
				return out, err
			}
		}
	case keepBody:
		eventID, bodyBytes = stored.ID, stored.BodyBytes
	default:
		eventID = stored.ID
		if len(queue) > 0 {
			if _, err := tx.Q.RestoreWebhookDeliveryBody(ctx, db.RestoreWebhookDeliveryBodyParams{ID: eventID, Subject: ev.Subject, Event: ev.Name,
				Action: ev.Action, Confidential: b2i(ev.Confidential), BodyBytes: bodyBytes, Body: data}); err != nil {
				return out, err
			}
		}
	}
	if stored != nil && stored.Unmatched == 1 && len(spaces) > 0 {
		if err := tx.Q.MarkWebhookDeliveryMatched(ctx, eventID); err != nil {
			return out, err
		}
	}
	if len(queue) == 0 {
		return out, nil
	}
	ids := make([]string, len(queue))
	for i, s := range queue {
		ids[i] = s.ID
	}
	n, err := tx.Q.QueueWebhookTargets(ctx, db.QueueWebhookTargetsParams{DeliveryID: eventID, SubscriptionIds: mustJSON(ids), Now: now, BodyBytes: bodyBytes})
	if err != nil {
		return out, err
	}
	out.Queued = int(n)
	tx.AfterCommit(func() { svc.webhookWakers.wake(ids...) })
	if err := svc.expireWebhooks(ctx, tx, sourceID, queue); err != nil {
		return out, err
	}
	if !keepBody {
		total, err := tx.Q.GetWebhookStoredBytes(ctx)
		if err != nil {
			return out, err
		}
		if total > svc.webhookBudgets.totalBytes {
			return out, ErrWebhookStoreFull
		}
	}
	return out, nil
}

// webhookProjectTrim is how many projects over the limit one new project removes at most.
const webhookProjectTrim = 10

// touchWebhookProject records when the project last sent an event. A new project can put the source over its limit;
// only then are its projects counted through.
func (svc *Service) touchWebhookProject(ctx context.Context, tx *store.Tx, sourceID, project string, now int64) error {
	last, err := tx.Q.GetWebhookProjectLastEvent(ctx, db.GetWebhookProjectLastEventParams{ConnectionID: sourceID, ProjectPath: project})
	if err != nil {
		return err
	}
	if err := tx.Q.TouchWebhookProject(ctx, db.TouchWebhookProjectParams{ConnectionID: sourceID, ProjectPath: project, LastEventAt: now}); err != nil {
		return err
	}
	if last != 0 {
		return nil
	}
	return tx.Q.TrimWebhookProjects(ctx, db.TrimWebhookProjectsParams{ConnectionID: sourceID, Batch: webhookProjectTrim, Keep: svc.webhookLimits.projects})
}

// activeWebhookSource returns the source as it is in the transaction: it may have been disabled, or its space archived,
// since the request arrived.
func activeWebhookSource(ctx context.Context, q *db.Queries, sourceID string) (db.GetWebhookSourceRow, error) {
	src, err := q.GetWebhookSource(ctx, sourceID)
	if errors.Is(err, sql.ErrNoRows) {
		return src, ErrWebhookInactive
	} else if err != nil {
		return src, err
	}
	if src.Enabled != 1 {
		return src, ErrWebhookInactive
	}
	if src.SpaceID.Valid {
		sp, err := q.GetSpace(ctx, src.SpaceID.String)
		if err != nil {
			return src, err
		}
		if sp.State == "archived" {
			return src, ErrWebhookInactive
		}
	}
	return src, nil
}

// storedWebhook returns the stored message this one repeats, or nil.
func storedWebhook(ctx context.Context, q *db.Queries, sourceID string, id WebhookMessageID, now int64) (*db.GetWebhookDeliveryByMessageRow, error) {
	var r db.GetWebhookDeliveryByMessageRow
	var err error
	if id.Kind == WebhookIDBodyHash {
		var h db.GetWebhookDeliveryByHashRow
		h, err = q.GetWebhookDeliveryByHash(ctx, db.GetWebhookDeliveryByHashParams{ConnectionID: sourceID, BodyHash: id.Hash,
			Since: now - webhookHashWindow.Microseconds()})
		r = db.GetWebhookDeliveryByMessageRow(h)
	} else {
		r, err = q.GetWebhookDeliveryByMessage(ctx, db.GetWebhookDeliveryByMessageParams{ConnectionID: sourceID, IDKind: id.Kind,
			MessageID: sql.NullString{String: id.Value, Valid: true}})
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil //nolint:nilnil // no such message
	} else if err != nil {
		return nil, err
	}
	return &r, nil
}

// webhookSpaces returns the spaces that may see an event of the project.
func webhookSpaces(ctx context.Context, q *db.Queries, src db.GetWebhookSourceRow, project string, projectID int64) (map[string]bool, error) {
	scopes, err := webhookScopes(ctx, q, src)
	if err != nil {
		return nil, err
	}
	spaces := map[string]bool{}
	for id, scope := range scopes {
		if scope.Covers(project, projectID) {
			spaces[id] = true
		}
	}
	return spaces, nil
}

// webhookSubscribers returns the subscriptions of the spaces that match the subject and do not have the message yet, or
// only an expired target of it. A confidential event is not queued for a subscription that does not include them, so no
// count of a space tells of it (ADR-0129 decision 8).
func webhookSubscribers(ctx context.Context, q *db.Queries, sourceID string, stored *db.GetWebhookDeliveryByMessageRow, spaces map[string]bool, subject string, confidential bool) ([]db.ListWebhookSubscriptionsRow, error) {
	if len(spaces) == 0 {
		return nil, nil
	}
	has := map[string]bool{}
	if stored != nil {
		targets, err := q.ListWebhookTargetStates(ctx, stored.ID)
		if err != nil {
			return nil, err
		}
		for _, t := range targets {
			has[t.SubscriptionID] = t.State != "expired"
		}
	}
	subs, err := q.ListWebhookSubscriptions(ctx, sourceID)
	if err != nil {
		return nil, err
	}
	var out []db.ListWebhookSubscriptionsRow
	for _, s := range subs {
		if spaces[s.SpaceID] && !has[s.ID] && (!confidential || s.IncludeConfidential == 1) && eventwaits.SubjectMatches(s.EffectiveSubject, subject) {
			out = append(out, s)
		}
	}
	return out, nil
}

// expireWebhooks brings the subscriptions that were given an event, their spaces and the source back within their budgets,
// smallest first, by expiring the oldest waiting events. The running totals say how much is over.
func (svc *Service) expireWebhooks(ctx context.Context, tx *store.Tx, sourceID string, queued []db.ListWebhookSubscriptionsRow) error {
	b := svc.webhookBudgets
	x := &webhookExpiry{tx: tx, left: b.perRequest, metrics: svc.o.Metrics}
	// Hardly ever is anything over a budget, so one statement finds out for all subscriptions, and one for all spaces.
	cutoff := tx.NowMicros() - b.age.Microseconds()
	overdue, err := tx.Q.ListWebhookBacklogsToTrim(ctx, db.ListWebhookBacklogsToTrimParams{ConnectionID: sourceID, MaxEvents: b.subscriptionEvents,
		MaxBytes: b.subscriptionBytes, Cutoff: cutoff})
	if err != nil {
		return err
	}
	for _, s := range queued {
		if !slices.Contains(overdue, s.ID) {
			continue
		}
		if err := x.expireOld(ctx, s.ID, cutoff); err != nil {
			return err
		}
		if err := svc.trimWebhooks(ctx, x, webhookExpiredSubscription, func() (webhookExcess, error) {
			t, err := tx.Q.GetWebhookBacklog(ctx, s.ID)
			return webhookExcess{events: t.Events - b.subscriptionEvents, bytes: t.BodyBytes - b.subscriptionBytes, subscription: s.ID}, err
		}); err != nil {
			return err
		}
	}
	spaces, err := tx.Q.ListWebhookSpacesToTrim(ctx, b.spaceBytes)
	if err != nil {
		return err
	}
	trimmed := map[string]bool{}
	for _, s := range queued {
		if trimmed[s.SpaceID] || !slices.Contains(spaces, s.SpaceID) {
			continue
		}
		trimmed[s.SpaceID] = true
		if err := svc.trimWebhooks(ctx, x, webhookExpiredSpace, func() (webhookExcess, error) {
			t, err := tx.Q.GetWebhookBacklogOfSpace(ctx, s.SpaceID)
			return webhookExcess{bytes: t.BodyBytes - b.spaceBytes, space: s.SpaceID}, err
		}); err != nil {
			return err
		}
	}
	return svc.trimWebhooks(ctx, x, webhookExpiredSource, func() (webhookExcess, error) {
		t, err := tx.Q.GetWebhookBacklogOfSource(ctx, sourceID)
		over := webhookExcess{bytes: t.BodyBytes - b.sourceBytes}
		if err != nil || !over.any() {
			return over, err
		}
		// The space holding the most, then its largest subscription, so that nobody pays for another's backlog.
		largest, err := tx.Q.GetLargestWebhookBacklogOfSource(ctx, sourceID)
		over.subscription = largest.SubscriptionID
		return over, err
	})
}

// webhookExcess is how much is over a budget, and whose oldest events pay for it: a subscription's or a space's.
type webhookExcess struct {
	events, bytes       int64
	subscription, space string
}

func (e webhookExcess) any() bool { return e.events > 0 || e.bytes > 0 }

// webhookExpiry expires targets, at most left more of them.
type webhookExpiry struct {
	tx      *store.Tx
	left    int
	metrics *metrics.Metrics
}

// trimWebhooks expires the oldest waiting events until nothing is over the budget.
func (svc *Service) trimWebhooks(ctx context.Context, x *webhookExpiry, detail string, excess func() (webhookExcess, error)) error {
	for x.left > 0 {
		over, err := excess()
		if err != nil || !over.any() {
			return err
		}
		targets, err := oldestWebhookTargets(ctx, x.tx.Q, over)
		if err != nil {
			return err
		}
		if len(targets) == 0 {
			// The running totals are wrong (CheckWebhookTotals reports it). That must not stop the intake.
			x.tx.AfterCommit(func() {
				svc.o.Log.Warn("webhook backlog over its budget without a waiting event", slog.String("budget", detail))
			})
			return nil
		}
		for _, t := range targets {
			if !over.any() || x.left <= 0 {
				break
			}
			if err := x.expire(ctx, t, detail); err != nil {
				return err
			}
			over.events--
			over.bytes -= t.BodyBytes
		}
	}
	return nil
}

func oldestWebhookTargets(ctx context.Context, q *db.Queries, of webhookExcess) ([]db.ListOldestWebhookTargetsRow, error) {
	if of.subscription != "" {
		return q.ListOldestWebhookTargets(ctx, db.ListOldestWebhookTargetsParams{SubscriptionID: of.subscription, Batch: webhookExpiryBatch})
	}
	rows, err := q.ListOldestWebhookTargetsOfSpace(ctx, db.ListOldestWebhookTargetsOfSpaceParams{SpaceID: of.space, Batch: webhookExpiryBatch})
	out := make([]db.ListOldestWebhookTargetsRow, 0, len(rows))
	for _, r := range rows {
		out = append(out, db.ListOldestWebhookTargetsRow(r))
	}
	return out, err
}

// expireOld expires what a subscription has waited for since before cutoff, at most one batch per request: the next one, or
// housekeeping, takes the rest.
func (x *webhookExpiry) expireOld(ctx context.Context, subscriptionID string, cutoff int64) error {
	targets, err := oldestWebhookTargets(ctx, x.tx.Q, webhookExcess{subscription: subscriptionID})
	if err != nil {
		return err
	}
	for _, t := range targets {
		if t.QueuedAt >= cutoff || x.left <= 0 {
			return nil
		}
		if err := x.expire(ctx, t, webhookExpiredAge); err != nil {
			return err
		}
	}
	return nil
}

// expire ends one target, and the event's body when nobody else waits for it.
func (x *webhookExpiry) expire(ctx context.Context, t db.ListOldestWebhookTargetsRow, detail string) error {
	x.left--
	n, err := x.tx.Q.ExpireWebhookTarget(ctx, db.ExpireWebhookTargetParams{DeliveryID: t.DeliveryID, SubscriptionID: t.SubscriptionID,
		Now: sql.NullInt64{Int64: x.tx.NowMicros(), Valid: true}, Detail: detail})
	if err != nil {
		return err
	}
	// Counted after the commit: an intake that is refused expires nothing.
	x.tx.AfterCommit(func() { x.metrics.WebhookExpired(metrics.WebhookExpiry(detail), n) })
	_, err = x.tx.Q.ClearFinishedWebhookBody(ctx, t.DeliveryID)
	return err
}
