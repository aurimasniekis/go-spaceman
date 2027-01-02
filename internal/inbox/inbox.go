// Package inbox is each space's inbox (SM-INBOX-*): incoming operator requests, events, worker messages and other
// inputs that control interprets. An item is not a task. Bodies are Markdown or JSON and untrusted; trusted metadata is
// set only by the authenticated source (an operator session, a subscription, a run credential), never read from the
// body (SM-INBOX-004). Duplicate deliveries with the same source dedup key never create a second item.
package inbox

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/attachments"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/changefeed"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/outbox"
	"github.com/aurimasniekis/go-spaceman/internal/requesterfiles"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// Content types.
const (
	Markdown = "text/markdown"
	JSON     = "application/json"
)

// Statuses.
const (
	StatusNew        = "new"
	StatusInProgress = "in_progress"
	StatusDeferred   = "deferred"
	StatusRejected   = "rejected"
	StatusDone       = "done"
)

// SourceHumanResponse is the source kind of an item that reports a final response to a human action, created when the
// action type's human policy says so (response_inbox, ADR-0049). Its body is metadata only: the response itself stays
// on the action, readable by the runs it concerns (SM-HUM-009).
const SourceHumanResponse = "human_response"

// OwnerKind is the attachment owner kind of inbox items.
const OwnerKind = "inbox_item"

// Limits.
const (
	MaxBody        = 200_000
	MaxTitle       = 200
	MaxAttachments = 20
	MaxDedupKey    = 256 // bytes, for dedup and correlation keys
)

// LongBodyHint ends the refusal of a body that is longer than MaxBody.
const LongBodyHint = "put a long text in a file, upload it as an attachment and name its ID in attachment_ids"

var (
	sourceKinds = map[string]bool{"operator": true, "worker": true, "human_response": true, "dreamer": true, "kb": true, "cross_space": true, "event": true, "webhook": true, "schedule": true}
	urgencies   = map[string]bool{"low": true, "normal": true, "high": true, "urgent": true}
	statuses    = map[string]bool{StatusNew: true, StatusInProgress: true, StatusDeferred: true, StatusRejected: true, StatusDone: true}
)

// Item is one inbox item.
type Item struct {
	ID            string         `json:"id"`
	SpaceID       string         `json:"space_id"`
	SourceKind    string         `json:"source_kind" enum:"operator,worker,human_response,dreamer,kb,cross_space,event,webhook,schedule"`
	SourceID      string         `json:"source_id,omitempty" doc:"The authenticated source: a user, run, subscription or space ID"`
	SourceLabel   string         `json:"source_label,omitempty"`
	SourceTokenID string         `json:"source_token_id,omitempty" doc:"The API token an operator item was filed with (ADR-0117)"`
	Title         string         `json:"title"`
	ContentType   string         `json:"content_type" enum:"text/markdown,application/json"`
	Body          string         `json:"body" doc:"Untrusted content: Markdown (with spaceman://attachment/<id> references) or JSON"`
	PayloadRef    string         `json:"payload_ref,omitempty" doc:"A retained reference to a large payload"`
	CorrelationID string         `json:"correlation_id,omitempty"`
	DedupKey      string         `json:"dedup_key,omitempty"`
	Trusted       map[string]any `json:"trusted" doc:"Metadata set by the authenticated source, never taken from the body"`
	Subscription  string         `json:"subscription_id,omitempty"`
	Urgency       string         `json:"urgency" enum:"low,normal,high,urgent"`
	Status        string         `json:"status" enum:"new,in_progress,deferred,rejected,done"`
	StatusReason  string         `json:"status_reason,omitempty"`
	DeferUntil    *time.Time     `json:"defer_until,omitempty"`
	LinkedKind    string         `json:"linked_kind,omitempty" doc:"Existing work this item was associated with (task, human_action, …)"`
	LinkedID      string         `json:"linked_id,omitempty"`
	// NoticeDeferred: control has not been told about the item yet because its subscription defers notices while the
	// space is paused; it is told when the space resumes (SM-EVT-014, ADR-0049).
	NoticeDeferred bool `json:"notice_deferred" doc:"Control is told about this item when the paused space resumes (its subscription's while_paused policy is defer)"`
	// AutomationDepth is how many SpaceMan event ingestions led to the item (ADR-0049).
	AutomationDepth int64     `json:"automation_depth" doc:"Automation depth: how many SpaceMan event ingestions led to this item (0: not from an event). Bounded by the limit event_depth (SM-EVT-016)."`
	ReceivedAt      time.Time `json:"received_at"`
	UpdatedAt       time.Time `json:"updated_at"`
	CreatedBy       string    `json:"created_by"`
	Version         int64     `json:"version"`
	// Attachments is filled by Get (not by List).
	Attachments []*attachments.Attachment `json:"attachments,omitempty"`
	// RequesterFiles and RequesterFilesTakenBack are about the linked task (ADR-0132). Every answer with one item holds both,
	// also empty; List leaves them nil, which omitzero leaves out.
	RequesterFiles          []*requesterfiles.File      `json:"requester_files,omitzero" doc:"Files an agent handed to the requester, for the task this item is linked to now. Not the files the item was created with (attachments). Always present on one item, also empty; not in the list"`
	RequesterFilesTakenBack []*requesterfiles.TakenBack `json:"requester_files_taken_back,omitzero" doc:"Files taken back from the requester, for the task this item is linked to now. A file handed over again leaves this list. Always present on one item, also empty; not in the list"`
}

// CreateInput is a new inbox item. Source fields come from the caller's authenticated identity, never from users' input.
type CreateInput struct {
	SourceKind, SourceID, SourceLabel string
	// SourceTokenID is the API token an operator filed the item with ("" for a session): own-item reads tell two
	// tokens of one user apart by it (ADR-0117).
	SourceTokenID                   string
	Title, ContentType, Body        string
	PayloadRef, CorrelationID       string
	DedupKey, Subscription, Urgency string
	Trusted                         map[string]any
	AttachmentIDs                   []string
	// CausationID is what caused the item (the inbound Pulse event ID); it is published as the item event's causation.
	CausationID string
	// AutomationDepth is the item's automation depth (ADR-0049): the inbound event's spaceman-depth plus one for an event, else 0.
	AutomationDepth int64
	// DeferNoticeWhilePaused holds back control's notification while the space is paused (decided in the creating
	// transaction, against the space's state at that moment); it is sent when the space resumes (SM-EVT-014).
	DeferNoticeWhilePaused bool
	// Check, when set, runs in the creating transaction once the item is new, before its attachments are referenced (so it
	// may record one of them); its error rolls the item back. It does not run for a duplicate.
	Check func(ctx context.Context, tx *store.Tx) error
	// Then, when set, runs at the end of the creating transaction of a new item, for what must commit together with it.
	// Its error undoes the item.
	Then func(ctx context.Context, tx *store.Tx, itemID string) error
}

// Service manages inboxes.
type Service struct {
	s       *store.Store
	audit   *audit.Writer
	changes *changefeed.Recorder
	att     *attachments.Service
	// OnCreated is called after a commit that added a new item (not a duplicate), e.g. to wake control.
	OnCreated func(it *Item)
	// Outbox records item events for publication to Pulse (SM-OBS-004). Nil: nothing is published.
	Outbox *outbox.Outbox
}

// New returns the service.
func New(s *store.Store, aw *audit.Writer, ch *changefeed.Recorder, att *attachments.Service) *Service {
	return &Service{s: s, audit: aw, changes: ch, att: att}
}

var errNotFound = apperr.New(apperr.CodeNotFound, "inbox item not found")

func (in *CreateInput) normalize() error {
	v := &apperr.Validation{}
	if !sourceKinds[in.SourceKind] {
		v.Add("source_kind", "unknown source kind")
	}
	if in.ContentType == "" {
		in.ContentType = Markdown
	}
	switch in.ContentType {
	case Markdown:
	case JSON:
		if !json.Valid([]byte(in.Body)) {
			v.Add("body", "must be valid JSON for application/json")
		}
	default:
		v.Add("content_type", "must be text/markdown or application/json")
	}
	if len(in.Body) > MaxBody {
		v.Add("body", "must be at most 200000 bytes: "+LongBodyHint)
	}
	if !utf8.ValidString(in.Body) {
		v.Add("body", "must be UTF-8")
	}
	in.Title = strings.TrimSpace(in.Title)
	if in.Title == "" {
		in.Title = derivedTitle(in.Body, in.ContentType)
	}
	if utf8.RuneCountInString(in.Title) > MaxTitle {
		in.Title = string([]rune(in.Title)[:MaxTitle])
	}
	if in.Title == "" {
		v.Add("title", "is required when the body is empty")
	}
	if in.Urgency == "" {
		in.Urgency = "normal"
	}
	if !urgencies[in.Urgency] {
		v.Add("urgency", "must be low, normal, high or urgent")
	}
	if len(in.AttachmentIDs) > MaxAttachments {
		v.Add("attachment_ids", "at most 20 attachments")
	}
	if len(in.DedupKey) > MaxDedupKey || len(in.CorrelationID) > MaxDedupKey {
		v.Add("dedup_key", "dedup and correlation keys are at most 256 bytes")
	}
	if in.Trusted == nil {
		in.Trusted = map[string]any{}
	}
	if in.AutomationDepth < 0 {
		v.Add("depth", "must not be negative")
	}
	return v.Err()
}

// derivedTitle uses the first non-empty line of a Markdown body (without heading markers), shortened.
func derivedTitle(body, contentType string) string {
	if contentType == JSON {
		return "JSON message"
	}
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(line), "#>*-+ "))
		if line != "" {
			if r := []rune(line); len(r) > 120 {
				return string(r[:119]) + "…"
			}
			return line
		}
	}
	return ""
}

// Create adds an item to a space's inbox. When the source's dedup key was already used, the existing item is returned
// with created=false and nothing changes (duplicate deliveries are harmless).
func (svc *Service) Create(ctx context.Context, actor audit.Actor, spaceID string, in CreateInput) (*Item, bool, error) {
	if err := in.normalize(); err != nil {
		return nil, false, err
	}
	var id string
	created := false
	err := svc.s.W().TxNamed(ctx, "inbox.create", func(tx *store.Tx) error {
		var err error
		id, created, err = svc.create(ctx, tx, actor, spaceID, in)
		return err
	})
	if err != nil {
		return nil, false, err
	}
	it, err := svc.Get(ctx, spaceID, id)
	if err == nil && created && svc.OnCreated != nil {
		svc.OnCreated(it)
	}
	return it, created, err
}

// CreateTx adds an item inside the caller's transaction (another service's change that must land together with the
// item, such as a cross-space request). OnCreated runs after the commit.
func (svc *Service) CreateTx(ctx context.Context, tx *store.Tx, actor audit.Actor, spaceID string, in CreateInput) (string, bool, error) {
	if err := in.normalize(); err != nil {
		return "", false, err
	}
	id, created, err := svc.create(ctx, tx, actor, spaceID, in)
	if err == nil && created && svc.OnCreated != nil {
		base := context.WithoutCancel(ctx)
		tx.AfterCommit(func() {
			if it, err := svc.Get(base, spaceID, id); err == nil {
				svc.OnCreated(it)
			}
		})
	}
	return id, created, err
}

func (svc *Service) create(ctx context.Context, tx *store.Tx, actor audit.Actor, spaceID string, in CreateInput) (string, bool, error) {
	trusted, err := json.Marshal(in.Trusted)
	if err != nil {
		return "", false, err
	}
	id := ids.New(ids.InboxItem)
	sp, err := tx.Q.GetSpace(ctx, spaceID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, apperr.New(apperr.CodeNotFound, "space not found")
	} else if err != nil {
		return "", false, err
	}
	if sp.State == "archived" {
		return "", false, apperr.New(apperr.CodePrecondition, "the space is archived")
	}
	deferred := in.DeferNoticeWhilePaused && sp.State == "paused"
	n, err := tx.Q.InsertInboxItem(ctx, db.InsertInboxItemParams{ID: id, SpaceID: spaceID, SourceKind: in.SourceKind, SourceID: in.SourceID,
		SourceLabel: in.SourceLabel, Title: in.Title, ContentType: in.ContentType, Body: in.Body, PayloadRef: in.PayloadRef,
		CorrelationID: in.CorrelationID, DedupKey: in.DedupKey, TrustedJson: string(trusted), SubscriptionID: in.Subscription,
		Urgency: in.Urgency, ReceivedAt: tx.NowMicros(), CreatedBy: actor.ID, UpdatedAt: tx.NowMicros(), NoticeDeferred: b2i(deferred), Depth: in.AutomationDepth,
		SourceTokenID: in.SourceTokenID})
	if err != nil {
		return "", false, err
	}
	if n == 0 {
		existing, err := tx.Q.GetInboxItemByDedup(ctx, db.GetInboxItemByDedupParams{SpaceID: spaceID, SourceKind: in.SourceKind, DedupKey: in.DedupKey})
		if err != nil {
			return "", false, err
		}
		return existing.ID, false, nil
	}
	if in.Check != nil {
		if err := in.Check(ctx, tx); err != nil {
			return "", false, err
		}
	}
	if err := attachments.Reference(ctx, tx, spaceID, OwnerKind, id, in.AttachmentIDs); err != nil {
		return "", false, err
	}
	if err := svc.changes.Record(ctx, tx, spaceID, "inbox_item", id, "created", 1); err != nil {
		return "", false, err
	}
	corr := outbox.CleanID(in.CorrelationID)
	if corr == "" {
		corr = id
	}
	if _, err := svc.Outbox.Enqueue(ctx, tx, outbox.Event{Payload: outbox.InboxItemCreated{SpaceID: spaceID, ItemID: id, SourceKind: in.SourceKind,
		SourceID: outbox.CleanID(in.SourceID), SubscriptionID: outbox.CleanID(in.Subscription), Urgency: in.Urgency}, Correlation: corr,
		Causation: in.CausationID, Depth: in.AutomationDepth}); err != nil {
		return "", false, err
	}
	// Event ingestion (the system actor) is recorded per delivery instead; people, tokens and agents are audited.
	if actor.Type != audit.ActorSystem {
		_, err = svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: "inbox.item_created", Target: audit.Target{Type: "inbox_item", ID: id},
			Details: map[string]any{"space_id": spaceID, "source_kind": in.SourceKind, "content_type": in.ContentType, "attachments": len(in.AttachmentIDs)}})
	}
	if err == nil && in.Then != nil {
		err = in.Then(ctx, tx, id)
	}
	return id, true, err
}

func fromRow(r db.InboxItem) *Item {
	it := &Item{ID: r.ID, SpaceID: r.SpaceID, SourceKind: r.SourceKind, SourceID: r.SourceID, SourceLabel: r.SourceLabel, SourceTokenID: r.SourceTokenID, Title: r.Title,
		ContentType: r.ContentType, Body: r.Body, PayloadRef: r.PayloadRef, CorrelationID: r.CorrelationID, DedupKey: r.DedupKey,
		Subscription: r.SubscriptionID, Urgency: r.Urgency, Status: r.Status, StatusReason: r.StatusReason, LinkedKind: r.LinkedKind,
		LinkedID: r.LinkedID, ReceivedAt: time.UnixMicro(r.ReceivedAt).UTC(), UpdatedAt: time.UnixMicro(r.UpdatedAt).UTC(), CreatedBy: r.CreatedBy,
		Version: r.Version, Trusted: map[string]any{}, NoticeDeferred: r.NoticeDeferred == 1, AutomationDepth: r.Depth}
	_ = json.Unmarshal([]byte(r.TrustedJson), &it.Trusted)
	if r.DeferUntil.Valid {
		t := time.UnixMicro(r.DeferUntil.Int64).UTC()
		it.DeferUntil = &t
	}
	return it
}

// Filer names who filed items for own-item reads (ADR-0117): one user through one API token. Only operator items
// whose source is the user and whose source token is the token are theirs; the token ID is never empty.
type Filer struct {
	UserID, TokenID string
}

func (f Filer) valid() bool { return f.UserID != "" && f.TokenID != "" }

// filed reports whether row r was filed by f.
func (f Filer) filed(r db.InboxItem) bool {
	return f.valid() && r.SourceKind == "operator" && r.SourceID == f.UserID && r.SourceTokenID == f.TokenID
}

// Get returns an item of a space with its attachments.
func (svc *Service) Get(ctx context.Context, spaceID, id string) (*Item, error) {
	return svc.get(ctx, spaceID, id, nil)
}

// GetFiled returns an item of a space only when f filed it (ADR-0117); any other item is not found, exactly like a
// missing one.
func (svc *Service) GetFiled(ctx context.Context, spaceID, id string, f Filer) (*Item, error) {
	return svc.get(ctx, spaceID, id, &f)
}

func (svc *Service) get(ctx context.Context, spaceID, id string, f *Filer) (*Item, error) {
	r, err := svc.s.R().GetInboxItem(ctx, id)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (r.SpaceID != spaceID || f != nil && !f.filed(r))) {
		return nil, errNotFound
	} else if err != nil {
		return nil, err
	}
	it := fromRow(r)
	if it.Attachments, err = svc.att.ListByOwner(ctx, OwnerKind, id); err != nil {
		return nil, err
	}
	it.RequesterFiles, it.RequesterFilesTakenBack = []*requesterfiles.File{}, []*requesterfiles.TakenBack{}
	if it.LinkedKind == "task" {
		files, takenBack, err := requesterfiles.ByTask(ctx, svc.s.R(), spaceID, it.LinkedID)
		if err != nil {
			return nil, err
		}
		it.RequesterFiles, it.RequesterFilesTakenBack = files, takenBack
	}
	return it, nil
}

// Page is a page of items, newest first.
type Page struct {
	Items      []*Item `json:"items"`
	NextCursor string  `json:"next_cursor,omitempty"`
}

// Filter narrows a list of items. An empty field does not narrow it.
type Filter struct {
	Status string
	// CorrelationID matches an item's correlation ID exactly; at most MaxDedupKey bytes, as on create.
	CorrelationID string
}

func validCorrelationFilter(correlationID string) error {
	if len(correlationID) > MaxDedupKey {
		return apperr.New(apperr.CodeInvalid, "correlation_id is at most 256 bytes")
	}
	return nil
}

// List returns a page of a space's inbox, newest first.
func (svc *Service) List(ctx context.Context, spaceID string, flt Filter, cursor string, limit int) (*Page, error) {
	return svc.list(ctx, spaceID, nil, flt, cursor, limit)
}

// ListFiled returns a page of the items of a space's inbox that f filed (ADR-0117).
func (svc *Service) ListFiled(ctx context.Context, spaceID string, f Filer, flt Filter, cursor string, limit int) (*Page, error) {
	return svc.list(ctx, spaceID, &f, flt, cursor, limit)
}

func (svc *Service) list(ctx context.Context, spaceID string, f *Filer, flt Filter, cursor string, limit int) (*Page, error) {
	if f != nil && !f.valid() {
		return nil, errNotFound
	}
	if flt.Status != "" && !statuses[flt.Status] {
		return nil, apperr.New(apperr.CodeInvalid, "unknown status %q", flt.Status)
	}
	if err := validCorrelationFilter(flt.CorrelationID); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var beforeAt int64
	var beforeID string
	if cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(cursor)
		at, id, ok := strings.Cut(string(raw), ".")
		if err != nil || !ok {
			return nil, apperr.New(apperr.CodeInvalid, "invalid cursor")
		}
		if beforeAt, err = strconv.ParseInt(at, 10, 64); err != nil {
			return nil, apperr.New(apperr.CodeInvalid, "invalid cursor")
		}
		beforeID = id
	}
	var rows []db.InboxItem
	var err error
	lim := int64(limit + 1)
	switch {
	case f == nil && flt.CorrelationID == "":
		rows, err = svc.s.R().ListInboxItems(ctx, db.ListInboxItemsParams{SpaceID: spaceID, Status: flt.Status, BeforeAt: beforeAt, BeforeID: beforeID, Lim: lim})
	case f == nil:
		rows, err = svc.s.R().ListInboxItemsCorrelated(ctx, db.ListInboxItemsCorrelatedParams{SpaceID: spaceID, CorrelationID: flt.CorrelationID,
			Status: flt.Status, BeforeAt: beforeAt, BeforeID: beforeID, Lim: lim})
	case flt.CorrelationID == "":
		rows, err = svc.s.R().ListOwnInboxItems(ctx, db.ListOwnInboxItemsParams{SpaceID: spaceID, UserID: f.UserID, TokenID: f.TokenID,
			Status: flt.Status, BeforeAt: beforeAt, BeforeID: beforeID, Lim: lim})
	default:
		rows, err = svc.s.R().ListOwnInboxItemsCorrelated(ctx, db.ListOwnInboxItemsCorrelatedParams{SpaceID: spaceID, UserID: f.UserID, TokenID: f.TokenID,
			CorrelationID: flt.CorrelationID, Status: flt.Status, BeforeAt: beforeAt, BeforeID: beforeID, Lim: lim})
	}
	if err != nil {
		return nil, err
	}
	p := &Page{Items: []*Item{}}
	for i, r := range rows {
		if i == limit {
			last := rows[limit-1]
			p.NextCursor = base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(last.ReceivedAt, 10) + "." + last.ID))
			break
		}
		p.Items = append(p.Items, fromRow(r))
	}
	return p, nil
}

// Counts returns the number of items per status, of those with the correlation ID when one is given.
func (svc *Service) Counts(ctx context.Context, spaceID, correlationID string) (map[string]int64, error) {
	if err := validCorrelationFilter(correlationID); err != nil {
		return nil, err
	}
	out := zeroCounts()
	if correlationID != "" {
		rows, err := svc.s.R().CountInboxByStatusCorrelated(ctx, db.CountInboxByStatusCorrelatedParams{SpaceID: spaceID, CorrelationID: correlationID})
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			out[r.Status] = r.N
		}
		return out, nil
	}
	rows, err := svc.s.R().CountInboxByStatus(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		out[r.Status] = r.N
	}
	return out, nil
}

// CountsFiled is Counts among the items f filed (ADR-0117).
func (svc *Service) CountsFiled(ctx context.Context, spaceID string, f Filer, correlationID string) (map[string]int64, error) {
	if !f.valid() {
		return nil, errNotFound
	}
	if err := validCorrelationFilter(correlationID); err != nil {
		return nil, err
	}
	out := zeroCounts()
	if correlationID != "" {
		rows, err := svc.s.R().CountOwnInboxByStatusCorrelated(ctx, db.CountOwnInboxByStatusCorrelatedParams{SpaceID: spaceID,
			UserID: f.UserID, TokenID: f.TokenID, CorrelationID: correlationID})
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			out[r.Status] = r.N
		}
		return out, nil
	}
	rows, err := svc.s.R().CountOwnInboxByStatus(ctx, db.CountOwnInboxByStatusParams{SpaceID: spaceID, UserID: f.UserID, TokenID: f.TokenID})
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		out[r.Status] = r.N
	}
	return out, nil
}

func zeroCounts() map[string]int64 {
	return map[string]int64{StatusNew: 0, StatusInProgress: 0, StatusDeferred: 0, StatusRejected: 0, StatusDone: 0}
}

// FiledTaskIDs returns the IDs of the tasks that the items f filed in a space are linked to (linked_kind task,
// ADR-0117): what queue:read_own may read.
func (svc *Service) FiledTaskIDs(ctx context.Context, spaceID string, f Filer) ([]string, error) {
	if !f.valid() {
		return nil, errNotFound
	}
	return svc.s.R().ListOwnLinkedTaskIDs(ctx, db.ListOwnLinkedTaskIDsParams{SpaceID: spaceID, UserID: f.UserID, TokenID: f.TokenID})
}

// StatusInput changes an item's processing status.
type StatusInput struct {
	Status     string
	Reason     string
	DeferUntil *time.Time
	// LinkedKind and LinkedID replace the item's link. Both empty keeps it, unless Unlink removes it.
	LinkedKind string
	LinkedID   string
	Unlink     bool
}

// link is the link r has after the change.
func (in StatusInput) link(r db.InboxItem) (kind, id string) {
	if in.Unlink || in.LinkedKind != "" {
		return in.LinkedKind, in.LinkedID
	}
	return r.LinkedKind, r.LinkedID
}

// SetStatus changes an item's status, based on the version the caller saw (a concurrent change is a conflict).
func (svc *Service) SetStatus(ctx context.Context, actor audit.Actor, spaceID, id string, version int64, in StatusInput) (*Item, error) {
	return svc.setStatus(ctx, actor, spaceID, id, version, in, nil)
}

// SetStatusFiled is SetStatus for a caller limited to the items it filed (ADR-0117). The filer check runs on the row
// the transaction reads and comes before the version check, so any other item is not found, never a conflict that would
// reveal it, and the response never carries a foreign item.
func (svc *Service) SetStatusFiled(ctx context.Context, actor audit.Actor, spaceID, id string, version int64, in StatusInput, f Filer) (*Item, error) {
	return svc.setStatus(ctx, actor, spaceID, id, version, in, &f)
}

func (svc *Service) setStatus(ctx context.Context, actor audit.Actor, spaceID, id string, version int64, in StatusInput, f *Filer) (*Item, error) {
	v := &apperr.Validation{}
	if !statuses[in.Status] {
		v.Add("status", "unknown status")
	}
	if in.Status == StatusDeferred && in.DeferUntil == nil {
		v.Add("defer_until", "is required to defer")
	}
	if in.Status != StatusDeferred && in.DeferUntil != nil {
		v.Add("defer_until", "is only valid when deferring")
	}
	if (in.LinkedKind == "") != (in.LinkedID == "") {
		v.Add("linked_id", "linked_kind and linked_id go together")
	}
	if in.Unlink && (in.LinkedKind != "" || in.LinkedID != "") {
		v.Add("unlink", "cannot be used together with linked_kind or linked_id")
	}
	if len(in.Reason) > 2000 {
		v.Add("reason", "at most 2000 characters")
	}
	if err := v.Err(); err != nil {
		return nil, err
	}
	err := svc.s.W().TxNamed(ctx, "inbox.status", func(tx *store.Tx) error {
		r, err := tx.Q.GetInboxItem(ctx, id)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && (r.SpaceID != spaceID || f != nil && !f.filed(r))) {
			return errNotFound
		} else if err != nil {
			return err
		}
		if r.Version != version {
			return apperr.New(apperr.CodePrecondition, "the item changed since version %d (now %d)", version, r.Version)
		}
		if err := svc.UpdateStatusTx(ctx, tx, r, in); err != nil {
			return err
		}
		kind, linked := in.link(r)
		_, err = svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: "inbox.item_status", Target: audit.Target{Type: "inbox_item", ID: id},
			Details: map[string]any{"space_id": spaceID, "from": r.Status, "to": in.Status, "linked_kind": kind, "linked_id": linked}})
		return err
	})
	if err != nil {
		return nil, err
	}
	return svc.get(ctx, spaceID, id, f)
}

// UpdateStatusTx writes the status, reason and deferral of in to r, an item read in tx, and the link in.link gives, and
// records the change.
// A change of status also records its event for publication (SM-OBS-004); a change of only the reason, deferral or link
// publishes nothing. It is the only writer of an item's status: a service that moves an item inside its own transaction
// calls it too. The caller has decided that the change is allowed, and audits it.
func (svc *Service) UpdateStatusTx(ctx context.Context, tx *store.Tx, r db.InboxItem, in StatusInput) error {
	var until sql.NullInt64
	if in.DeferUntil != nil {
		until = sql.NullInt64{Int64: in.DeferUntil.UnixMicro(), Valid: true}
	}
	linkedKind, linkedID := in.link(r)
	n, err := tx.Q.UpdateInboxStatus(ctx, db.UpdateInboxStatusParams{Status: in.Status, StatusReason: in.Reason, DeferUntil: until,
		LinkedKind: linkedKind, LinkedID: linkedID, Now: tx.NowMicros(), ID: r.ID, Version: r.Version})
	if err != nil {
		return err
	}
	if n == 0 {
		return apperr.New(apperr.CodePrecondition, "the item changed since version %d", r.Version)
	}
	if err := svc.changes.Record(ctx, tx, r.SpaceID, "inbox_item", r.ID, "updated", r.Version+1); err != nil {
		return err
	}
	if in.Status == r.Status {
		return nil
	}
	// The correlation and the link are the caller's text: only plain identifiers are published. The data carries the
	// item's own correlation or none; only the header falls back to the item ID.
	ev := outbox.InboxItemStatusChanged{SpaceID: r.SpaceID, ItemID: r.ID, From: r.Status, To: in.Status, Version: r.Version + 1,
		CorrelationID: outbox.CleanID(r.CorrelationID)}
	if kind, id := outbox.CleanID(linkedKind), outbox.CleanID(linkedID); kind != "" && id != "" {
		ev.LinkedKind, ev.LinkedID = kind, id
	}
	corr := ev.CorrelationID
	if corr == "" {
		corr = r.ID
	}
	_, err = svc.Outbox.Enqueue(ctx, tx, outbox.Event{Depth: r.Depth, Correlation: corr, Payload: ev})
	return err
}

func b2i(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// maxDeferred bounds one round of deferred notices; a space resuming with more is handled again until none is left.
const maxDeferred = 500

// DeferredNotices returns the items of a space whose control notification waits for the space to resume, oldest first.
func (svc *Service) DeferredNotices(ctx context.Context, spaceID string) ([]*Item, error) {
	rows, err := svc.s.R().ListDeferredInboxNotices(ctx, db.ListDeferredInboxNoticesParams{SpaceID: spaceID, Limit: maxDeferred})
	if err != nil {
		return nil, err
	}
	out := make([]*Item, 0, len(rows))
	for _, r := range rows {
		out = append(out, fromRow(r))
	}
	return out, nil
}

// SpacesWithDeferredNotices lists the active spaces that still have deferred notices (a resume that central did not
// finish handling, for example because it stopped).
func (svc *Service) SpacesWithDeferredNotices(ctx context.Context) ([]string, error) {
	return svc.s.R().ListSpacesWithDeferredNotices(ctx)
}

// NoticeSent clears an item's deferred notice once control was told about it. The item's version does not change: a
// notice is not an edit, and control's status changes must not conflict with it.
func (svc *Service) NoticeSent(ctx context.Context, it *Item) error {
	return svc.s.W().TxNamed(ctx, "inbox.notice_sent", func(tx *store.Tx) error {
		n, err := tx.Q.ClearInboxNoticeDeferred(ctx, it.ID)
		if err != nil || n == 0 {
			return err
		}
		return svc.changes.Record(ctx, tx, it.SpaceID, "inbox_item", it.ID, "updated", it.Version)
	})
}
