package inquiries

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/human"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// Marks of a context: who finalizes the human action of a review. Without one it is refused, so that nothing but the
// inquiry's own page decides an answer.
type (
	reviewingKey struct{} // Decide
	closingKey   struct{} // the inquiry ended without a decision
)

// OpenReview returns an Options.OpenReview that asks people through h. The action holds the inquiry's ID and nothing of
// its text (SM-INQ-015).
func OpenReview(h *human.Service) func(ctx context.Context, tx *store.Tx, spaceID, inquiryID string, expires time.Time) (string, error) {
	return func(ctx context.Context, tx *store.Tx, spaceID, inquiryID string, expires time.Time) (string, error) {
		req, err := json.Marshal(human.ApprovalRequest{Action: "Release what inquiry " + inquiryID + " answered"})
		if err != nil {
			return "", err
		}
		id, _, err := h.CreateTx(ctx, tx, system, spaceID, human.CreateInput{Type: human.TypeApproval, Title: "Review an inquiry's answer",
			Body: "Inquiry `" + inquiryID + "` has an answer that waits for a person before it leaves the installation. It is shown, and " +
				"released or denied, only on the inquiry's page in the web UI.",
			Request: req, Requester: human.Requester{Kind: "system", ID: system.ID, Label: "Inquiries"}, Priority: "high",
			DedupKey: human.InquiryReviewPrefix + inquiryID, Internal: true, ExpiresAt: &expires})
		return id, err
	}
}

// CloseReviews returns a CloseReview that cancels the action in h.
func CloseReviews(h *human.Service) CloseReview {
	return func(ctx context.Context, tx *store.Tx, spaceID, actionID string) error {
		return h.CancelTx(context.WithValue(ctx, closingKey{}, true), tx, system, spaceID, actionID, "the inquiry ended without a decision")
	}
}

// ReviewFinalized is the human.Finalizer of reviews: a decision made with Decide becomes the inquiry's in the same
// transaction, and an action that expires expires the inquiry. Every other way to finalize the action is refused.
func (svc *Service) ReviewFinalized(ctx context.Context, tx *store.Tx, a db.HumanAction, status, outcome string, actor audit.Actor) error {
	id, ok := strings.CutPrefix(a.DedupKey, human.InquiryReviewPrefix)
	if !ok || ctx.Value(closingKey{}) != nil {
		return nil
	}
	if status == human.Expired {
		r, err := load(ctx, tx, id)
		if errors.Is(err, errNotFound) || (err == nil && (State(r.State) != AwaitingReview || r.ReviewActionID != a.ID)) {
			return nil
		} else if err != nil {
			return err
		}
		return svc.end(context.WithValue(ctx, decidedKey{}, true), tx, system, &r, Expired, "", "")
	}
	if status != human.Resolved || ctx.Value(reviewingKey{}) == nil {
		return apperr.New(apperr.CodeForbidden, "an inquiry's answer is released or denied only on the inquiry's page in the web UI")
	}
	r, err := load(ctx, tx, id)
	if err != nil {
		return err
	}
	if r.ReviewActionID != a.ID {
		return stale()
	}
	_, err = svc.ReleaseTx(ctx, tx, actor, a.SpaceID, id, outcome == "approved")
	return err
}

// Review is an inquiry as its reviewers see it, with the text an asker doesn't get before a release.
type Review struct {
	Inquiry  *Inquiry   `json:"inquiry" doc:"What the asker sees"`
	Question string     `json:"question" doc:"Untrusted text from outside: show it as plain text"`
	Context  string     `json:"context,omitempty" doc:"Untrusted text from outside: show it as plain text"`
	Answer   string     `json:"answer,omitempty" doc:"What the run answered, also when it was not released. Untrusted: show it as plain text"`
	Evidence []Evidence `json:"evidence,omitempty"`
	Findings string     `json:"findings,omitempty" doc:"What the scan found in the answer"`
	UserID   string     `json:"user_id" doc:"Who asked"`
	TokenID  string     `json:"token_id,omitempty" doc:"The API token used"`
	RunID    string     `json:"run_id,omitempty" doc:"The inquiry's latest run"`
	// TextRemoved says that the text was deleted after its time (SM-INQ-020).
	TextRemoved bool `json:"text_removed"`
}

// GetReview returns an inquiry of the space for its reviewers. Only a person who may review may see it (SM-INQ-015).
func (svc *Service) GetReview(ctx context.Context, spaceID, id string) (*Review, error) {
	r, err := svc.inSpace(ctx, spaceID, id)
	if err != nil {
		return nil, err
	}
	out := &Review{Inquiry: view(r), Question: r.Question, Context: r.Context, Findings: r.ScanResult, UserID: r.UserID, TokenID: r.TokenID,
		RunID: r.RunID, TextRemoved: r.TextPurgedAt > 0}
	// What a run has recorded is no answer yet while its log is unchecked.
	if State(r.State) != Running {
		out.Answer = r.Answer
		_ = json.Unmarshal([]byte(r.EvidenceJson), &out.Evidence)
	}
	return out, nil
}

// Decide releases or denies a held answer. Only a person who may review may call it (SM-INQ-015). The decision is kept
// with the human action and the inquiry in one transaction. The inquiry can end otherwise when it is no longer allowed: the
// returned one says what became of it.
func (svc *Service) Decide(ctx context.Context, actor audit.Actor, spaceID, id string, release bool) (*Review, error) {
	r, err := svc.inSpace(ctx, spaceID, id)
	if err != nil {
		return nil, err
	}
	if State(r.State) != AwaitingReview {
		return nil, apperr.Wrap(apperr.CodeConflict, ErrStale, "the inquiry is %s", r.State)
	}
	if svc.o.Human == nil || r.ReviewActionID == "" {
		return nil, apperr.New(apperr.CodePrecondition, "this answer has no review")
	}
	in := human.RespondInput{Outcome: "denied", Response: human.Response{Note: "denied on the inquiry's page"}}
	if release {
		in = human.RespondInput{Outcome: "approved"}
	}
	if _, err := svc.o.Human.Respond(context.WithValue(ctx, reviewingKey{}, true), actor, spaceID, r.ReviewActionID, 0, in); err != nil {
		return nil, err
	}
	return svc.GetReview(ctx, spaceID, id)
}

func (svc *Service) inSpace(ctx context.Context, spaceID, id string) (db.Inquiry, error) {
	r, err := svc.s.R().GetInquiry(ctx, id)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && r.SpaceID != spaceID) {
		return r, errNotFound
	}
	return r, err
}

// Lookup returns any inquiry of the space as its asker sees it, for those who may read all of them.
func (svc *Service) Lookup(ctx context.Context, spaceID, id string) (*Inquiry, error) {
	r, err := svc.inSpace(ctx, spaceID, id)
	if err != nil {
		return nil, err
	}
	return view(r), nil
}

// ListItem is an inquiry in a space's list.
type ListItem struct {
	Inquiry
	// UserID and TokenID say who asked. Only a person signed in to the web UI is told.
	UserID  string `json:"user_id,omitempty" doc:"Who asked. Only for a person signed in to the web UI"`
	TokenID string `json:"token_id,omitempty" doc:"The API token used. Only for a person signed in to the web UI"`
}

// List returns a space's inquiries, newest first, without their answers, and the cursor of the next page. state "" is every
// state. askers adds who asked.
func (svc *Service) List(ctx context.Context, spaceID string, state State, cursor string, limit int, askers bool) ([]*ListItem, string, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	rows, err := svc.s.R().ListInquiryPage(ctx, db.ListInquiryPageParams{SpaceID: spaceID, State: string(state), Before: cursor, MaxRows: int64(limit) + 1})
	if err != nil {
		return nil, "", err
	}
	next := ""
	if len(rows) > limit {
		rows = rows[:limit]
		next = rows[limit-1].ID
	}
	out := make([]*ListItem, 0, len(rows))
	for _, r := range rows {
		it := &ListItem{Inquiry: *view(r)}
		it.Answer, it.Evidence = "", nil
		if askers {
			it.UserID, it.TokenID = r.UserID, r.TokenID
		}
		out = append(out, it)
	}
	return out, next, nil
}
