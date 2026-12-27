// Package messages is SpaceMan's durable communication between agents, control and operators (SM-COMM-*). SpaceMan
// owns delivery state: a message is stored until a recipient can see it, available once a notice was accepted by the
// recipient's terminal or the recipient fetched it, acknowledged only through an explicit acknowledgement (the agent's
// tool or an operator action, never terminal text), and resolved when a request is answered or closed.
package messages

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/attachments"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/changefeed"
	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// States.
const (
	Stored       = "stored"
	Available    = "available"
	Acknowledged = "acknowledged"
	Resolved     = "resolved"
)

// Message is one durable message.
type Message struct {
	ID            string     `json:"id"`
	SpaceID       string     `json:"space_id"`
	FromKind      string     `json:"from_kind" enum:"run,operator,system"`
	FromID        string     `json:"from_id,omitempty"`
	FromLabel     string     `json:"from_label,omitempty"`
	ToKind        string     `json:"to_kind" enum:"run,role,control,operators,instance" doc:"instance: to an agent instance (SpaceMan's own results, such as an event wait's), read by whichever run of it is live"`
	ToID          string     `json:"to_id,omitempty"`
	Kind          string     `json:"kind" enum:"message,request,reply,notification"`
	Subject       string     `json:"subject"`
	Body          string     `json:"body" doc:"Markdown; untrusted when an agent wrote it"`
	CorrelationID string     `json:"correlation_id,omitempty"`
	ReplyTo       string     `json:"reply_to,omitempty"`
	State         string     `json:"state" enum:"stored,available,acknowledged,resolved"`
	DeliveredVia  string     `json:"delivered_via,omitempty" enum:",terminal_notice,mcp_fetch,operator_view"`
	AvailableAt   *time.Time `json:"available_at,omitempty"`
	// DeliverAt is set on a scheduled message (ADR-0065): it is not delivered, noticed or counted as waiting work before
	// this time. It stays set after delivery; a cancelled one is resolved with CancelledResolution.
	DeliverAt      *time.Time `json:"deliver_at,omitempty" doc:"Scheduled for this time: not delivered before it"`
	AcknowledgedAt *time.Time `json:"acknowledged_at,omitempty"`
	AcknowledgedBy string     `json:"acknowledged_by,omitempty"`
	ResolvedAt     *time.Time `json:"resolved_at,omitempty"`
	Resolution     string     `json:"resolution,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	Version        int64      `json:"version"`
	// RoutedFrom and RouteReason say where SpaceMan had addressed the message before it routed it on, and why
	// (ADR-0123 §9.3: an instance that ended for good with it unread).
	RoutedFrom  string `json:"routed_from,omitempty" doc:"Where the message was addressed before SpaceMan routed it, such as instance:<id>"`
	RouteReason string `json:"route_reason,omitempty" enum:",instance_ended" doc:"Why it was routed: instance_ended (the instance ended for good with it unread)"`
	// Attachments are files of the space the body references (SM-ATT-001).
	Attachments []*attachments.Attachment `json:"attachments,omitempty"`
}

// ToInstance is the to_kind of a message to an agent instance (ADR-0123 §6.2). Only SpaceMan writes one: ParseTo refuses
// it, so an agent cannot address an instance.
const ToInstance = "instance"

// RouteInstanceEnded is the route reason of an instance message moved to control because its instance ended for good.
const RouteInstanceEnded = "instance_ended"

// OwnerKind is the attachment owner kind of messages.
const OwnerKind = "message"

// MaxAttachments bounds a message's attachments.
const MaxAttachments = 20

// From identifies a sender; it is set from the caller's identity, never from the request body.
type From struct {
	Kind, ID, Label string
}

// SendInput is a new message. To is "control", "operators", "role:<name>" or "run:<id>".
type SendInput struct {
	To            string
	Kind          string
	Subject, Body string
	CorrelationID string
	ReplyTo       string
	DedupKey      string
	// AttachmentIDs are attachments of the space the message references.
	AttachmentIDs []string
	// DeliverAt or Delay schedules the message (ADR-0065): only to control, MinDelay to MaxDelay ahead, at most
	// MaxScheduled pending per space. With a dedup key, a pending scheduled message to control with the same key (from
	// any sender, so a later control run too) is returned instead of a new one.
	DeliverAt time.Time
	Delay     time.Duration
}

// Scheduling bounds (ADR-0065).
const (
	MinDelay     = time.Minute
	MaxDelay     = 30 * 24 * time.Hour
	MaxScheduled = 50
	// CancelledResolution is the resolution of a scheduled message cancelled before it was due.
	CancelledResolution = "cancelled before delivery"
)

// Service manages messages.
type Service struct {
	s       *store.Store
	audit   *audit.Writer
	changes *changefeed.Recorder
	// Kick wakes the notifier after a commit (nil: no notifier).
	Kick func()
	// fetched tells the notifier that a run fetched its messages (nil: no notifier): a notice queued into its turn is
	// then no longer outstanding (ADR-0110).
	fetched func(runID string)
	// Clock decides when scheduled messages are due (nil: the store's clock). Tests inject a fake.
	Clock clock.Clock
}

// now is the time scheduled messages are compared with.
func (svc *Service) now() time.Time {
	if svc.Clock != nil {
		return svc.Clock.Now()
	}
	return svc.s.Now()
}

func micros(t time.Time) sql.NullInt64 { return sql.NullInt64{Int64: t.UnixMicro(), Valid: true} }

// New returns the service.
func New(s *store.Store, aw *audit.Writer, ch *changefeed.Recorder) *Service {
	return &Service{s: s, audit: aw, changes: ch}
}

var (
	reRole      = regexp.MustCompile(`^[a-z][a-z0-9-]{0,47}$`)
	errNotFound = apperr.New(apperr.CodeNotFound, "message not found")
)

func tp(v sql.NullInt64) *time.Time {
	if !v.Valid {
		return nil
	}
	t := time.UnixMicro(v.Int64).UTC()
	return &t
}

func fromRow(r db.Message) *Message {
	return &Message{ID: r.ID, SpaceID: r.SpaceID, FromKind: r.FromKind, FromID: r.FromID, FromLabel: r.FromLabel, ToKind: r.ToKind, ToID: r.ToID,
		Kind: r.Kind, Subject: r.Subject, Body: r.Body, CorrelationID: r.CorrelationID, ReplyTo: r.ReplyTo, State: r.State, DeliveredVia: r.DeliveredVia,
		AvailableAt: tp(r.AvailableAt), AcknowledgedAt: tp(r.AcknowledgedAt), AcknowledgedBy: r.AcknowledgedBy, ResolvedAt: tp(r.ResolvedAt),
		Resolution: r.Resolution, CreatedAt: time.UnixMicro(r.CreatedAt).UTC(), Version: r.Version, DeliverAt: tp(r.DeliverAt),
		RoutedFrom: r.RoutedFrom, RouteReason: r.RouteReason}
}

// ParseTo splits a recipient an agent or operator may address. An instance is not one: only SpaceMan writes to an
// instance (ADR-0123 §6.2).
func ParseTo(to string) (kind, id string, err error) {
	switch {
	case to == "control" || to == "operators":
		return to, "", nil
	case strings.HasPrefix(to, "role:") && reRole.MatchString(strings.TrimPrefix(to, "role:")):
		return "role", strings.TrimPrefix(to, "role:"), nil
	case strings.HasPrefix(to, "run:") && ids.Valid(ids.Run, strings.TrimPrefix(to, "run:")):
		return "run", strings.TrimPrefix(to, "run:"), nil
	}
	return "", "", apperr.New(apperr.CodeInvalid, `to must be "control", "operators", "role:<name>" or "run:<run id>"`)
}

// Send stores a message. A repeated dedup key from the same sender returns the original (created=false), so retries
// never duplicate (SM-COMM-004). A reply resolves the request it answers.
func (svc *Service) Send(ctx context.Context, actor audit.Actor, spaceID string, from From, in SendInput) (*Message, bool, error) {
	toKind, toID, err := ParseTo(in.To)
	if err != nil {
		return nil, false, err
	}
	v := &apperr.Validation{}
	if in.Kind == "" {
		in.Kind = "message"
	}
	switch in.Kind {
	case "message", "request", "notification":
	case "reply":
		if in.ReplyTo == "" {
			v.Add("reply_to", "a reply names the message it answers")
		}
	default:
		v.Add("kind", "must be message, request, reply or notification")
	}
	in.Subject = strings.TrimSpace(in.Subject)
	if in.Subject == "" || utf8.RuneCountInString(in.Subject) > 200 {
		v.Add("subject", "is required (at most 200 characters)")
	}
	if len(in.Body) > 100_000 {
		v.Add("body", "at most 100000 bytes")
	}
	if len(in.DedupKey) > 256 || len(in.CorrelationID) > 256 {
		v.Add("dedup_key", "keys are at most 256 characters")
	}
	if len(in.AttachmentIDs) > MaxAttachments {
		v.Add("attachment_ids", "at most %d attachments", MaxAttachments)
	}
	now := svc.now()
	deliverAt, err := scheduleTime(v, now, in, toKind)
	if err != nil {
		return nil, false, err
	}
	if err := v.Err(); err != nil {
		return nil, false, err
	}
	id := ids.New(ids.Message)
	created := false
	err = svc.s.W().TxNamed(ctx, "messages.send", func(tx *store.Tx) error {
		created = false
		if !deliverAt.IsZero() && in.DedupKey != "" {
			ex, err := tx.Q.GetScheduledByDedup(ctx, db.GetScheduledByDedupParams{SpaceID: spaceID, Now: micros(now), DedupKey: in.DedupKey})
			if err == nil {
				id = ex.ID
				return nil
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		if in.DedupKey != "" {
			if ex, err := tx.Q.GetMessageByDedup(ctx, db.GetMessageByDedupParams{SpaceID: spaceID, FromKind: from.Kind, FromID: from.ID, DedupKey: in.DedupKey}); err == nil {
				if !deliverAt.IsZero() {
					// Keys stay per sender forever, but a pending reminder with this key was matched above: returning a
					// delivered reminder or a plain message would silently drop the new one (ADR-0065).
					return apperr.New(apperr.CodeConflict, "dedup_key already used by message %s; use a new key", ex.ID)
				}
				id = ex.ID
				return nil
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		if toKind == "run" {
			r, err := tx.Q.GetRun(ctx, toID)
			if err != nil || r.SpaceID != spaceID {
				return apperr.New(apperr.CodeInvalid, "run %q is not a run of this space", toID)
			}
			if r.Kind == proto.KindInquiry {
				return apperr.New(apperr.CodeForbidden, "run %q is an inquiry run, which takes no messages", toID)
			}
		}
		if toKind == "role" && toID == proto.RoleInquiry {
			// The name is reserved for inquiry runs (ADR-0130); a space that had a role of this name keeps using it.
			if _, err := tx.Q.GetSpaceRole(ctx, db.GetSpaceRoleParams{SpaceID: spaceID, Name: toID}); errors.Is(err, sql.ErrNoRows) {
				return apperr.New(apperr.CodeForbidden, "inquiry runs take no messages")
			} else if err != nil {
				return err
			}
		}
		var orig db.Message
		if in.ReplyTo != "" {
			o, err := tx.Q.GetMessage(ctx, in.ReplyTo)
			if err != nil || o.SpaceID != spaceID {
				return apperr.New(apperr.CodeInvalid, "reply_to %q is not a message of this space", in.ReplyTo)
			}
			orig = o
			if in.CorrelationID == "" {
				in.CorrelationID = o.CorrelationID
			}
		}
		if err := tx.Q.InsertMessage(ctx, db.InsertMessageParams{ID: id, SpaceID: spaceID, FromKind: from.Kind, FromID: from.ID, FromLabel: from.Label,
			ToKind: toKind, ToID: toID, Kind: in.Kind, Subject: in.Subject, Body: in.Body, CorrelationID: in.CorrelationID, ReplyTo: in.ReplyTo,
			DedupKey: in.DedupKey, CreatedAt: tx.NowMicros()}); err != nil {
			return err
		}
		if !deliverAt.IsZero() {
			n, err := tx.Q.CountScheduledMessages(ctx, db.CountScheduledMessagesParams{SpaceID: spaceID, Now: micros(now)})
			if err != nil {
				return err
			}
			if n >= MaxScheduled {
				return apperr.New(apperr.CodeRateLimited, "the space already has %d scheduled messages; cancel one first", n)
			}
			if err := tx.Q.SetMessageDeliverAt(ctx, db.SetMessageDeliverAtParams{DeliverAt: micros(deliverAt), ID: id}); err != nil {
				return err
			}
		}
		if err := attachments.Reference(ctx, tx, spaceID, OwnerKind, id, in.AttachmentIDs); err != nil {
			return err
		}
		created = true
		if in.Kind == "reply" && orig.Kind == "request" && orig.State != Resolved {
			if _, err := tx.Q.ResolveMessage(ctx, db.ResolveMessageParams{Now: sql.NullInt64{Int64: tx.NowMicros(), Valid: true}, Resolution: "replied: " + id,
				ID: orig.ID}); err != nil {
				return err
			}
			if err := svc.changes.Record(ctx, tx, spaceID, "message", orig.ID, "updated", orig.Version+1); err != nil {
				return err
			}
		}
		if err := svc.changes.Record(ctx, tx, spaceID, "message", id, "created", 1); err != nil {
			return err
		}
		details := map[string]any{"space_id": spaceID, "to": in.To, "kind": in.Kind, "reply_to": in.ReplyTo}
		if !deliverAt.IsZero() {
			details["deliver_at"] = deliverAt.UTC().Format(time.RFC3339)
		}
		_, err := svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: "message.sent", Target: audit.Target{Type: "message", ID: id}, Details: details})
		return err
	})
	if err != nil {
		return nil, false, err
	}
	if created && svc.Kick != nil {
		svc.Kick()
	}
	m, err := svc.Get(ctx, spaceID, id)
	return m, created, err
}

// scheduleTime validates a scheduled send and returns its delivery time (zero: deliver now).
func scheduleTime(v *apperr.Validation, now time.Time, in SendInput, toKind string) (time.Time, error) {
	if in.DeliverAt.IsZero() && in.Delay == 0 {
		return time.Time{}, nil
	}
	if !in.DeliverAt.IsZero() && in.Delay != 0 {
		return time.Time{}, apperr.New(apperr.CodeInvalid, "give deliver_at or delay, not both")
	}
	if toKind != "control" {
		return time.Time{}, apperr.New(apperr.CodeInvalid, "only messages to control can be scheduled")
	}
	if in.Kind == "reply" {
		return time.Time{}, apperr.New(apperr.CodeInvalid, "a reply cannot be scheduled")
	}
	at := in.DeliverAt
	if in.Delay != 0 {
		at = now.Add(in.Delay)
	}
	if d := at.Sub(now); d < MinDelay || d > MaxDelay {
		v.Add("deliver_at", "must be between 1 minute and 30 days from now")
	}
	return at, nil
}

// Scheduled returns a space's pending scheduled messages, earliest first.
func (svc *Service) Scheduled(ctx context.Context, spaceID string) ([]*Message, error) {
	rows, err := svc.s.R().ListScheduledMessages(ctx, db.ListScheduledMessagesParams{SpaceID: spaceID, Now: micros(svc.now()), Lim: MaxScheduled * 2})
	if err != nil {
		return nil, err
	}
	out := make([]*Message, 0, len(rows))
	for _, r := range rows {
		out = append(out, fromRow(r))
	}
	if _, err := svc.withAttachments(ctx, out...); err != nil {
		return nil, err
	}
	return out, nil
}

// Cancel cancels a scheduled message that is not yet due: it is resolved with CancelledResolution and never delivered.
func (svc *Service) Cancel(ctx context.Context, actor audit.Actor, spaceID, id string) (*Message, error) {
	err := svc.s.W().TxNamed(ctx, "messages.cancel", func(tx *store.Tx) error {
		m, err := tx.Q.GetMessage(ctx, id)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && m.SpaceID != spaceID) {
			return errNotFound
		} else if err != nil {
			return err
		}
		n, err := tx.Q.CancelScheduledMessage(ctx, db.CancelScheduledMessageParams{Now: micros(svc.now()), Resolution: CancelledResolution, ID: id})
		if err != nil {
			return err
		}
		if n == 0 {
			return apperr.New(apperr.CodeConflict, "message %s is not a scheduled message that is still pending", id)
		}
		if err := svc.changes.Record(ctx, tx, spaceID, "message", id, "updated", m.Version+1); err != nil {
			return err
		}
		_, err = svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: "message.cancelled", Target: audit.Target{Type: "message", ID: id},
			Details: map[string]any{"space_id": spaceID}})
		return err
	})
	if err != nil {
		return nil, err
	}
	return svc.Get(ctx, spaceID, id)
}

// Get returns a message of a space.
func (svc *Service) Get(ctx context.Context, spaceID, id string) (*Message, error) {
	r, err := svc.s.R().GetMessage(ctx, id)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && r.SpaceID != spaceID) {
		return nil, errNotFound
	} else if err != nil {
		return nil, err
	}
	return svc.withAttachments(ctx, fromRow(r))
}

// withAttachments sets the messages' attachments (one query).
func (svc *Service) withAttachments(ctx context.Context, l ...*Message) (*Message, error) {
	ids := make([]string, 0, len(l))
	for _, m := range l {
		ids = append(ids, m.ID)
	}
	by, err := attachments.ByOwners(ctx, svc.s.R(), OwnerKind, ids)
	if err != nil {
		return nil, err
	}
	for _, m := range l {
		m.Attachments = by[m.ID]
	}
	if len(l) == 0 {
		return nil, nil
	}
	return l[0], nil
}

// List returns a space's recent messages, newest first.
func (svc *Service) List(ctx context.Context, spaceID string, limit int) ([]*Message, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	rows, err := svc.s.R().ListSpaceMessages(ctx, db.ListSpaceMessagesParams{SpaceID: spaceID, Limit: int64(limit)})
	if err != nil {
		return nil, err
	}
	out := make([]*Message, 0, len(rows))
	for _, r := range rows {
		out = append(out, fromRow(r))
	}
	if _, err := svc.withAttachments(ctx, out...); err != nil {
		return nil, err
	}
	return out, nil
}

// OperatorPending counts messages waiting for operators in a space.
func (svc *Service) OperatorPending(ctx context.Context, spaceID string) (int64, error) {
	return svc.s.R().CountOperatorMessages(ctx, spaceID)
}

// Recipient is a run reading its messages. InstanceID is its agent instance: messages to the instance are its too.
type Recipient struct {
	SpaceID, RunID, Role string
	InstanceID           string
	Control              bool
}

// HumanNotice is a human-action outcome waiting for the requester, or for the run it was routed to when the
// requester's run had ended (then OriginalRun, RoutedFrom and RouteReason say whose it was and why it is yours).
type HumanNotice struct {
	ID            string    `json:"id"`
	ActionID      string    `json:"action_id"`
	Title         string    `json:"title"`
	Type          string    `json:"type"`
	Kind          string    `json:"kind" doc:"resolved, cancelled, expired, clarification or comment (the last two leave the action pending)"`
	Outcome       string    `json:"outcome,omitempty"`
	At            time.Time `json:"at"`
	OriginalRun   string    `json:"original_run,omitempty" doc:"The run that asked"`
	RequesterRole string    `json:"requester_role,omitempty"`
	RoutedFrom    string    `json:"routed_from,omitempty"`
	RouteReason   string    `json:"route_reason,omitempty" doc:"Why it reached you instead of the run that asked: requester_ended, run_ended, hold_expired, operator"`
}

// Inbox is what a run has waiting: messages (addressed to it, its role, or control) and human-action outcomes.
type Inbox struct {
	Messages []*Message    `json:"messages"`
	Human    []HumanNotice `json:"human_responses"`
	// More is set by FetchPage when items beyond the page may be waiting.
	More bool `json:"-"`
}

// FetchCap is the most waiting items of each kind one fetch reads.
const FetchCap = 100

// Fetch returns a run's waiting items and marks the stored ones available (delivered by fetching).
func (svc *Service) Fetch(ctx context.Context, rc Recipient) (*Inbox, error) {
	return svc.FetchPage(ctx, rc, FetchCap)
}

// FetchPage is Fetch limited to the first limit messages and the first limit human responses (oldest first). Only the
// items it returns are marked delivered: the rest stay stored (and pending), so the notifier still notices them. More
// says items beyond the page may be waiting.
func (svc *Service) FetchPage(ctx context.Context, rc Recipient, limit int) (*Inbox, error) {
	limit = min(max(limit, 1), FetchCap)
	if svc.fetched != nil && rc.RunID != "" {
		svc.fetched(rc.RunID)
	}
	out := &Inbox{Messages: []*Message{}, Human: []HumanNotice{}}
	err := svc.s.W().TxNamed(ctx, "messages.fetch", func(tx *store.Tx) error {
		rows, err := tx.Q.ListMessagesFor(ctx, rc.listParams(svc.now(), FetchCap))
		if err != nil {
			return err
		}
		out.More = len(rows) >= FetchCap
		var stored []string
		for _, r := range rows {
			if sentBy(r, rc.RunID) {
				continue // a run never receives its own messages (role or control broadcast)
			}
			if len(out.Messages) >= limit {
				out.More = true
				break
			}
			if r.State == Stored {
				stored = append(stored, r.ID)
				r.State = Available
			}
			out.Messages = append(out.Messages, fromRow(r))
		}
		if len(stored) > 0 {
			if _, err := tx.Q.MarkMessagesAvailable(ctx, db.MarkMessagesAvailableParams{Now: sql.NullInt64{Int64: tx.NowMicros(), Valid: true}, Via: "mcp_fetch", Ids: stored}); err != nil {
				return err
			}
			for _, id := range stored {
				if err := svc.changes.Record(ctx, tx, rc.SpaceID, "message", id, "updated", 0); err != nil {
					return err
				}
			}
		}
		ns, err := tx.Q.ListHumanNotificationsFor(ctx, db.ListHumanNotificationsForParams{SpaceID: rc.SpaceID, RunID: rc.RunID, IsControl: b2i(rc.Control), Lim: FetchCap})
		if err != nil {
			return err
		}
		out.More = out.More || len(ns) >= FetchCap || len(ns) > limit
		var pending []string
		for _, n := range ns[:min(len(ns), limit)] {
			h := HumanNotice{ID: n.ID, ActionID: n.ActionID, Title: n.Title, Type: n.Type, Kind: n.Kind, Outcome: n.Outcome, At: time.UnixMicro(n.CreatedAt).UTC()}
			if n.RouteReason != "" {
				h.OriginalRun, h.RequesterRole, h.RoutedFrom, h.RouteReason = n.OriginalRun, n.RequesterRole, n.RoutedFrom, n.RouteReason
			}
			out.Human = append(out.Human, h)
			pending = append(pending, n.ID)
		}
		if len(pending) > 0 {
			if _, err := tx.Q.MarkNotificationsDelivered(ctx, db.MarkNotificationsDeliveredParams{Now: sql.NullInt64{Int64: tx.NowMicros(), Valid: true}, Ids: pending}); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		_, err = svc.withAttachments(ctx, out.Messages...)
	}
	return out, err
}

func b2i(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// AckRun acknowledges a message or a human-action notice for a run. Only a recipient may acknowledge.
func (svc *Service) AckRun(ctx context.Context, actor audit.Actor, rc Recipient, id string) error {
	return svc.s.W().TxNamed(ctx, "messages.ack", func(tx *store.Tx) error {
		now := sql.NullInt64{Int64: tx.NowMicros(), Valid: true}
		if strings.HasPrefix(id, "hnt_") {
			n, err := tx.Q.AckNotification(ctx, db.AckNotificationParams{Now: now, ID: id, SpaceID: rc.SpaceID, RunID: rc.RunID, IsControl: b2i(rc.Control)})
			if err != nil {
				return err
			}
			if n == 0 {
				return apperr.New(apperr.CodeNotFound, "no pending human response %q for this run", id)
			}
			return nil
		}
		m, err := tx.Q.GetMessage(ctx, id)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && m.SpaceID != rc.SpaceID) {
			return errNotFound
		} else if err != nil {
			return err
		}
		if !addressedTo(m, rc) {
			return apperr.New(apperr.CodeForbidden, "only a recipient may acknowledge a message")
		}
		return svc.ack(ctx, tx, actor, m, rc.RunID, now)
	})
}

// listParams selects the due messages addressed to the recipient (at most lim).
func (rc Recipient) listParams(now time.Time, lim int64) db.ListMessagesForParams {
	return db.ListMessagesForParams{SpaceID: rc.SpaceID, Now: micros(now), RunID: rc.RunID, Role: rc.Role, IsControl: b2i(rc.Control),
		InstanceID: rc.InstanceID, Lim: lim}
}

// addressedTo reports whether a run is a recipient of a message.
func addressedTo(m db.Message, rc Recipient) bool {
	switch m.ToKind {
	case ToInstance:
		return rc.InstanceID != "" && m.ToID == rc.InstanceID
	case "run":
		return m.ToID == rc.RunID
	case "role":
		return m.ToID == rc.Role
	case "control":
		return rc.Control
	}
	return false
}

// Waiting reports whether something waits for a run that it has not been shown yet: a stored message to it (not sent
// by it) or a human response that wakes it and needs a notice (the predicate notify uses: pending and due, or fetched
// before the run started and never acknowledged). since is the run's start; zero leaves the inherit case out. Control
// idle stop leaves such a run running (ADR-0056).
func (svc *Service) Waiting(ctx context.Context, rc Recipient, since time.Time) (bool, error) {
	spaceID, runID, control := rc.SpaceID, rc.RunID, rc.Control
	q := svc.s.R()
	msgs, err := q.ListMessagesFor(ctx, rc.listParams(svc.now(), 100))
	if err != nil {
		return false, err
	}
	for _, m := range msgs {
		if m.State == Stored && !sentBy(m, runID) {
			return true, nil
		}
	}
	ns, err := q.ListHumanNotificationsFor(ctx, db.ListHumanNotificationsForParams{SpaceID: spaceID, RunID: runID, IsControl: b2i(control), Lim: 100})
	if err != nil {
		return false, err
	}
	for _, x := range ns {
		if humanNoticeable(x, svc.now(), since.UnixMicro()) {
			return true, nil
		}
	}
	return false, nil
}

// Unacknowledged returns, oldest first, when each message waiting for a run's acknowledgement started waiting: due
// messages to it (not sent by it) that are stored or available, from the time they became available, or from when they
// were created (or became due) if they never were. At most 100 are read. The control watchdog uses it (ADR-0099).
func (svc *Service) Unacknowledged(ctx context.Context, rc Recipient) ([]time.Time, error) {
	runID := rc.RunID
	msgs, err := svc.s.R().ListMessagesFor(ctx, rc.listParams(svc.now(), 100))
	if err != nil {
		return nil, err
	}
	var out []time.Time
	for _, m := range msgs {
		if sentBy(m, runID) {
			continue
		}
		since := m.CreatedAt
		switch {
		case m.AvailableAt.Valid:
			since = m.AvailableAt.Int64
		case m.DeliverAt.Valid && m.DeliverAt.Int64 > since:
			since = m.DeliverAt.Int64
		}
		out = append(out, time.UnixMicro(since))
	}
	return out, nil
}

// FromRunToControl returns when a run last sent control a message (to control, or to a control run of the space, as a
// reply does; zero: never) and whether one of them is still open: control has not acknowledged it, or it is a request
// control has not resolved. The worker
// hand-back watchdog reads it (ADR-0099): a worker with an open message to control is waiting for control.
func (svc *Service) FromRunToControl(ctx context.Context, spaceID, runID string) (time.Time, bool, error) {
	r, err := svc.s.R().RunMessagesToControl(ctx, db.RunMessagesToControlParams{SpaceID: spaceID, RunID: runID})
	if err != nil {
		return time.Time{}, false, err
	}
	var latest time.Time
	if r.Latest > 0 {
		latest = time.UnixMicro(r.Latest)
	}
	return latest, r.Open > 0, nil
}

// sentBy reports whether a run sent a message (a run never receives its own role or control broadcasts). A scheduled
// message is the exception: it is a reminder its sender set for itself (ADR-0065).
func sentBy(m db.Message, runID string) bool {
	return m.FromKind == "run" && m.FromID == runID && !m.DeliverAt.Valid
}

func (svc *Service) ack(ctx context.Context, tx *store.Tx, actor audit.Actor, m db.Message, by string, now sql.NullInt64) error {
	n, err := tx.Q.AckMessage(ctx, db.AckMessageParams{Now: now, By: by, ID: m.ID})
	if err != nil {
		return err
	}
	if n == 0 {
		return apperr.New(apperr.CodeConflict, "the message is already %s", m.State)
	}
	if err := svc.changes.Record(ctx, tx, m.SpaceID, "message", m.ID, "updated", m.Version+1); err != nil {
		return err
	}
	_, err = svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: "message.acknowledged", Target: audit.Target{Type: "message", ID: m.ID},
		Details: map[string]any{"space_id": m.SpaceID}})
	return err
}

// checkVersion refuses a change based on a stale version (If-Match). A version of zero means the caller sent none.
func checkVersion(m db.Message, version int64) error {
	if version > 0 && m.Version != version {
		return apperr.New(apperr.CodePrecondition, "the message changed since version %d (now %d)", version, m.Version)
	}
	return nil
}

// AckOperator acknowledges a message addressed to operators (an explicit action in the UI or API).
func (svc *Service) AckOperator(ctx context.Context, actor audit.Actor, spaceID, id string, version int64) (*Message, error) {
	err := svc.s.W().TxNamed(ctx, "messages.ack_operator", func(tx *store.Tx) error {
		m, err := tx.Q.GetMessage(ctx, id)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && m.SpaceID != spaceID) {
			return errNotFound
		} else if err != nil {
			return err
		}
		if m.ToKind != "operators" {
			return apperr.New(apperr.CodeForbidden, "operators acknowledge only messages addressed to operators")
		}
		if err := checkVersion(m, version); err != nil {
			return err
		}
		return svc.ack(ctx, tx, actor, m, actor.ID, sql.NullInt64{Int64: tx.NowMicros(), Valid: true})
	})
	if err != nil {
		return nil, err
	}
	return svc.Get(ctx, spaceID, id)
}

// Resolve closes a message (typically a request) with a resolution.
func (svc *Service) Resolve(ctx context.Context, actor audit.Actor, spaceID, id, resolution string, version int64) (*Message, error) {
	if len(resolution) > 2000 {
		return nil, apperr.New(apperr.CodeInvalid, "resolution: at most 2000 characters")
	}
	err := svc.s.W().TxNamed(ctx, "messages.resolve", func(tx *store.Tx) error {
		m, err := tx.Q.GetMessage(ctx, id)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && m.SpaceID != spaceID) {
			return errNotFound
		} else if err != nil {
			return err
		}
		if err := checkVersion(m, version); err != nil {
			return err
		}
		n, err := tx.Q.ResolveMessage(ctx, db.ResolveMessageParams{Now: sql.NullInt64{Int64: tx.NowMicros(), Valid: true}, Resolution: resolution, ID: id})
		if err != nil {
			return err
		}
		if n == 0 {
			return apperr.New(apperr.CodeConflict, "the message is already resolved")
		}
		if err := svc.changes.Record(ctx, tx, spaceID, "message", id, "updated", m.Version+1); err != nil {
			return err
		}
		_, err = svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: "message.resolved", Target: audit.Target{Type: "message", ID: id},
			Details: map[string]any{"space_id": spaceID}})
		return err
	})
	if err != nil {
		return nil, err
	}
	return svc.Get(ctx, spaceID, id)
}

// SystemFrom is the sender of SpaceMan's own notifications to control.
var SystemFrom = From{Kind: "system", Label: "SpaceMan"}

// NotifyControlTx sends control a system notification inside the caller's transaction, so it is written exactly when
// the change it reports commits (ADR-0079 decision 11: on a state change, never per report). The dedup key makes it
// at most one per key; it returns false when a message with the key already exists.
func (svc *Service) NotifyControlTx(ctx context.Context, tx *store.Tx, spaceID, dedup, subject, body string) (bool, error) {
	return svc.notifyTx(ctx, tx, "control", spaceID, dedup, subject, body)
}

// NotifyOperatorsTx is NotifyControlTx to the space's operators, for what control can't be told: about its own run
// (ADR-0128). Both share the dedup keys.
func (svc *Service) NotifyOperatorsTx(ctx context.Context, tx *store.Tx, spaceID, dedup, subject, body string) (bool, error) {
	return svc.notifyTx(ctx, tx, "operators", spaceID, dedup, subject, body)
}

func (svc *Service) notifyTx(ctx context.Context, tx *store.Tx, to, spaceID, dedup, subject, body string) (bool, error) {
	sent, err := svc.ControlNotifiedTx(ctx, tx, spaceID, dedup)
	if err != nil || sent {
		return false, err
	}
	id := ids.New(ids.Message)
	if err := tx.Q.InsertMessage(ctx, db.InsertMessageParams{ID: id, SpaceID: spaceID, FromKind: SystemFrom.Kind, FromID: SystemFrom.ID,
		FromLabel: SystemFrom.Label, ToKind: to, Kind: "notification", Subject: subject, Body: body, DedupKey: dedup,
		CreatedAt: tx.NowMicros()}); err != nil {
		return false, err
	}
	if err := svc.changes.Record(ctx, tx, spaceID, "message", id, "created", 1); err != nil {
		return false, err
	}
	if _, err := svc.audit.Append(ctx, tx, audit.Event{Actor: audit.System, Action: "message.sent", Target: audit.Target{Type: "message", ID: id},
		Details: map[string]any{"space_id": spaceID, "to": to, "kind": "notification"}}); err != nil {
		return false, err
	}
	if svc.Kick != nil {
		tx.AfterCommit(svc.Kick)
	}
	return true, nil
}

// ControlNotified is ControlNotifiedTx from a read, for a caller that checks before it works out the message.
func (svc *Service) ControlNotified(ctx context.Context, spaceID, dedup string) (bool, error) {
	_, err := svc.s.R().GetMessageByDedup(ctx, db.GetMessageByDedupParams{SpaceID: spaceID, FromKind: SystemFrom.Kind, FromID: SystemFrom.ID, DedupKey: dedup})
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// ControlNotifiedTx reports whether SpaceMan already sent control the notification with this dedup key.
func (svc *Service) ControlNotifiedTx(ctx context.Context, tx *store.Tx, spaceID, dedup string) (bool, error) {
	_, err := tx.Q.GetMessageByDedup(ctx, db.GetMessageByDedupParams{SpaceID: spaceID, FromKind: SystemFrom.Kind, FromID: SystemFrom.ID, DedupKey: dedup})
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// OperatorQuery selects operator-addressed messages across a set of spaces (the caller's readable ones).
type OperatorQuery struct {
	Spaces []string
	// All includes acknowledged and resolved messages; otherwise only open ones (stored, available).
	All  bool
	Kind string
	// AfterCreated and AfterID are the position after which the page starts (the zero value: the newest).
	AfterCreated int64
	AfterID      string
	Limit        int
}

// ListOperator returns one page of messages to operators, newest first, ordered by (created_at, id) so a page never
// repeats or skips a message. It returns at most Limit+1 rows' worth of lookahead: the second result reports a next page.
func (svc *Service) ListOperator(ctx context.Context, q OperatorQuery) ([]*Message, bool, error) {
	limit := min(max(q.Limit, 1), 200)
	if len(q.Spaces) == 0 {
		return []*Message{}, false, nil
	}
	after := q.AfterCreated
	if after == 0 {
		after = 1<<63 - 1
	}
	var onlyOpen int64 = 1
	if q.All {
		onlyOpen = 0
	}
	rows, err := svc.s.R().ListOperatorMessages(ctx, db.ListOperatorMessagesParams{Spaces: spaceList(q.Spaces), OnlyOpen: onlyOpen, Kind: q.Kind,
		AfterCreated: after, AfterID: q.AfterID, Lim: int64(limit) + 1})
	if err != nil {
		return nil, false, err
	}
	more := len(rows) > limit
	if more {
		rows = rows[:limit]
	}
	out := make([]*Message, 0, len(rows))
	for _, r := range rows {
		out = append(out, fromRow(r))
	}
	if _, err := svc.withAttachments(ctx, out...); err != nil {
		return nil, false, err
	}
	return out, more, nil
}

// OperatorUnread counts the open messages to operators (stored, available) in the given spaces.
func (svc *Service) OperatorUnread(ctx context.Context, spaces []string) (int64, error) {
	if len(spaces) == 0 {
		return 0, nil
	}
	return svc.s.R().CountOperatorMessagesIn(ctx, spaceList(spaces))
}

// spaceList is the JSON array the operator queries take their space IDs as.
func spaceList(ids []string) string {
	b, _ := json.Marshal(ids)
	return string(b)
}

// SystemMessage is a message SpaceMan writes itself (ADR-0123 §6.3): from the system, never from an agent.
type SystemMessage struct {
	// From is the sender (Kind "system"; ID and Label name the part of SpaceMan that wrote it).
	From From
	// ToKind is control, operators, run or instance; ToID the run or instance ID.
	ToKind, ToID  string
	Subject, Body string
	// DedupKey makes it at most one per key and sender: a repeat returns the first message's ID.
	DedupKey string
}

// SendSystemTx writes a system message inside the caller's transaction, so it exists exactly when the change it reports
// commits, and wakes the notifier after the commit. A message with the same sender and dedup key is returned instead
// of a new one (created=false).
func (svc *Service) SendSystemTx(ctx context.Context, tx *store.Tx, spaceID string, m SystemMessage) (id string, created bool, err error) {
	if m.From.Kind != "system" {
		return "", false, errors.New("messages: a system message comes from the system")
	}
	switch m.ToKind {
	case "control", "operators":
		m.ToID = ""
	case "run", ToInstance:
		if m.ToID == "" {
			return "", false, errors.New("messages: a message to a run or an instance names it")
		}
	default:
		return "", false, errors.New("messages: unknown recipient kind " + m.ToKind)
	}
	if m.DedupKey != "" {
		ex, err := tx.Q.GetMessageByDedup(ctx, db.GetMessageByDedupParams{SpaceID: spaceID, FromKind: m.From.Kind, FromID: m.From.ID, DedupKey: m.DedupKey})
		if err == nil {
			return ex.ID, false, nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return "", false, err
		}
	}
	id = ids.New(ids.Message)
	if err := tx.Q.InsertMessage(ctx, db.InsertMessageParams{ID: id, SpaceID: spaceID, FromKind: m.From.Kind, FromID: m.From.ID, FromLabel: m.From.Label,
		ToKind: m.ToKind, ToID: m.ToID, Kind: "notification", Subject: m.Subject, Body: m.Body, DedupKey: m.DedupKey, CreatedAt: tx.NowMicros()}); err != nil {
		return "", false, err
	}
	if err := svc.changes.Record(ctx, tx, spaceID, "message", id, "created", 1); err != nil {
		return "", false, err
	}
	to := m.ToKind
	if m.ToID != "" {
		to += ":" + m.ToID
	}
	if _, err := svc.audit.Append(ctx, tx, audit.Event{Actor: audit.Actor{Type: audit.ActorSystem, ID: m.From.ID}, Action: "message.sent",
		Target: audit.Target{Type: "message", ID: id}, Details: map[string]any{"space_id": spaceID, "to": to, "kind": "notification"}}); err != nil {
		return "", false, err
	}
	if svc.Kick != nil {
		tx.AfterCommit(svc.Kick)
	}
	return id, true, nil
}

// RouteInstanceToControlTx moves the messages to an agent instance that no run of it acknowledged to control, inside the
// caller's transaction: the instance ended for good (ADR-0123 §9.3), so no run of it will read them. Each starts over
// as stored for control, with RoutedFrom instance:<id> and the reason. It returns how many moved.
func (svc *Service) RouteInstanceToControlTx(ctx context.Context, tx *store.Tx, spaceID, instanceID, reason string) (int, error) {
	rows, err := tx.Q.ListUnreadInstanceMessages(ctx, db.ListUnreadInstanceMessagesParams{SpaceID: spaceID, ToID: instanceID})
	if err != nil || len(rows) == 0 {
		return 0, err
	}
	moved := 0
	for _, m := range rows {
		n, err := tx.Q.RouteMessageToControl(ctx, db.RouteMessageToControlParams{RoutedFrom: ToInstance + ":" + instanceID, RouteReason: reason, ID: m.ID,
			Version: m.Version})
		if err != nil {
			return moved, err
		}
		if n == 0 {
			continue
		}
		moved++
		if err := svc.changes.Record(ctx, tx, spaceID, "message", m.ID, "updated", m.Version+1); err != nil {
			return moved, err
		}
		if _, err := svc.audit.Append(ctx, tx, audit.Event{Actor: audit.System, Action: "message.routed", Target: audit.Target{Type: "message", ID: m.ID},
			Details: map[string]any{"space_id": spaceID, "from": ToInstance + ":" + instanceID, "to": "control", "reason": reason}}); err != nil {
			return moved, err
		}
	}
	if moved > 0 && svc.Kick != nil {
		tx.AfterCommit(svc.Kick)
	}
	return moved, nil
}
