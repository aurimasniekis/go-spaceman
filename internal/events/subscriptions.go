package events

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/events/template"
	"github.com/aurimasniekis/go-spaceman/internal/eventwaits"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/outbox"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// Cursor policies (SM-EVT-007).
const (
	StartNew  = "new"  // only events published after the consumer is (re)created
	StartAll  = "all"  // everything the stream still holds
	StartTime = "time" // from a time
	StartSeq  = "seq"  // from a stream sequence
)

// Delivery modes (SM-EVT-011, ADR-0042).
const (
	// DeliveryDurable is a JetStream durable consumer: acknowledged after the inbox commit, redelivered, replayable.
	DeliveryDurable = "durable"
	// DeliveryCore is a plain NATS Core subscription, for sources that publish without JetStream. It is non-durable:
	// nothing is acknowledged or redelivered, there is no cursor to replay or reset, and messages published while
	// SpaceMan is not connected are lost.
	DeliveryCore = "core"
)

// What a subscription does while its space is paused (SM-EVT-014, ADR-0049).
const (
	// PausedDefer keeps ingesting and holds back control's notification of new items until the space resumes (default).
	PausedDefer = "defer"
	// PausedWake keeps ingesting and notifies control at once, so a control run still running under Hold sees them.
	PausedWake = "wake"
	// PausedStop stops the subscription while the space is paused: durable events wait in the stream (core NATS
	// messages published meanwhile are lost) and are ingested after the space resumes.
	PausedStop = "stop"
)

func validWhilePaused(v *string) error {
	switch *v {
	case "":
		*v = PausedDefer
	case PausedDefer, PausedWake, PausedStop:
	default:
		return apperr.New(apperr.CodeInvalid, "while_paused must be defer, wake or stop")
	}
	return nil
}

// ownIngestSubjects is the allow-list of ingest_own (ADR-0104): the only subjects on which a subscription may ingest
// events this installation published itself. It holds the run dialog events (evt.spaceman.fleet.run.dialog_*), which
// report what a node saw on a run's terminal, and the node connection events (evt.spaceman.fleet.node.*, ADR-0108),
// which report a node agent's connection; both carry automation depth 0. Nothing that ingestion can itself cause
// (inbox, task, human action, cross-space, approval events…) may ever be added here: an item made from such an event
// would publish the next one. A subscription's subject must equal one of these exactly (no wildcards).
var ownIngestSubjects = []string{outbox.RunDialogDetectedName.Subject(), outbox.RunDialogClearedName.Subject(),
	outbox.NodeDisconnectedName.Subject(), outbox.NodeConnectedName.Subject()}

// nodeSubject reports whether subject is a node connection event's (ADR-0108): installation-wide, about a node and the
// spaces pinned to it (data.spaces) rather than one space (data.space_id).
func nodeSubject(subject string) bool {
	return subject == outbox.NodeDisconnectedName.Subject() || subject == outbox.NodeConnectedName.Subject()
}

// OwnIngestSubjects returns the subjects ingest_own is accepted for.
func OwnIngestSubjects() []string { return slices.Clone(ownIngestSubjects) }

// ownIngestAllowed reports whether subject is on the ingest_own allow-list.
func ownIngestAllowed(subject string) bool { return slices.Contains(ownIngestSubjects, subject) }

// errIngestOwn refuses ingest_own for a subscription whose subject is not on the allow-list.
func errIngestOwn(subject string) error {
	return apperr.New(apperr.CodeInvalid, "ingest_own is not allowed for subject %s: a subscription may ingest this SpaceMan's own events only "+
		"when its subject is exactly one of %s; events that ingestion can itself cause, such as inbox and task events, are never ingested as own",
		subject, strings.Join(ownIngestSubjects, ", "))
}

// errCoreCursor refuses cursor operations on core subscriptions.
func errCoreCursor(what string) error {
	return apperr.New(apperr.CodePrecondition,
		"%s is not possible: this subscription uses core NATS (non-durable), which keeps no history and has no cursor; only new messages are received", what)
}

// Subscription binds a template version (or a custom definition) to a space (SM-EVT-005).
type Subscription struct {
	ID             string               `json:"id"`
	SpaceID        string               `json:"space_id"`
	Name           string               `json:"name"`
	ConnectionID   string               `json:"connection_id"`
	Template       *TemplateRef         `json:"template,omitempty"`
	Follow         string               `json:"follow" enum:"pinned,latest" doc:"latest moves to newly published versions that keep the same subject"`
	Delivery       string               `json:"delivery" enum:"durable,core" doc:"durable: a JetStream durable consumer (acknowledged after the inbox commit, redelivered, replayable). core: a plain NATS Core subscription, NON-DURABLE: no replay, no redelivery, no cursor, and messages published while SpaceMan is disconnected are lost"`
	Custom         *template.Definition `json:"custom,omitempty"`
	Vars           map[string]string    `json:"vars"`
	Subject        string               `json:"subject" doc:"The effective Pulse filter"`
	Durable        string               `json:"durable" doc:"The durable name the Pulse operator must grant (empty for core subscriptions)"`
	Consumer       string               `json:"consumer" doc:"The JetStream consumer: <client_id>_<durable> (empty for core subscriptions)"`
	Grant          string               `json:"grant" doc:"The Pulse grant this subscription needs: durable:<subject>:<durable>, or subscribe:<subject> for core"`
	Enabled        bool                 `json:"enabled"`
	WhilePaused    string               `json:"while_paused" enum:"defer,wake,stop" doc:"While the space is paused: defer (default) keeps ingesting and tells control about new items when the space resumes; wake keeps ingesting and tells control at once; stop stops the subscription until the space resumes (durable events wait in the stream; core NATS messages published meanwhile are lost)"`
	IngestOwn      bool                 `json:"ingest_own" doc:"Ingest events this SpaceMan published itself (its spaceman-origin) on this subscription. Off by default: own events are filtered as a loop guard. Allowed only when the subject is exactly evt.spaceman.fleet.run.dialog_detected, evt.spaceman.fleet.run.dialog_cleared, evt.spaceman.fleet.node.disconnected or evt.spaceman.fleet.node.connected; refused for anything else, such as inbox or task events. Only own events at automation depth 0 are ingested, so SpaceMan's events about what an ingestion caused (its items and their tasks) are never ingested again; event_depth still applies."`
	IngestOwnScope string               `json:"ingest_own_scope" enum:"space,fleet" doc:"Whose own events ingest_own admits: space (default) only this space's run dialog events, and the node events of the node this space is pinned to, with data.spaces reduced to this space (the node's other spaces are not listed); fleet every space's and every node's, only while this space holds an installation administrator's fleet-scope grant (checked for every event: after a revocation other spaces' events are filtered). A fleet-scoped subscription ingests only the identifying fields of a dialog event's data: space_id, run_id, dialog_id, dialog, signal, detected_at, cleared_at; node events keep theirs: node_id, name, labels, spaces, last_seen_at, disconnected_at, connected_at."`
	Cursor         Cursor               `json:"cursor"`
	LastReplay     *Replay              `json:"last_replay,omitempty" doc:"The most recent explicit replay"`
	Pending        bool                 `json:"cursor_pending" doc:"A cursor change waits to be applied by the ingestion manager"`
	LastEventAt    *time.Time           `json:"last_event_at,omitempty"`
	Quarantined    int64                `json:"quarantined" doc:"Open quarantine entries"`
	State          string               `json:"state" enum:"running,stopped,error,disabled,paused" doc:"Runtime state reported by the ingestion manager (paused: stopped while the space is paused, while_paused stop)"`
	LastError      string               `json:"last_error,omitempty"`
	Version        int64                `json:"version"`
	CreatedAt      time.Time            `json:"created_at"`
	// IncludeConfidential and Webhook concern subscriptions on a webhook source (ADR-0129).
	IncludeConfidential bool                      `json:"include_confidential" doc:"Accept confidential issues and confidential or internal comments of a webhook source; off by default, and only an installation administrator turns it on"`
	Webhook             *WebhookSubscriptionState `json:"webhook,omitempty" doc:"Of a subscription on a webhook source"`
	// VersionWaiting is set where publishing held a following subscription back for its confidential events (ADR-0129).
	VersionWaiting int64 `json:"version_waiting_for_admin,omitempty" doc:"A newer published template version (its number) that waits for an installation administrator: the subscription follows the latest, but includes confidential events, so only an administrator moves it (by updating it to that version)"`
}

// Cursor is where a (re)created consumer starts.
type Cursor struct {
	Policy     string     `json:"policy" enum:"new,all,time,seq"`
	Time       *time.Time `json:"time,omitempty"`
	Seq        uint64     `json:"seq,omitempty"`
	Replay     bool       `json:"replay" doc:"Events delivered again are recorded as replayed, not as retries"`
	Generation int64      `json:"generation"`
}

// SubscriptionInput creates a subscription.
type SubscriptionInput struct {
	Name              string
	ConnectionID      string
	TemplateVersionID string
	Follow            string
	Custom            *template.Definition
	Vars              map[string]string
	Start             Cursor
	// Delivery is DeliveryDurable (default) or DeliveryCore; it cannot change later.
	Delivery string
	// WhilePaused is PausedDefer (default), PausedWake or PausedStop.
	WhilePaused string
	// IngestOwn ingests this installation's own events on an allow-listed subject (ADR-0104).
	IngestOwn bool
	// IngestOwnScope is ScopeSpace (default) or ScopeFleet (ADR-0106): fleet needs IngestOwn and the space's grant.
	IngestOwnScope string
	// IncludeConfidential accepts a webhook source's confidential events (ADR-0129 decision 8).
	IncludeConfidential bool
	// ConfidentialAuthority says whether the actor may let a subscription receive confidential events, which only an
	// installation administrator may (ADR-0129): nil refuses.
	ConfidentialAuthority func() error
}

// SubscriptionUpdate edits a subscription. Changing the effective subject needs an explicit cursor (Start): the
// consumer must be recreated, so "continue" is impossible. Core subscriptions have no cursor: Start is refused and a
// subject change simply resubscribes.
type SubscriptionUpdate struct {
	Name              string
	Enabled           bool
	TemplateVersionID string
	Follow            string
	Custom            *template.Definition
	Vars              map[string]string
	Start             *Cursor
	// WhilePaused changes the paused-space policy; empty keeps it.
	WhilePaused string
	// IngestOwn changes the own-event opt-in (ADR-0104); nil keeps it.
	IngestOwn *bool
	// IngestOwnScope changes the scope of ingest_own (ADR-0106); empty keeps it, except that turning ingest_own off
	// also returns it to ScopeSpace.
	IngestOwnScope string
	// IncludeConfidential changes whether confidential events are accepted; nil keeps it.
	IncludeConfidential *bool
	// ConfidentialAuthority is asked when the update leaves confidential events on and either turns them on or changes
	// which events arrive (subject, variables, definition or following): nil refuses.
	ConfidentialAuthority func() error
}

// checkConfidential refuses what only an installation administrator may do (ADR-0129).
func checkConfidential(authority func() error) error {
	if authority == nil {
		return apperr.New(apperr.CodeForbidden, "only an installation administrator may let a subscription receive confidential events")
	}
	return authority()
}

func errConfidentialNotWebhook() error {
	return apperr.New(apperr.CodeInvalid, "include_confidential is for subscriptions on a webhook source")
}

func durableFor(id string) string { return "sm-" + strings.ToLower(strings.TrimPrefix(id, "sub_")) }

func (svc *Service) definitionOf(ctx context.Context, q *db.Queries, r db.EventSubscription) (*template.Definition, *TemplateRef, error) {
	if r.CustomJson.Valid {
		var d template.Definition
		if err := json.Unmarshal([]byte(r.CustomJson.String), &d); err != nil {
			return nil, nil, err
		}
		return &d, nil, nil
	}
	vr, err := q.GetEventTemplateVersion(ctx, r.TemplateVersionID.String)
	if err != nil {
		return nil, nil, err
	}
	v, err := versionFromRow(vr)
	if err != nil {
		return nil, nil, err
	}
	ref := &TemplateRef{TemplateID: v.TemplateID, VersionID: v.ID, Version: v.Version}
	if t, err := q.GetEventTemplate(ctx, v.TemplateID); err == nil {
		ref.TemplateSlug = t.Slug
	}
	return &v.Definition, ref, nil
}

func validCursor(c *Cursor) error {
	switch c.Policy {
	case "":
		c.Policy = StartNew
	case StartNew, StartAll:
	case StartTime:
		if c.Time == nil {
			return apperr.New(apperr.CodeInvalid, "start.time is required for policy time")
		}
	case StartSeq:
		if c.Seq == 0 {
			return apperr.New(apperr.CodeInvalid, "start.seq is required for policy seq")
		}
	default:
		return apperr.New(apperr.CodeInvalid, "start.policy must be new, all, time or seq")
	}
	return nil
}

func cursorCols(c Cursor) (string, sql.NullInt64, sql.NullInt64) {
	var t, s sql.NullInt64
	if c.Time != nil {
		t = sql.NullInt64{Int64: c.Time.UnixMicro(), Valid: true}
	}
	if c.Seq > 0 {
		s = sql.NullInt64{Int64: int64(c.Seq), Valid: true} //nolint:gosec // stream sequences fit int64
	}
	return c.Policy, t, s
}

// resolve picks the definition of a create/update: a published template version, or a custom definition.
func (svc *Service) resolve(ctx context.Context, q *db.Queries, versionID string, custom *template.Definition) (*template.Definition, sql.NullString, sql.NullString, sql.NullString, error) {
	var none sql.NullString
	if (versionID == "") == (custom == nil) {
		return nil, none, none, none, apperr.New(apperr.CodeInvalid, "give exactly one of template_version_id or custom")
	}
	if custom != nil {
		if err := custom.Validate(); err != nil {
			return nil, none, none, none, apperr.New(apperr.CodeInvalid, "custom: %v", err)
		}
		return custom, none, none, sql.NullString{String: mustJSON(custom), Valid: true}, nil
	}
	vr, err := q.GetEventTemplateVersion(ctx, versionID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, none, none, none, apperr.New(apperr.CodeInvalid, "template version %q not found", versionID)
	} else if err != nil {
		return nil, none, none, none, err
	}
	if vr.Status != "published" {
		return nil, none, none, none, apperr.New(apperr.CodeInvalid, "subscriptions use published template versions only")
	}
	v, err := versionFromRow(vr)
	if err != nil {
		return nil, none, none, none, err
	}
	return &v.Definition, sql.NullString{String: v.TemplateID, Valid: true}, sql.NullString{String: v.ID, Valid: true}, none, nil
}

// CreateSubscription validates and binds a definition before anything is activated (SM-EVT-006).
func (svc *Service) CreateSubscription(ctx context.Context, actor audit.Actor, spaceID string, in SubscriptionInput) (*Subscription, error) {
	if in.Name == "" || len(in.Name) > 80 {
		return nil, apperr.New(apperr.CodeInvalid, "name is required (at most 80 characters)")
	}
	if in.Follow == "" {
		in.Follow = "pinned"
	}
	if in.Follow != "pinned" && in.Follow != "latest" {
		return nil, apperr.New(apperr.CodeInvalid, "follow must be pinned or latest")
	}
	if err := validCursor(&in.Start); err != nil {
		return nil, err
	}
	if err := validWhilePaused(&in.WhilePaused); err != nil {
		return nil, err
	}
	switch in.Delivery {
	case "":
		in.Delivery = DeliveryDurable
	case DeliveryDurable:
	case DeliveryCore:
		if in.Start.Policy != StartNew {
			return nil, apperr.New(apperr.CodeInvalid, "core NATS subscriptions are non-durable and keep no history: start.policy must be new")
		}
	default:
		return nil, apperr.New(apperr.CodeInvalid, "delivery must be durable or core")
	}
	id := ids.New(ids.Subscription)
	err := svc.s.W().TxNamed(ctx, "events.subscription_create", func(tx *store.Tx) error {
		sp, err := tx.Q.GetSpace(ctx, spaceID)
		if errors.Is(err, sql.ErrNoRows) {
			return notFound("space")
		} else if err != nil {
			return err
		}
		if sp.State == "archived" {
			return apperr.New(apperr.CodePrecondition, "the space is archived")
		}
		webhook, err := isWebhookConnection(ctx, tx.Q, in.ConnectionID)
		if err != nil {
			return err
		}
		if webhook {
			if err := webhookSubscriptionAllowed(ctx, tx.Q, spaceID, in); err != nil {
				return err
			}
		}
		if in.IncludeConfidential {
			if !webhook {
				return errConfidentialNotWebhook()
			}
			if err := checkConfidential(in.ConfidentialAuthority); err != nil {
				return err
			}
		}
		def, tmplID, verID, custom, err := svc.resolve(ctx, tx.Q, in.TemplateVersionID, in.Custom)
		if err != nil {
			return err
		}
		if custom.Valid && in.Follow == "latest" {
			return apperr.New(apperr.CodeInvalid, "custom definitions cannot follow a template")
		}
		b, err := def.Bind(in.Vars)
		if err != nil {
			return apperr.New(apperr.CodeInvalid, "%v", err)
		}
		if webhook {
			if err := webhookSubjectAllowed(ctx, tx.Q, in.ConnectionID, b.Subject); err != nil {
				return err
			}
		}
		if in.IngestOwn && !ownIngestAllowed(b.Subject) {
			return errIngestOwn(b.Subject)
		}
		if in.IngestOwnScope == "" {
			in.IngestOwnScope = ScopeSpace
		}
		if err := checkScope(ctx, tx.Q, spaceID, in.IngestOwnScope, in.IngestOwn); err != nil {
			return err
		}
		policy, st, ss := cursorCols(in.Start)
		if err := tx.Q.InsertEventSubscription(ctx, db.InsertEventSubscriptionParams{ID: id, SpaceID: spaceID, Name: in.Name, ConnectionID: in.ConnectionID,
			TemplateID: tmplID, TemplateVersionID: verID, Follow: in.Follow, CustomJson: custom, VarsJson: mustJSON(b.Vars), EffectiveSubject: b.Subject,
			Durable: durableFor(id), Enabled: 1, StartPolicy: policy, StartTime: st, StartSeq: ss, CreatedAt: tx.NowMicros(), CreatedBy: actor.ID,
			UpdatedAt: tx.NowMicros(), Delivery: in.Delivery, WhilePaused: in.WhilePaused, IngestOwn: b2i(in.IngestOwn),
			IngestOwnScope: in.IngestOwnScope}); err != nil {
			if isUnique(err) {
				return apperr.New(apperr.CodeAlreadyExists, "this space already has a subscription named %q", in.Name)
			}
			return err
		}
		if in.IncludeConfidential {
			if err := tx.Q.SetSubscriptionIncludeConfidential(ctx, db.SetSubscriptionIncludeConfidentialParams{IncludeConfidential: 1, ID: id}); err != nil {
				return err
			}
		}
		if err := svc.changes.Record(ctx, tx, spaceID, "event_subscription", id, "created", 1); err != nil {
			return err
		}
		_, err = svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: "event_subscription.created", Target: audit.Target{Type: "event_subscription", ID: id},
			Details: map[string]any{"space_id": spaceID, "subject": b.Subject, "durable": durableFor(id), "start": policy, "custom": custom.Valid, "delivery": in.Delivery,
				"while_paused": in.WhilePaused, "ingest_own": in.IngestOwn, "ingest_own_scope": in.IngestOwnScope,
				"include_confidential": in.IncludeConfidential}})
		return err
	})
	if err != nil {
		return nil, err
	}
	svc.notify()
	return svc.GetSubscription(ctx, spaceID, id)
}

// UpdateSubscription edits a subscription. A changed subject requires an explicit cursor; a cursor given without a
// subject change is applied as well (recreating the consumer).
func (svc *Service) UpdateSubscription(ctx context.Context, actor audit.Actor, spaceID, id string, version int64, in SubscriptionUpdate) (*Subscription, error) {
	if in.Start != nil {
		if err := validCursor(in.Start); err != nil {
			return nil, err
		}
	}
	if in.WhilePaused != "" {
		if err := validWhilePaused(&in.WhilePaused); err != nil {
			return nil, err
		}
	}
	replayed := false
	err := svc.s.W().TxNamed(ctx, "events.subscription_update", func(tx *store.Tx) error {
		cur, err := tx.Q.GetEventSubscription(ctx, id)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && cur.SpaceID != spaceID) {
			return notFound("subscription")
		} else if err != nil {
			return err
		}
		if cur.Version != version {
			return apperr.New(apperr.CodePrecondition, "the subscription changed since version %d", version)
		}
		core := cur.Delivery == DeliveryCore
		if core && in.Start != nil {
			return errCoreCursor("setting a cursor (start now or replay)")
		}
		webhook, err := isWebhookConnection(ctx, tx.Q, cur.ConnectionID)
		if err != nil {
			return err
		}
		if webhook && in.Start != nil {
			return errWebhookCursor()
		}
		versionID := in.TemplateVersionID
		if versionID == "" && in.Custom == nil {
			versionID, in.Custom = cur.TemplateVersionID.String, nil
			if cur.CustomJson.Valid {
				var d template.Definition
				_ = json.Unmarshal([]byte(cur.CustomJson.String), &d)
				in.Custom, versionID = &d, ""
			}
		}
		def, templateID, verID, custom, err := svc.resolve(ctx, tx.Q, versionID, in.Custom)
		if err != nil {
			return err
		}
		follow := in.Follow
		if follow == "" {
			follow = cur.Follow
		}
		if custom.Valid {
			follow = "pinned"
		}
		vars := in.Vars
		if vars == nil {
			_ = json.Unmarshal([]byte(cur.VarsJson), &vars)
		}
		b, err := def.Bind(vars)
		if err != nil {
			return apperr.New(apperr.CodeInvalid, "%v", err)
		}
		if webhook {
			if err := webhookSubjectAllowed(ctx, tx.Q, cur.ConnectionID, b.Subject); err != nil {
				return err
			}
		}
		wasConfidential := cur.IncludeConfidential == 1
		confidential := wasConfidential
		if in.IncludeConfidential != nil {
			confidential = *in.IncludeConfidential
		}
		// Nothing confidential arrives any more, so what publishing held back for that is released at once (ADR-0129). A
		// version the request names, other than the current one, stays the caller's choice.
		released := false
		if wasConfidential && !confidential && follow == "latest" && templateID.Valid && verID == cur.TemplateVersionID {
			latest, lb, err := latestKeepingSubject(ctx, tx.Q, templateID.String, vars, b.Subject)
			if err != nil {
				return err
			}
			if latest != "" && latest != verID.String {
				b, verID, released = lb, sql.NullString{String: latest, Valid: true}, true
			}
		}
		if confidential {
			if !webhook {
				return errConfidentialNotWebhook()
			}
			// A change of what arrives widens confidential access as turning it on does.
			if !wasConfidential || b.Subject != cur.EffectiveSubject || mustJSON(b.Vars) != cur.VarsJson || verID != cur.TemplateVersionID ||
				custom != cur.CustomJson || follow != cur.Follow {
				if err := checkConfidential(in.ConfidentialAuthority); err != nil {
					return err
				}
			}
		}
		gen, replay := cur.CursorGeneration, cur.Replay
		policy, st, ss := cur.StartPolicy, cur.StartTime, cur.StartSeq
		if b.Subject != cur.EffectiveSubject && in.Start == nil && !core && !webhook {
			return apperr.New(apperr.CodeInvalid, "the subject changes from %s to %s: choose where the new consumer starts (start.policy)", cur.EffectiveSubject, b.Subject)
		}
		if in.Start != nil {
			gen++
			policy, st, ss = cursorCols(*in.Start)
			replay = b2i(in.Start.Policy != StartNew)
		}
		name := in.Name
		if name == "" {
			name = cur.Name
		}
		whilePaused := in.WhilePaused
		if whilePaused == "" {
			whilePaused = cur.WhilePaused
		}
		// The opt-in is checked against the subject the update leaves, so a subject change cannot carry it off the
		// allow-list either.
		ingestOwn := cur.IngestOwn == 1
		if in.IngestOwn != nil {
			ingestOwn = *in.IngestOwn
		}
		if ingestOwn && !ownIngestAllowed(b.Subject) {
			return errIngestOwn(b.Subject)
		}
		// The scope is checked against the state the update leaves, with the grant as it is now: a subscription
		// whose space lost its grant cannot be updated while it keeps fleet (ADR-0106).
		scope := in.IngestOwnScope
		if scope == "" {
			scope = cur.IngestOwnScope
			if !ingestOwn {
				scope = ScopeSpace
			}
		}
		if err := checkScope(ctx, tx.Q, spaceID, scope, ingestOwn); err != nil {
			return err
		}
		if _, err := tx.Q.UpdateEventSubscription(ctx, db.UpdateEventSubscriptionParams{Name: name, TemplateID: templateID, TemplateVersionID: verID, Follow: follow, CustomJson: custom,
			VarsJson: mustJSON(b.Vars), EffectiveSubject: b.Subject, Enabled: b2i(in.Enabled), CursorGeneration: gen, StartPolicy: policy, StartTime: st,
			StartSeq: ss, Replay: replay, WhilePaused: whilePaused, IngestOwn: b2i(ingestOwn), IngestOwnScope: scope, Now: tx.NowMicros(), ID: id, Version: version}); err != nil {
			if isUnique(err) {
				return apperr.New(apperr.CodeAlreadyExists, "this space already has a subscription named %q", name)
			}
			return err
		}
		if confidential != wasConfidential {
			if err := tx.Q.SetSubscriptionIncludeConfidential(ctx, db.SetSubscriptionIncludeConfidentialParams{IncludeConfidential: b2i(confidential), ID: id}); err != nil {
				return err
			}
		}
		if err := svc.changes.Record(ctx, tx, spaceID, "event_subscription", id, "updated", version+1); err != nil {
			return err
		}
		// Open event waits this subscription covered are checked again: disabled, or changed so it no longer covers them,
		// they resolve as uncovered unless another subscription still covers them (ADR-0123 decision B).
		reason := eventwaits.ReasonSubscriptionChanged
		if !in.Enabled {
			reason = eventwaits.ReasonSubscriptionDisabled
		}
		if err := svc.recheckWaits(ctx, tx, eventwaits.CoverageChange{SpaceID: spaceID, SubscriptionID: id, Name: name, Reason: reason,
			Rescoped: b.Subject != cur.EffectiveSubject}); err != nil {
			return err
		}
		details := map[string]any{"subject": b.Subject, "enabled": in.Enabled, "while_paused": whilePaused, "ingest_own": ingestOwn, "ingest_own_scope": scope,
			"include_confidential": confidential}
		if confidential != wasConfidential {
			details["include_confidential_changed"] = true
		}
		if released {
			details["template_version_id"] = verID.String
		}
		if in.Start != nil {
			details["cursor"] = policy
			details["replay"] = replay == 1
			if replay == 1 {
				// A cursor change that re-delivers events is a replay like any other: it is in the replay history.
				rid, err := recordReplay(ctx, tx, actor, cur, gen, *in.Start, "cursor changed with the subscription", false)
				if err != nil {
					return err
				}
				details["replay_id"] = rid
				replayed = true
			}
		}
		_, err = svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: "event_subscription.updated", Target: audit.Target{Type: "event_subscription", ID: id},
			Details: details})
		return err
	})
	if err != nil {
		return nil, err
	}
	if replayed {
		svc.o.Metrics.IngestReplay()
	}
	svc.notify()
	return svc.GetSubscription(ctx, spaceID, id)
}

// latestKeepingSubject returns the latest published version of a template and its binding with vars, or "" where that
// does not bind with them or would change the subject: such a move is never made silently.
func latestKeepingSubject(ctx context.Context, q *db.Queries, templateID string, vars map[string]string, subject string) (string, *template.Bound, error) {
	row, err := q.LatestPublishedTemplateVersion(ctx, templateID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, nil
	} else if err != nil {
		return "", nil, err
	}
	v, err := versionFromRow(row)
	if err != nil {
		return "", nil, err
	}
	if b, err := v.Definition.Bind(vars); err == nil && b.Subject == subject {
		return v.ID, b, nil
	}
	return "", nil, nil
}

// DeleteSubscription removes a subscription; the manager stops its consumer (the consumer itself is left for the Pulse
// operator, who also holds its grant).
func (svc *Service) DeleteSubscription(ctx context.Context, actor audit.Actor, spaceID, id string) error {
	var waiting []db.ListWaitingWebhookTargetsRow // empty for a Pulse subscription
	err := svc.s.W().TxNamed(ctx, "events.subscription_delete", func(tx *store.Tx) error {
		cur, err := tx.Q.GetEventSubscription(ctx, id)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && cur.SpaceID != spaceID) {
			return notFound("subscription")
		} else if err != nil {
			return err
		}
		if waiting, err = tx.Q.ListWaitingWebhookTargets(ctx, id); err != nil {
			return err
		}
		if _, err := tx.Q.DeleteEventSubscription(ctx, id); err != nil {
			return err
		}
		if err := svc.recheckWaits(ctx, tx, eventwaits.CoverageChange{SpaceID: spaceID, SubscriptionID: id, Name: cur.Name,
			Reason: eventwaits.ReasonSubscriptionDeleted, Rescoped: true}); err != nil {
			return err
		}
		if err := svc.changes.Record(ctx, tx, spaceID, "event_subscription", id, "deleted", cur.Version+1); err != nil {
			return err
		}
		_, err = svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: "event_subscription.deleted", Target: audit.Target{Type: "event_subscription", ID: id},
			Details: map[string]any{"space_id": spaceID, "durable": cur.Durable}})
		return err
	})
	if err != nil {
		return err
	}
	svc.notify()
	if err := svc.clearWebhookBodies(context.WithoutCancel(ctx), waiting); err != nil {
		svc.o.Log.Warn("clear the webhook events of a deleted subscription", slog.String("subscription", id), obs.Err(err))
	}
	return nil
}

// recheckWaits re-checks the coverage of the open event waits a changed subscription covered, inside its write
// transaction (ADR-0123 §4).
func (svc *Service) recheckWaits(ctx context.Context, tx *store.Tx, ch eventwaits.CoverageChange) error {
	if svc.o.Waits == nil {
		return nil
	}
	return svc.o.Waits.RecheckCoverage(ctx, tx, ch)
}

func (svc *Service) subFromRow(ctx context.Context, r db.EventSubscription) (*Subscription, error) {
	s := &Subscription{ID: r.ID, SpaceID: r.SpaceID, Name: r.Name, ConnectionID: r.ConnectionID, Follow: r.Follow, Delivery: r.Delivery, Subject: r.EffectiveSubject,
		Durable: r.Durable, Enabled: r.Enabled == 1, WhilePaused: r.WhilePaused, IngestOwn: r.IngestOwn == 1, IngestOwnScope: r.IngestOwnScope, IncludeConfidential: r.IncludeConfidential == 1, Version: r.Version, CreatedAt: fromMicros(r.CreatedAt), Vars: map[string]string{},
		// Core subscriptions have no cursor to apply.
		Pending: r.Delivery != DeliveryCore && r.AppliedGeneration < r.CursorGeneration,
		Cursor:  Cursor{Policy: r.StartPolicy, Replay: r.Replay == 1, Generation: r.CursorGeneration}}
	_ = json.Unmarshal([]byte(r.VarsJson), &s.Vars)
	if r.StartTime.Valid {
		t := fromMicros(r.StartTime.Int64)
		s.Cursor.Time = &t
	}
	if r.StartSeq.Valid {
		s.Cursor.Seq = uint64(r.StartSeq.Int64) //nolint:gosec // stored from a uint64
	}
	if r.LastEventAt.Valid {
		t := fromMicros(r.LastEventAt.Int64)
		s.LastEventAt = &t
	}
	def, ref, err := svc.definitionOf(ctx, svc.s.R(), r)
	if err != nil {
		return nil, err
	}
	if ref != nil {
		s.Template = ref
	} else {
		s.Custom = def
	}
	if ref != nil && s.Follow == "latest" && s.IncludeConfidential {
		latest, err := svc.s.R().LatestPublishedTemplateVersion(ctx, ref.TemplateID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if err == nil && latest.Version > ref.Version {
			s.VersionWaiting = latest.Version
		}
	}
	if r.Delivery == DeliveryCore {
		// No consumer: a plain subscription, which Pulse's subscribe grant allows (docs/contracts/pulse.md).
		s.Durable, s.Grant = "", "subscribe:"+r.EffectiveSubject
	} else if c, err := svc.s.R().GetEventConnection(ctx, r.ConnectionID); errors.Is(err, sql.ErrNoRows) {
		// A webhook source: no consumer, grant or cursor.
		s.Durable, s.Pending = "", false
		if s.Webhook, err = svc.webhookSubscriptionState(ctx, r); err != nil {
			return nil, err
		}
	} else {
		if err == nil {
			s.Consumer = c.ClientID + "_" + r.Durable
		}
		s.Grant = "durable:" + r.EffectiveSubject + ":" + r.Durable
	}
	if s.Quarantined, err = svc.s.R().CountOpenQuarantine(ctx, r.ID); err != nil {
		return nil, err
	}
	s.State, s.LastError = svc.runtimeState(r.ID, s.Enabled)
	if rows, err := svc.s.R().ListSubscriptionReplays(ctx, db.ListSubscriptionReplaysParams{SubscriptionID: r.ID, Limit: 1}); err == nil && len(rows) == 1 {
		s.LastReplay = replayFromRow(rows[0], r.CursorGeneration)
	}
	return s, nil
}

// GetSubscription returns a subscription of a space.
func (svc *Service) GetSubscription(ctx context.Context, spaceID, id string) (*Subscription, error) {
	r, err := svc.s.R().GetEventSubscription(ctx, id)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && r.SpaceID != spaceID) {
		return nil, notFound("subscription")
	} else if err != nil {
		return nil, err
	}
	return svc.subFromRow(ctx, r)
}

// ListSubscriptions returns a space's subscriptions.
func (svc *Service) ListSubscriptions(ctx context.Context, spaceID string) ([]*Subscription, error) {
	rows, err := svc.s.R().ListEventSubscriptionsBySpace(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	out := make([]*Subscription, 0, len(rows))
	for _, r := range rows {
		s, err := svc.subFromRow(ctx, r)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}
