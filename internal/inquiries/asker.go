package inquiries

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
	"unicode/utf8"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// Sizes of a request.
const (
	maxQuestion    = 4000     // characters
	maxContext     = 16 << 10 // bytes
	maxCorrelation = 200      // characters
	maxKey         = 200      // bytes
)

// Request is what an asker asks.
type Request struct {
	Question      string `json:"question" doc:"At most 4,000 characters. The model gets it as untrusted text"`
	Context       string `json:"context,omitempty" doc:"What helps to understand the question, at most 16 KB. Untrusted text like the question"`
	CorrelationID string `json:"correlation_id,omitempty" maxLength:"200" doc:"Your own reference, given back as it is"`
	Level         Level  `json:"level" enum:"project_summary,documentation,technical_read_only" doc:"The highest disclosure level you want. The space's highest applies when it is lower"`
}

func (q Request) validate(key string) error {
	var v apperr.Validation
	if len(key) == 0 || len(key) > maxKey {
		v.Add("Idempotency-Key", "is required, at most %d bytes", maxKey)
	}
	if n := utf8.RuneCountInString(q.Question); n == 0 || n > maxQuestion || !utf8.ValidString(q.Question) {
		v.Add("question", "is required, at most %d characters", maxQuestion)
	}
	if len(q.Context) > maxContext || !utf8.ValidString(q.Context) {
		v.Add("context", "at most %d bytes of text", maxContext)
	}
	if utf8.RuneCountInString(q.CorrelationID) > maxCorrelation || !utf8.ValidString(q.CorrelationID) {
		v.Add("correlation_id", "at most %d characters", maxCorrelation)
	}
	if q.Level.rank() == 0 {
		v.Add("level", "is not a level")
	}
	return v.Err()
}

func digest(b []byte) []byte {
	h := sha256.Sum256(b)
	return h[:]
}

// Create asks a space a question. The same asker and key return the same inquiry (created false), whatever has
// happened since; the same key with another request is a conflict, until the text is removed: from then the key alone
// names the inquiry. The limits are counted in the transaction that
// inserts, so requests that race can't pass them.
func (svc *Service) Create(ctx context.Context, a Asker, spaceID, key string, q Request) (*Inquiry, bool, error) {
	if err := q.validate(key); err != nil {
		return nil, false, err
	}
	body, err := json.Marshal(q)
	if err != nil {
		return nil, false, err
	}
	keyHash, reqHash := digest([]byte(key)), digest(body)
	var row db.Inquiry
	created := false
	err = svc.s.W().TxNamed(ctx, "inquiries.create", func(tx *store.Tx) error {
		created = false
		ex, err := tx.Q.GetInquiryByKey(ctx, db.GetInquiryByKeyParams{SpaceID: spaceID, UserID: a.UserID, TokenID: a.TokenID, KeyHash: keyHash})
		if err == nil {
			if ex.TextPurgedAt == 0 && string(ex.RequestHash) != string(reqHash) {
				return apperr.New(apperr.CodeConflict, "this Idempotency-Key was used for another request")
			}
			row = ex
			return nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		set, err := settingsOf(ctx, tx.Q, spaceID)
		if err != nil {
			return err
		}
		if !set.Enabled {
			return apperr.Wrap(apperr.CodeInquiriesDisabled, ErrDisabled, "inquiries are not turned on")
		}
		sp, err := tx.Q.GetSpace(ctx, spaceID)
		if err != nil {
			return err
		}
		if sp.State == "archived" {
			return apperr.Wrap(apperr.CodeInquiriesDisabled, ErrDisabled, "inquiries are not turned on")
		}
		if err := admit(ctx, tx, a, spaceID, set.Limits); err != nil {
			return err
		}
		level := q.Level
		if level.rank() > set.MaxLevel.rank() {
			level = set.MaxLevel
		}
		id := ids.New(ids.Inquiry)
		now := tx.NowMicros()
		if err := tx.Q.InsertInquiry(ctx, db.InsertInquiryParams{ID: id, SpaceID: spaceID, UserID: a.UserID, TokenID: a.TokenID, KeyHash: keyHash,
			RequestHash: reqHash, Question: q.Question, Context: q.Context, CorrelationID: q.CorrelationID, AskedLevel: string(q.Level),
			Level: string(level), State: string(Queued), ExpiresAt: tx.Now.Add(time.Duration(set.Limits.OpenMinutes) * time.Minute).UnixMicro(),
			CreatedAt: now, UpdatedAt: now}); err != nil {
			return err
		}
		if row, err = load(ctx, tx, id); err != nil {
			return err
		}
		created = true
		return svc.record(ctx, tx, a.actor(), "inquiry.asked", row, map[string]any{"level": string(level)})
	})
	if err != nil {
		return nil, false, err
	}
	if created {
		svc.Kick()
	}
	return view(row), created, nil
}

// admit counts a new inquiry against the limits. The hourly and daily refusals say about when a place frees up: the time
// is rounded up to a full UTC 10 minutes or hour, so that it shows no single inquiry's moment, which may be another
// asker's.
func admit(ctx context.Context, tx *store.Tx, a Asker, spaceID string, l Limits) error {
	hourAgo, dayAgo := tx.Now.Add(-time.Hour).UnixMicro(), tx.Now.Add(-24*time.Hour).UnixMicro()
	for _, c := range []struct {
		max    int64
		why    string
		count  func() (int64, error)
		window time.Duration // of a count over time
		mark   time.Duration // what the time it makes room is rounded up to
		at     func(place int64) (int64, error)
	}{
		{l.HourlyToken, "too many inquiries in the last hour", func() (int64, error) {
			return tx.Q.CountInquiriesByAskerSince(ctx, db.CountInquiriesByAskerSinceParams{UserID: a.UserID, TokenID: a.TokenID, CreatedAt: hourAgo})
		}, time.Hour, 10 * time.Minute, func(place int64) (int64, error) {
			return tx.Q.GetInquiryCreatedAtByAskerSince(ctx, db.GetInquiryCreatedAtByAskerSinceParams{UserID: a.UserID, TokenID: a.TokenID,
				CreatedAt: hourAgo, Offset: place})
		}},
		{l.Daily, "the space has had its inquiries for the day", func() (int64, error) {
			return tx.Q.CountInquiriesBySpaceSince(ctx, db.CountInquiriesBySpaceSinceParams{SpaceID: spaceID, CreatedAt: dayAgo})
		}, 24 * time.Hour, time.Hour, func(place int64) (int64, error) {
			return tx.Q.GetInquiryCreatedAtBySpaceSince(ctx, db.GetInquiryCreatedAtBySpaceSinceParams{SpaceID: spaceID, CreatedAt: dayAgo, Offset: place})
		}},
		{max: l.DailyTokens, why: "the space's inquiries have used their tokens for the day",
			count: func() (int64, error) { return tokensUsed(ctx, tx, spaceID) }},
		{max: l.Unfinished, why: "too many unfinished inquiries",
			count: func() (int64, error) { return tx.Q.CountUnfinishedInquiries(ctx, spaceID) }},
		{max: l.Held, why: "too many answers are waiting for review",
			count: func() (int64, error) { return tx.Q.CountHeldInquiries(ctx, spaceID) }},
		{max: l.HeldToken, why: "too many answers are waiting for review", count: func() (int64, error) {
			return tx.Q.CountHeldInquiriesByAsker(ctx, db.CountHeldInquiriesByAskerParams{UserID: a.UserID, TokenID: a.TokenID})
		}},
	} {
		n, err := c.count()
		if err != nil {
			return err
		}
		if n < c.max {
			continue
		}
		refused := apperr.New(apperr.CodeRateLimited, "%s", c.why)
		if c.at != nil {
			// The count falls under the limit when this one leaves the window: the oldest, unless the limit was lowered.
			t, err := c.at(n - c.max)
			if err != nil {
				return err
			}
			// The first mark after that time, also when it is on one.
			refused.RetryAfter = micros(t).Add(c.window).Truncate(c.mark).Add(c.mark).Sub(tx.Now)
		}
		return refused
	}
	return nil
}

func own(r db.Inquiry, a Asker, spaceID string) bool {
	return r.SpaceID == spaceID && r.UserID == a.UserID && r.TokenID == a.TokenID
}

// Get returns the asker's own inquiry; any other is not found.
func (svc *Service) Get(ctx context.Context, a Asker, spaceID, id string) (*Inquiry, error) {
	r, err := svc.s.R().GetInquiry(ctx, id)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !own(r, a, spaceID)) {
		return nil, errNotFound
	} else if err != nil {
		return nil, err
	}
	return view(r), nil
}

// Cancel ends the asker's own inquiry, stops its run and closes its review. An ended one stays as it is.
func (svc *Service) Cancel(ctx context.Context, a Asker, spaceID, id string) (*Inquiry, error) {
	var row db.Inquiry
	err := svc.s.W().TxNamed(ctx, "inquiries.cancel", func(tx *store.Tx) error {
		r, err := load(ctx, tx, id)
		if err != nil {
			return err
		}
		if !own(r, a, spaceID) {
			return errNotFound
		}
		if State(r.State).open() {
			if err := svc.end(ctx, tx, a.actor(), &r, Cancelled, "", ""); err != nil {
				return err
			}
		}
		row = r
		return nil
	})
	if err != nil {
		return nil, err
	}
	return view(row), nil
}
