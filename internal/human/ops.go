package human

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/attachments"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/queue"
	"github.com/aurimasniekis/go-spaceman/internal/schemautil"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// Outcomes per type (SM-HUM-003). Each type has distinct actions so a person never "approves" a question.
var outcomes = map[string][]string{
	TypeQuestion:  {"answered"},
	TypeQuestions: {"answered"},
	TypeApproval:  {"approved", "denied"},
	TypeTodo:      {"completed"},
	TypeMessage:   {"acknowledged"},
}

// RespondInput is a person's response.
type RespondInput struct {
	Outcome string
	Response
	// AttachmentIDs are attachments of the space the response references (SM-ATT-001).
	AttachmentIDs []string
}

func pending(status string) bool { return status == Open || status == InProgress }

func typeName(r db.HumanAction) string {
	if r.Type == TypeCustom {
		return r.TypeSlug
	}
	return r.Type
}

// load reads an action of a space inside a transaction and checks the expected version.
func load(ctx context.Context, tx *store.Tx, spaceID, id string, version int64) (db.HumanAction, error) {
	r, err := tx.Q.GetHumanAction(ctx, id)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && r.SpaceID != spaceID) {
		return r, errNotFound
	} else if err != nil {
		return r, err
	}
	if !pending(r.Status) {
		return r, apperr.New(apperr.CodeConflict, "the action is already %s; responses are final (create a follow-up to correct it)", r.Status)
	}
	if version != 0 && r.Version != version {
		return r, apperr.New(apperr.CodePrecondition, "the action changed since version %d (now %d)", version, r.Version)
	}
	return r, nil
}

// Respond finalizes an action with a type-specific outcome. Finalization is atomic: of two concurrent responses exactly
// one wins and the other gets a conflict (SM-HUM-007). In the same transaction the related task's blockers are
// resolved (the task keeps its state; control decides) and a notification for the requester is stored (SM-HUM-009).
func (svc *Service) Respond(ctx context.Context, actor audit.Actor, spaceID, id string, version int64, in RespondInput) (*Action, error) {
	if actor.MCP() {
		// A model acting through a SpaceMan MCP server or the MCP endpoint never answers a human action (ADR-0063),
		// whatever its grants.
		return nil, apperr.New(apperr.CodeForbidden, "a human action is answered by a person, not through the SpaceMan MCP")
	}
	err := svc.s.W().TxNamed(ctx, "human.respond", func(tx *store.Tx) error {
		r, err := load(ctx, tx, spaceID, id, version)
		if err != nil {
			return err
		}
		allowed := outcomes[r.Type]
		if r.Type == TypeCustom {
			// The response is checked against the version the action was created with, whatever the type became since.
			tv, err := tx.Q.GetHumanTypeVersion(ctx, r.TypeVersionID)
			if err != nil {
				return apperr.New(apperr.CodePrecondition, "the action's type version is missing")
			}
			_ = json.Unmarshal([]byte(tv.OutcomesJson), &allowed)
			data := in.Data
			if len(data) == 0 || string(data) == "null" {
				data = json.RawMessage(`{}`)
			}
			sch, err := schemautil.CompileObject(json.RawMessage(tv.ResponseSchema))
			if err != nil {
				return err
			}
			if err := schemautil.Validate(sch, data); err != nil {
				return invalid("data", "the response does not match %s v%d: %v", r.TypeSlug, r.TypeVersion, err)
			}
			in.Data = data
		} else if len(in.Data) > 0 && string(in.Data) != "null" {
			return invalid("data", "only custom types take response data")
		}
		if !slices.Contains(allowed, in.Outcome) {
			return invalid("outcome", "a %s takes %s", typeName(r), strings.Join(allowed, " or "))
		}
		if len(in.Answer) > 50_000 || len(in.Note) > 20_000 {
			return invalid("answer", "the response is too long")
		}
		if r.Type == TypeQuestion {
			var q QuestionRequest
			_ = json.Unmarshal([]byte(r.RequestJson), &q)
			if strings.TrimSpace(in.Answer) == "" {
				return invalid("answer", "is required")
			}
			if len(q.Options) > 0 && !q.AllowText && !slices.Contains(q.Options, in.Answer) {
				return invalid("answer", "must be one of the offered options")
			}
		}
		if r.Type == TypeQuestions {
			var q QuestionsRequest
			_ = json.Unmarshal([]byte(r.RequestJson), &q)
			if strings.TrimSpace(in.Answer) != "" {
				return invalid("answer", "a questions action is answered per question in answers")
			}
			if err := validateAnswers(q, in.Answers); err != nil {
				return invalid("answers", "%v", err)
			}
			in.Answers = cleanAnswers(q, in.Answers)
		} else if len(in.Answers) > 0 {
			return invalid("answers", "only a questions action takes answers")
		}
		if r.Type == TypeApproval && in.Outcome == "denied" && strings.TrimSpace(in.Note) == "" {
			return invalid("note", "say why the request is denied")
		}
		if len(in.AttachmentIDs) > MaxAttachments {
			return invalid("attachment_ids", "at most %d attachments", MaxAttachments)
		}
		if err := attachments.Reference(ctx, tx, spaceID, OwnerResponse, r.ID, in.AttachmentIDs); err != nil {
			return err
		}
		resp, _ := json.Marshal(in.Response)
		return svc.finalize(ctx, tx, actor, r, Resolved, in.Outcome, string(resp), "", "resolved")
	})
	if err != nil {
		return nil, err
	}
	svc.notified()
	return svc.Get(ctx, spaceID, id)
}

// finalize moves a pending action to a final status. Blockers are resolved for responses and cancellations; an expired
// action leaves its task blocked so a person decides (SM-HUM-010).
func (svc *Service) finalize(ctx context.Context, tx *store.Tx, actor audit.Actor, r db.HumanAction, status, outcome, resp, reason, notice string) error {
	if resp == "" {
		resp = "{}"
	}
	n, err := tx.Q.FinalizeHumanAction(ctx, db.FinalizeHumanActionParams{Status: status, Outcome: outcome, ResponseJson: resp, RespondedBy: actor.ID,
		Now: sql.NullInt64{Int64: tx.NowMicros(), Valid: true}, StatusReason: reason, ID: r.ID, Version: r.Version})
	if err != nil {
		return err
	}
	if n == 0 {
		return apperr.New(apperr.CodeConflict, "the action was finalized concurrently")
	}
	if r.BlocksTask == 1 && status != Expired {
		tasks, err := queue.ResolveBlockersByRef(ctx, tx, "human_action", r.ID, actor.ID)
		if err != nil {
			return err
		}
		for _, t := range tasks {
			if err := svc.changes.Record(ctx, tx, r.SpaceID, "task", t, "updated", 0); err != nil {
				return err
			}
		}
	}
	tx.AfterCommit(svc.Kick)
	for _, f := range svc.finalizers {
		if err := f(ctx, tx, r, status, outcome, actor); err != nil {
			return err
		}
	}
	if err := svc.changes.Record(ctx, tx, r.SpaceID, "human_action", r.ID, "updated", r.Version+1); err != nil {
		return err
	}
	if err := svc.event(ctx, tx, r, status, outcome, ""); err != nil {
		return err
	}
	if _, err := svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: "human_action." + status, Target: audit.Target{Type: "human_action", ID: r.ID},
		Details: map[string]any{"space_id": r.SpaceID, "type": r.Type, "outcome": outcome, "reason": reason, "task_id": r.TaskID}}); err != nil {
		return err
	}
	final := r
	final.Status, final.Outcome, final.Version, final.RespondedBy = status, outcome, r.Version+1, actor.ID
	if r.RequesterKind == "agent" {
		if err := svc.notify(ctx, tx, final, notice); err != nil {
			return err
		}
	}
	return svc.responseAlways(ctx, tx, final)
}

// Cancel withdraws a pending action (the requester no longer needs it, or an operator removes it).
func (svc *Service) Cancel(ctx context.Context, actor audit.Actor, spaceID, id string, version int64, reason string) (*Action, error) {
	if len(reason) > 2000 {
		return nil, invalid("reason", "at most 2000 characters")
	}
	err := svc.s.W().TxNamed(ctx, "human.cancel", func(tx *store.Tx) error {
		r, err := load(ctx, tx, spaceID, id, version)
		if err != nil {
			return err
		}
		return svc.finalize(ctx, tx, actor, r, Cancelled, "", "", reason, "cancelled")
	})
	if err != nil {
		return nil, err
	}
	svc.notified()
	return svc.Get(ctx, spaceID, id)
}

// CancelTx cancels a pending action inside the caller's transaction. One that is gone or final stays as it is.
func (svc *Service) CancelTx(ctx context.Context, tx *store.Tx, actor audit.Actor, spaceID, id, reason string) error {
	r, err := tx.Q.GetHumanAction(ctx, id)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (r.SpaceID != spaceID || !pending(r.Status))) {
		return nil
	} else if err != nil {
		return err
	}
	return svc.finalize(ctx, tx, actor, r, Cancelled, "", "", reason, "cancelled")
}

// Assign sets (or clears) who works on an action. Assigning moves it to in_progress; clearing returns it to open.
func (svc *Service) Assign(ctx context.Context, actor audit.Actor, spaceID, id string, version int64, assignee string) (*Action, error) {
	if len(assignee) > 200 {
		return nil, invalid("assignee", "is too long")
	}
	err := svc.s.W().TxNamed(ctx, "human.assign", func(tx *store.Tx) error {
		r, err := load(ctx, tx, spaceID, id, version)
		if err != nil {
			return err
		}
		if assignee != "" {
			if _, err := tx.Q.GetUser(ctx, assignee); err != nil {
				return invalid("assignee", "is not a user")
			}
		}
		status := Open
		if assignee != "" {
			status = InProgress
		}
		n, err := tx.Q.UpdateHumanAssignment(ctx, db.UpdateHumanAssignmentParams{Assignee: assignee, Status: status, Now: tx.NowMicros(), ID: id, Version: r.Version})
		if err != nil {
			return err
		}
		if n == 0 {
			return apperr.New(apperr.CodeConflict, "the action changed concurrently")
		}
		if err := svc.changes.Record(ctx, tx, spaceID, "human_action", id, "updated", r.Version+1); err != nil {
			return err
		}
		_, err = svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: "human_action.assigned", Target: audit.Target{Type: "human_action", ID: id},
			Details: map[string]any{"space_id": spaceID, "from": r.Assignee, "to": assignee}})
		return err
	})
	if err != nil {
		return nil, err
	}
	return svc.Get(ctx, spaceID, id)
}

// Comment kinds (SM-HUM-006). All of them are discussion and never count as a response.
const (
	CommentPlain         = "comment"
	CommentClarification = "clarification" // a person asks the requester for more information
	CommentReply         = "reply"         // the requester answers a clarification request
)

// CommentInput is a comment on an action.
type CommentInput struct {
	Body  string
	Label string
	// AttachmentIDs are attachments of the action's space the comment references (SM-ATT-001).
	AttachmentIDs []string
}

// AddComment adds discussion; it never changes the status or counts as a response (SM-HUM-006). Comments are allowed
// on final actions too, so a person can explain a decision afterwards.
func (svc *Service) AddComment(ctx context.Context, actor audit.Actor, spaceID, id, body, label string) (*Action, error) {
	return svc.Comment(ctx, actor, spaceID, id, CommentInput{Body: body, Label: label})
}

// Comment adds a plain comment with optional attachments. A person's comment on a pending action an agent asked
// is also delivered to that agent as a durable, routed notification of kind NoticeComment, through the same routing
// and wake as a clarification request, so "done" written as a comment is not missed. It is still discussion: the action
// stays pending and nothing needs an answer. The requester's own comments (an agent actor, or the requester's run) do
// not notify it, so they never echo back; operator requesters read comments in the UI.
func (svc *Service) Comment(ctx context.Context, actor audit.Actor, spaceID, id string, in CommentInput) (*Action, error) {
	a, err := svc.comment(ctx, actor, spaceID, id, CommentPlain, in, func(tx *store.Tx, r db.HumanAction) error {
		if r.RequesterKind == "agent" && pending(r.Status) && actor.Type != audit.ActorAgent && (r.RequesterRun == "" || actor.Run != r.RequesterRun) {
			return svc.notify(ctx, tx, r, NoticeComment)
		}
		return nil
	})
	if err == nil {
		svc.notified()
	}
	return a, err
}

// RequestClarification asks the requester for more information (SM-HUM-006). The action stays pending and keeps its
// assignee; the question is stored as a clarification comment and, for an agent requester, a durable clarification
// notification reaches the requester's run through the same routing as a response (SM-HUM-009). The requester answers
// with a reply (ReplyAsRequester); an operator requester reads and answers it in the UI as a comment.
func (svc *Service) RequestClarification(ctx context.Context, actor audit.Actor, spaceID, id string, in CommentInput) (*Action, error) {
	a, err := svc.comment(ctx, actor, spaceID, id, CommentClarification, in, func(tx *store.Tx, r db.HumanAction) error {
		if !pending(r.Status) {
			return apperr.New(apperr.CodeConflict, "the action is already %s; ask in a comment or a follow-up instead", r.Status)
		}
		if r.RequesterKind == "agent" {
			return svc.notify(ctx, tx, r, NoticeClarification)
		}
		return nil
	})
	if err == nil {
		svc.notified()
	}
	return a, err
}

// ReplyAsRequester lets the requester's run (or its agent instance, or control) answer a clarification request. Other
// runs cannot write on an action they are not related to.
func (svc *Service) ReplyAsRequester(ctx context.Context, actor audit.Actor, spaceID, id string, v Viewer, body, label string) (*Action, error) {
	a, err := svc.Get(ctx, spaceID, id)
	if err != nil {
		return nil, err
	}
	l, err := svc.ForViewer(ctx, spaceID, v, a)
	if err != nil {
		return nil, err
	}
	if l[0].ResponseHidden {
		return nil, apperr.New(apperr.CodeForbidden, "only the run that asked (or control) can reply on this action")
	}
	return svc.comment(ctx, actor, spaceID, id, CommentReply, CommentInput{Body: body, Label: label}, nil)
}

// NoticeClarification is the notification kind of a clarification request.
const NoticeClarification = "clarification"

// NoticeComment is the notification kind of a person's plain comment on a pending action the agent asked.
const NoticeComment = "comment"

func (svc *Service) comment(ctx context.Context, actor audit.Actor, spaceID, id, kind string, in CommentInput, extra func(*store.Tx, db.HumanAction) error) (*Action, error) {
	body := strings.TrimSpace(in.Body)
	if body == "" || len(body) > 20_000 {
		return nil, invalid("body", "is required (at most 20000 bytes)")
	}
	if len(in.AttachmentIDs) > MaxAttachments {
		return nil, invalid("attachment_ids", "at most %d attachments", MaxAttachments)
	}
	err := svc.s.W().TxNamed(ctx, "human.comment", func(tx *store.Tx) error {
		r, err := tx.Q.GetHumanAction(ctx, id)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && r.SpaceID != spaceID) {
			return errNotFound
		} else if err != nil {
			return err
		}
		if extra != nil {
			if err := extra(tx, r); err != nil {
				return err
			}
		}
		cid := ids.New(ids.Comment)
		if err := tx.Q.InsertHumanComment(ctx, db.InsertHumanCommentParams{ID: cid, ActionID: id, Body: body, Author: actor.ID, AuthorLabel: in.Label,
			CreatedAt: tx.NowMicros(), Kind: kind}); err != nil {
			return err
		}
		if err := attachments.Reference(ctx, tx, spaceID, OwnerComment, cid, in.AttachmentIDs); err != nil {
			return err
		}
		if err := svc.changes.Record(ctx, tx, spaceID, "human_action", id, "updated", r.Version); err != nil {
			return err
		}
		action := "human_action.commented"
		switch kind {
		case CommentClarification:
			action = "human_action.clarification_requested"
		case CommentReply:
			action = "human_action.clarification_replied"
		}
		_, err = svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: action, Target: audit.Target{Type: "human_action", ID: id},
			Details: map[string]any{"space_id": spaceID, "comment_id": cid, "attachments": len(in.AttachmentIDs)}})
		return err
	})
	if err != nil {
		return nil, err
	}
	return svc.Get(ctx, spaceID, id)
}

// Move places a pending action before another pending action of the same space (or last when before is empty).
func (svc *Service) Move(ctx context.Context, actor audit.Actor, spaceID, id, before string) (*Action, error) {
	err := svc.s.W().TxNamed(ctx, "human.move", func(tx *store.Tx) error {
		if _, err := load(ctx, tx, spaceID, id, 0); err != nil {
			return err
		}
		rows, err := tx.Q.ListHumanActions(ctx, db.ListHumanActionsParams{SpaceID: spaceID, Limit: MaxPendingCeiling + 1})
		if err != nil {
			return err
		}
		order := make([]string, 0, len(rows))
		found := before == ""
		for _, r := range rows {
			if pending(r.Status) && r.ID != id {
				order = append(order, r.ID)
				found = found || r.ID == before
			}
		}
		if !found {
			return invalid("before", "is not a pending action of this space")
		}
		at := len(order)
		if before != "" {
			at = slices.Index(order, before)
		}
		order = slices.Insert(order, at, id)
		for i, o := range order {
			if err := tx.Q.SetHumanRank(ctx, db.SetHumanRankParams{Rank: int64(i+1) * gap, UpdatedAt: tx.NowMicros(), ID: o}); err != nil {
				return err
			}
		}
		if err := svc.changes.Record(ctx, tx, spaceID, "human_action", id, "updated", 0); err != nil {
			return err
		}
		_, err = svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: "human_action.moved", Target: audit.Target{Type: "human_action", ID: id},
			Details: map[string]any{"space_id": spaceID, "before": before}})
		return err
	})
	if err != nil {
		return nil, err
	}
	return svc.Get(ctx, spaceID, id)
}

// ListFilter narrows a listing (SM-HUM-006, SM-HUI-001). Empty fields do not filter.
type ListFilter struct {
	Pending bool
	Type    string
	// Query matches the title and the Markdown body, case-insensitively; every word must occur.
	Query string
	// Status is one status (open, in_progress, resolved, cancelled, expired).
	Status string
	// Assignee is a user ID, or Unassigned for actions nobody claimed.
	Assignee string
	// Priority is one priority (low, normal, high, urgent).
	Priority string
	// Requester matches the requester's kind, ID, run or role exactly, or its label case-insensitively.
	Requester string
	// Due is DueOverdue (due date passed), DueSet (has a due date) or DueExpiring (has an expiry).
	Due string
	// Sort is one of the Sort* orders; empty keeps the listing's default order.
	Sort  string
	Limit int
	// Visible narrows the listing to actions the caller may see (type permissions, SM-HUI-008); nil keeps all.
	Visible func(a *Action) bool
}

// Filter and sort values.
const (
	Unassigned  = "unassigned"
	DueOverdue  = "overdue"
	DueSet      = "due"
	DueExpiring = "expiring"

	SortRank     = "rank"     // the space's durable order (pending first); the global view's default is oldest first
	SortPriority = "priority" // urgent first, then by rank
	SortDue      = "due"      // earliest due date first; actions without one last
	SortNewest   = "newest"   // most recently created first
	SortOldest   = "oldest"   // oldest first
	SortUpdated  = "updated"  // most recently changed first
)

// Sorts lists the sort orders a listing accepts.
var Sorts = []string{SortRank, SortPriority, SortDue, SortNewest, SortOldest, SortUpdated}

// Validate checks the filter's enumerated fields.
func (f ListFilter) Validate() error {
	v := &apperr.Validation{}
	if f.Status != "" && !slices.Contains([]string{Open, InProgress, Resolved, Cancelled, Expired}, f.Status) {
		v.Add("status", "must be open, in_progress, resolved, cancelled or expired")
	}
	if f.Priority != "" && priorities[f.Priority] == 0 {
		v.Add("priority", "must be low, normal, high or urgent")
	}
	if f.Due != "" && !slices.Contains([]string{DueOverdue, DueSet, DueExpiring}, f.Due) {
		v.Add("due", "must be overdue, due or expiring")
	}
	if f.Sort != "" && !slices.Contains(Sorts, f.Sort) {
		v.Add("sort", "must be one of %s", strings.Join(Sorts, ", "))
	}
	if len(f.Query) > 200 {
		v.Add("q", "at most 200 bytes")
	}
	return v.Err()
}

func (f ListFilter) keep(r db.HumanAction, now int64) bool {
	if (f.Pending && !pending(r.Status)) || (f.Type != "" && r.Type != f.Type) || (f.Status != "" && r.Status != f.Status) ||
		(f.Priority != "" && r.Priority != f.Priority) {
		return false
	}
	if f.Visible != nil && !f.Visible(&Action{SpaceID: r.SpaceID, Type: r.Type, TypeSlug: r.TypeSlug}) {
		return false
	}
	switch {
	case f.Assignee == Unassigned && r.Assignee != "":
		return false
	case f.Assignee != "" && f.Assignee != Unassigned && r.Assignee != f.Assignee:
		return false
	}
	switch f.Due {
	case DueOverdue:
		if !r.DueAt.Valid || r.DueAt.Int64 >= now || !pending(r.Status) {
			return false
		}
	case DueSet:
		if !r.DueAt.Valid {
			return false
		}
	case DueExpiring:
		if !r.ExpiresAt.Valid || !pending(r.Status) {
			return false
		}
	}
	if f.Requester != "" && f.Requester != r.RequesterKind && f.Requester != r.RequesterID && f.Requester != r.RequesterRun &&
		f.Requester != r.RequesterRole && !strings.Contains(strings.ToLower(r.RequesterLabel), strings.ToLower(f.Requester)) {
		return false
	}
	if q := strings.TrimSpace(f.Query); q != "" {
		hay := strings.ToLower(r.Title + "\n" + r.Body)
		for _, w := range strings.Fields(strings.ToLower(q)) {
			if !strings.Contains(hay, w) {
				return false
			}
		}
	}
	return true
}

func (f ListFilter) limit() int {
	if f.Limit <= 0 || f.Limit > 500 {
		return 200
	}
	return f.Limit
}

// priorities orders priorities for sorting (higher is more urgent).
var priorities = map[string]int{"low": 1, "normal": 2, "high": 3, "urgent": 4}

// sortActions orders a listing. Sorting is for display only and never changes a space's durable rank (SM-HUI-004).
// Ties keep the listing's default order (stable sort).
func sortActions(l []*Action, by string) {
	cmpTime := func(a, b *time.Time) int {
		switch {
		case a == nil && b == nil:
			return 0
		case a == nil:
			return 1
		case b == nil:
			return -1
		}
		return a.Compare(*b)
	}
	switch by {
	case SortPriority:
		slices.SortStableFunc(l, func(a, b *Action) int { return priorities[b.Priority] - priorities[a.Priority] })
	case SortDue:
		slices.SortStableFunc(l, func(a, b *Action) int { return cmpTime(a.DueAt, b.DueAt) })
	case SortNewest:
		slices.SortStableFunc(l, func(a, b *Action) int { return b.CreatedAt.Compare(a.CreatedAt) })
	case SortOldest:
		slices.SortStableFunc(l, func(a, b *Action) int { return a.CreatedAt.Compare(b.CreatedAt) })
	case SortUpdated:
		slices.SortStableFunc(l, func(a, b *Action) int { return b.UpdatedAt.Compare(a.UpdatedAt) })
	}
}

// List returns a space's actions: pending first in rank order, then the final ones, newest first (the cap drops the oldest). Filters and sorting apply
// before the limit, so a search finds matches beyond the first page and a top-N view holds the first N in its order.
func (svc *Service) List(ctx context.Context, spaceID string, f ListFilter) ([]*Action, error) {
	l, _, err := svc.ListCapped(ctx, spaceID, f)
	return l, err
}

// ListCapped is List and also reports whether the listing is capped: the rows come from a bounded read of the space's
// order, and the result is cut at the limit. A filter that keeps few rows (the run filter) can miss matching rows past
// the read, so capped is true whenever the read was full, not only when the result reached the limit. Then the count
// of the returned rows is a lower bound.
func (svc *Service) ListCapped(ctx context.Context, spaceID string, f ListFilter) ([]*Action, bool, error) {
	if err := f.Validate(); err != nil {
		return nil, false, err
	}
	read := f.limit() + MaxPendingCeiling
	rows, err := svc.s.R().ListHumanActions(ctx, db.ListHumanActionsParams{SpaceID: spaceID, Limit: int64(read)})
	if err != nil {
		return nil, false, err
	}
	now := svc.clock.Now().UnixMicro()
	out := []*Action{}
	for _, r := range rows {
		if f.keep(r, now) {
			out = append(out, fromRow(r))
		}
	}
	sortActions(out, f.Sort)
	capped := len(rows) >= read || len(out) > f.limit()
	return out[:min(len(out), f.limit())], capped, nil
}

// ListPending returns pending actions across the given spaces (the caller's authorized spaces), oldest first, for the
// global view (SM-HUM-001). allowed nil means every space.
func (svc *Service) ListPending(ctx context.Context, allowed func(spaceID string) bool, f ListFilter) ([]*Action, error) {
	if err := f.Validate(); err != nil {
		return nil, err
	}
	rows, err := svc.s.R().ListPendingHumanActions(ctx, 5000)
	if err != nil {
		return nil, err
	}
	now := svc.clock.Now().UnixMicro()
	out := []*Action{}
	for _, r := range rows {
		if (allowed == nil || allowed(r.SpaceID)) && f.keep(r, now) {
			out = append(out, fromRow(r))
		}
	}
	// Sort before the limit cuts the list, so a top-N view holds the first N in the requested order, not the oldest N.
	sortActions(out, f.Sort)
	return out[:min(len(out), f.limit())], nil
}

// PendingCountsVisible returns the number of pending actions per space that visible keeps (type permissions).
func (svc *Service) PendingCountsVisible(ctx context.Context, visible func(a *Action) bool) (map[string]int64, error) {
	rows, err := svc.s.R().CountPendingHumanByType(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]int64{}
	for _, r := range rows {
		if visible == nil || visible(&Action{SpaceID: r.SpaceID, Type: r.Type, TypeSlug: r.TypeSlug}) {
			out[r.SpaceID] += r.N
		}
	}
	return out, nil
}

// PendingCounts returns the number of pending actions per space.
func (svc *Service) PendingCounts(ctx context.Context) (map[string]int64, error) {
	rows, err := svc.s.R().CountPendingHuman(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]int64{}
	for _, r := range rows {
		out[r.SpaceID] = r.N
	}
	return out, nil
}

func invalid(field, format string, args ...any) error {
	v := &apperr.Validation{}
	v.Add(field, format, args...)
	return v.Err()
}
