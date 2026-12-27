package inquiries_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/approvals"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/changefeed"
	"github.com/aurimasniekis/go-spaceman/internal/human"
	"github.com/aurimasniekis/go-spaceman/internal/inquiries"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// newReviewed is a service whose held answers are reviewed as in central: with the real human actions, which enforced
// approvals use too.
func newReviewed(t *testing.T) (*fx, *human.Service) {
	t.Helper()
	f := newFx(t)
	ch := changefeed.New(nil)
	h := human.New(f.s, f.aw, ch, f.clk)
	approvals.New(f.s, f.aw, ch, h, nil)
	f.svc = inquiries.New(f.s, f.aw, f.clk, inquiries.Options{Launcher: &f.run, Gate: func(context.Context, *store.Tx, string, string) error { return nil },
		Scan: func(context.Context, string, string, []inquiries.Evidence) (bool, string, error) {
			return f.hold, "an IP address", nil
		},
		OpenReview: inquiries.OpenReview(h), CloseReview: inquiries.CloseReviews(h), Human: h})
	h.OnFinalized(f.svc.ReviewFinalized)
	f.hold = true
	f.configure(space, nil)
	return f, h
}

// action is the human action of a held inquiry.
func (f *fx) action(h *human.Service, inquiry string) *human.Action {
	f.t.Helper()
	a, err := h.Get(f.ctx, space, f.column("SELECT review_action_id FROM inquiries WHERE id = ?", inquiry))
	must(f.t, err)
	return a
}

func (f *fx) wantAction(h *human.Service, inquiry, want string) {
	f.t.Helper()
	if a := f.action(h, inquiry); a.Status+" "+a.Outcome != want {
		f.t.Errorf("the action is %q, want %q", a.Status+" "+a.Outcome, want)
	}
}

// SM-INQ-015: a held answer asks a person with an action that holds the inquiry's ID and nothing of its text, and the
// asker sees that it waits and no more. A decision is the action's and the inquiry's at once.
func TestReviewByAPerson(t *testing.T) {
	t.Parallel()
	f, h := newReviewed(t)
	released, denied := f.ask(alice, "1"), f.ask(alice, "2")
	f.answerIt(released.ID)
	f.answerIt(denied.ID)

	a := f.action(h, released.ID)
	b, err := json.Marshal(a)
	must(t, err)
	for _, secret := range []string{"the answer", "what does it do?", "ctx-text", "corr-text", "IP address", "README"} {
		if strings.Contains(string(b), secret) {
			t.Errorf("the human action holds %q: %s", secret, b)
		}
	}
	if !strings.Contains(a.Body, released.ID) || a.Type != human.TypeApproval || a.RequesterKind != "system" || a.ExpiresAt == nil || !a.ExpiresAt.Equal(*f.get(released.ID).ExpiresAt) {
		t.Errorf("action %+v", a)
	}
	if got := f.get(released.ID); got.State != inquiries.AwaitingReview || got.Answer != "" || got.Evidence != nil {
		t.Errorf("the asker sees %+v", got)
	}
	r, err := f.svc.GetReview(f.ctx, space, released.ID)
	must(t, err)
	if r.Answer != "the answer" || r.Question != "what does it do?" || r.Context != "ctx-text" || r.Findings != "an IP address" || len(r.Evidence) != 1 || r.Inquiry.Answer != "" {
		t.Errorf("the reviewer sees %+v", r)
	}
	_, err = f.svc.GetReview(f.ctx, "spc_other", released.ID)
	wantCode(t, err, apperr.CodeNotFound)
	_, err = f.svc.Decide(f.ctx, admin, "spc_other", released.ID, true)
	wantCode(t, err, apperr.CodeNotFound)

	r, err = f.svc.Decide(f.ctx, admin, space, released.ID, true)
	must(t, err)
	if r.Inquiry.State != inquiries.Answered || f.get(released.ID).Answer != "the answer" {
		t.Errorf("released: %+v", r.Inquiry)
	}
	f.wantAction(h, released.ID, "resolved approved")
	r, err = f.svc.Decide(f.ctx, admin, space, denied.ID, false)
	must(t, err)
	if r.Inquiry.State != inquiries.Declined || r.Inquiry.DeclineReason != inquiries.NotReleased || f.get(denied.ID).Answer != "" {
		t.Errorf("denied: %+v", r.Inquiry)
	}
	f.wantAction(h, denied.ID, "resolved denied")
	for _, id := range []string{released.ID, denied.ID} {
		_, err = f.svc.Decide(f.ctx, admin, space, id, true)
		wantCode(t, err, apperr.CodeConflict)
	}
	f.wantStates("answered declined", released.ID, denied.ID)
}

// SM-INQ-015: nothing but the inquiry's page decides: an answer to the human action itself, from the API, Telegram or an agent,
// and its withdrawal are refused and change nothing.
func TestReviewIsDecidedNowhereElse(t *testing.T) {
	t.Parallel()
	f, h := newReviewed(t)
	in := f.ask(alice, "1")
	f.answerIt(in.ID)
	id := f.action(h, in.ID).ID
	for _, r := range []human.RespondInput{{Outcome: "approved"}, {Outcome: "denied", Response: human.Response{Note: "no"}}} {
		_, err := h.Respond(f.ctx, admin, space, id, 0, r)
		wantCode(t, err, apperr.CodeForbidden)
	}
	_, err := h.Cancel(f.ctx, admin, space, id, 0, "no")
	wantCode(t, err, apperr.CodeForbidden)
	f.wantAction(h, in.ID, "open ")
	f.wantStates("awaiting_review", in.ID)
	// Any other approval is decided as before.
	other, _, err := h.Create(f.ctx, admin, space, human.CreateInput{Type: human.TypeApproval, Title: "x", Request: json.RawMessage(`{"action":"x"}`), Requester: human.Requester{Kind: "operator", ID: "usr_x"}})
	must(t, err)
	other, err = h.Respond(f.ctx, admin, space, other.ID, 0, human.RespondInput{Outcome: "approved"})
	must(t, err)
	if other.Status != human.Resolved {
		t.Errorf("another approval is %s", other.Status)
	}
}

// SM-INQ-003, SM-INQ-015: the decision and what follows from it are one transaction: when the inquiry can't take it, the action
// stays open.
func TestReviewIsOneTransaction(t *testing.T) {
	t.Parallel()
	f, h := newReviewed(t)
	in := f.ask(alice, "1")
	f.answerIt(in.ID)
	h.OnFinalized(func(context.Context, *store.Tx, db.HumanAction, string, string, audit.Actor) error {
		return apperr.New(apperr.CodeUnavailable, "later")
	})
	_, err := f.svc.Decide(f.ctx, admin, space, in.ID, true)
	wantCode(t, err, apperr.CodeUnavailable)
	f.wantAction(h, in.ID, "open ")
	f.wantStates("awaiting_review", in.ID)
}

// SM-INQ-017: the review's end is the inquiry's, whichever of the two notices first.
func TestReviewExpires(t *testing.T) {
	t.Parallel()
	for name, expire := range map[string]func(f *fx, h *human.Service){
		"action first":  func(f *fx, h *human.Service) { _, err := h.Expire(f.ctx); must(f.t, err) },
		"inquiry first": func(f *fx, h *human.Service) { f.expire(); _, err := h.Expire(f.ctx); must(f.t, err) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, h := newReviewed(t)
			in := f.ask(alice, "1")
			f.answerIt(in.ID)
			f.clk.Advance(72*time.Hour + time.Second)
			expire(f, h)
			f.wantStates("expired", in.ID)
			if a := f.action(h, in.ID); a.Status == human.Open {
				t.Error("the action is still open")
			}
			if got := f.get(in.ID); got.Answer != "" {
				t.Errorf("expired with %q", got.Answer)
			}
			_, err := f.svc.Decide(f.ctx, admin, space, in.ID, true)
			wantCode(t, err, apperr.CodeConflict)
		})
	}
}

// SM-INQ-003, SM-INQ-024: an inquiry that ends without a decision takes its action along, and a decision that comes after a
// change releases nothing.
func TestReviewClosedWithItsInquiry(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]func(f *fx, h *human.Service, id string) string{
		"cancelled": func(f *fx, _ *human.Service, id string) string {
			_, err := f.svc.Cancel(f.ctx, alice, space, id)
			must(f.t, err)
			return "cancelled"
		},
		"turned off": func(f *fx, _ *human.Service, _ string) string {
			f.configure(space, func(s *inquiries.Settings) { s.Enabled = false })
			return "failed"
		},
		"restored": func(f *fx, h *human.Service, _ string) string {
			must(f.t, f.s.W().TxNamed(f.ctx, "test.restore", func(tx *store.Tx) error {
				return inquiries.RestoreTx(f.ctx, tx, f.aw, inquiries.CloseReviews(h))
			}))
			return "failed"
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, h := newReviewed(t)
			in := f.ask(alice, "1")
			f.answerIt(in.ID)
			want := end(f, h, in.ID)
			f.wantStates(want, in.ID)
			f.wantAction(h, in.ID, "cancelled ")
			_, err := f.svc.Decide(f.ctx, admin, space, in.ID, true)
			wantCode(t, err, apperr.CodeConflict)
		})
	}
	f, h := newReviewed(t)
	in := f.ask(alice, "1")
	f.answerIt(in.ID)
	other := f.ask(alice, "2")
	f.answerIt(other.ID)
	f.exec("UPDATE inquiries SET state = 'cancelled' WHERE id = ?", other.ID) // as if its action had been left open
	f.exec("UPDATE inquiry_settings SET enabled = 0")                         // as if it had not ended the held ones
	r, err := f.svc.Decide(f.ctx, admin, space, in.ID, true)
	must(t, err)
	if r.Inquiry.State != inquiries.Failed || r.Inquiry.FailureCode != inquiries.Withdrawn || r.Inquiry.Answer != "" {
		t.Errorf("decided after a change: %+v", r.Inquiry)
	}
	f.clk.Advance(73 * time.Hour)
	_, err = h.Expire(f.ctx)
	must(t, err)
	f.wantStates("cancelled", other.ID)
}

// SM-INQ-015: a held answer needs a person where only held ones are reviewed, a clean one doesn't, and a space may ask for every
// answer. Where nobody can be asked, nothing is released.
func TestWhatIsReviewed(t *testing.T) {
	t.Parallel()
	f, h := newReviewed(t)
	f.hold = false
	clean := f.ask(alice, "1")
	f.answerIt(clean.ID)
	f.wantStates("answered", clean.ID)
	f.configure(space, func(s *inquiries.Settings) { s.ReviewMode = inquiries.ReviewEvery })
	every := f.ask(alice, "2")
	f.answerIt(every.ID)
	f.wantStates("awaiting_review", every.ID)
	h.PendingLimits = func(context.Context, *db.Queries, string) (int64, int64) { return 1, 1 }
	full := f.ask(alice, "3")
	f.answerIt(full.ID)
	got := f.get(full.ID)
	wantState(t, got, inquiries.Failed, inquiries.ReviewFull)
	// The review's expiry was set before nobody could be asked.
	if got.ExpiresAt != nil {
		t.Errorf("expires_at on review_full: %v", got.ExpiresAt)
	}
}

// SM-INQ-002: a page of a space's inquiries has no answers and ends where the space's do.
func TestListInquiries(t *testing.T) {
	t.Parallel()
	f, _ := newReviewed(t)
	f.hold = false
	var ids []string
	for _, k := range []string{"1", "2", "3"} {
		ids = append(ids, f.ask(alice, k).ID)
	}
	f.answerIt(ids[0])
	f.addSpace("spc_b")
	f.configure("spc_b", nil)
	_, _, err := f.svc.Create(f.ctx, alice, "spc_b", "1", request("q"))
	must(t, err)
	var got []string
	for cursor, pages := "", 0; ; pages++ {
		l, next, err := f.svc.List(f.ctx, space, "", cursor, 2, false)
		must(t, err)
		for _, in := range l {
			if in.Answer != "" || in.Evidence != nil {
				t.Errorf("the list holds the answer %+v", in)
			}
			got = append(got, in.ID)
		}
		if cursor = next; next == "" || pages > 3 {
			break
		}
	}
	if len(got) != 3 || got[0] != max(ids[0], ids[1], ids[2]) || got[2] != min(ids[0], ids[1], ids[2]) {
		t.Errorf("listed %v of %v", got, ids)
	}
	l, _, err := f.svc.List(f.ctx, space, inquiries.Answered, "", 0, false)
	must(t, err)
	if len(l) != 1 || l[0].ID != ids[0] || l[0].UserID != "" || l[0].TokenID != "" {
		t.Errorf("answered: %+v", l)
	}
	l, _, err = f.svc.List(f.ctx, space, inquiries.Answered, "", 0, true)
	must(t, err)
	if len(l) != 1 || l[0].UserID != alice.UserID || l[0].TokenID != alice.TokenID || l[0].Answer != "" {
		t.Errorf("with askers: %+v", l)
	}
}
