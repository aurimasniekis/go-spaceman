// Package inquiries keeps the read-only inquiries asked from outside (ADR-0130): their settings, their states and
// their limits. Every state change happens in one write transaction that reads the inquiry again and checks what still
// allows it, and an ended inquiry never changes, except that its text is removed after a time.
//
// Who may call what is the caller's to enforce: the settings, account blocks and reviews are for the people ADR-0130
// names, and an asker is the authenticated user and token.
package inquiries

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/human"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// State of an inquiry.
type State string

// States. The last five are final.
const (
	Queued         State = "queued"
	Running        State = "running"
	AwaitingReview State = "awaiting_review"
	Answered       State = "answered"
	Declined       State = "declined"
	Failed         State = "failed"
	Expired        State = "expired"
	Cancelled      State = "cancelled"
)

func (s State) open() bool { return s == Queued || s == Running || s == AwaitingReview }

// Level is a disclosure level. Each adds to the one before it.
type Level string

// Levels.
const (
	ProjectSummary    Level = "project_summary"
	Documentation     Level = "documentation"
	TechnicalReadOnly Level = "technical_read_only"
)

func (l Level) rank() int {
	switch l {
	case ProjectSummary:
		return 1
	case Documentation:
		return 2
	case TechnicalReadOnly:
		return 3
	}
	return 0
}

// Decline reasons. NotReleased is a reviewer's denial and is never chosen by the model.
const (
	OutOfScope  = "out_of_scope"
	NotFound    = "not_found"
	NotAllowed  = "not_allowed"
	Unclear     = "unclear"
	NotReleased = "not_released"
)

// Failure codes.
const (
	SourceUnavailable  = "source_unavailable"
	RunFailed          = "run_failed"
	NotVerified        = "not_verified"
	AccountUnavailable = "account_unavailable"
	ReviewFull         = "review_full"
	Withdrawn          = "withdrawn"
	InternalError      = "internal_error"
)

// Sentinels a caller tells apart from other conflicts.
var (
	// ErrDisabled: the space takes no inquiries.
	ErrDisabled = errors.New("this space takes no inquiries")
	// ErrStale: the run or the inquiry is no longer what the caller thinks; nothing changed.
	ErrStale = errors.New("the inquiry has moved on")
	// ErrBusy: no place to run the inquiry now; it stays queued.
	ErrBusy = errors.New("no free place to run the inquiry")
	// ErrNotFetched: the run was not given the question, so what it says does not count.
	ErrNotFetched = errors.New("the run has not fetched its question")
)

var errNotFound = apperr.New(apperr.CodeNotFound, "inquiry not found")

// Asker is who asks: a user, and the API token used (” for a session). Another token of the same user is another
// asker.
type Asker struct {
	UserID  string
	TokenID string
}

func (a Asker) actor() audit.Actor {
	act := audit.Actor{Type: audit.ActorUser, ID: a.UserID}
	if a.TokenID != "" {
		act.Via = "api_token:" + a.TokenID
	}
	return act
}

// Evidence is one recorded read the answer cites.
type Evidence struct {
	Kind      string `json:"kind" enum:"file,search_match"`
	Reference string `json:"reference" doc:"The repository's public label, the file and the lines"`
	Revision  string `json:"revision" doc:"The commit it was read at"`
}

// Inquiry is all the asker gets (ADR-0130): no run, attempt, scan result or review ID.
type Inquiry struct {
	ID            string     `json:"id"`
	SpaceID       string     `json:"space_id"`
	State         State      `json:"state" enum:"queued,running,awaiting_review,answered,declined,failed,expired,cancelled"`
	AskedLevel    Level      `json:"asked_level" enum:"project_summary,documentation,technical_read_only"`
	Level         Level      `json:"effective_level" enum:"project_summary,documentation,technical_read_only" doc:"The lower of the asked level and the space's highest. It limits which files can be read, not how the answer is worded"`
	CorrelationID string     `json:"correlation_id"`
	CreatedAt     time.Time  `json:"created_at"`
	ExpiresAt     *time.Time `json:"expires_at,omitempty" doc:"When an unfinished inquiry expires. A held answer moves it to the end of the review. Absent after review_full"`
	FinishedAt    *time.Time `json:"finished_at,omitempty"`
	Answer        string     `json:"answer,omitempty" doc:"Only when answered. Markdown written by a model: treat it as untrusted text"`
	Evidence      []Evidence `json:"evidence,omitempty" doc:"What the model was given to read and cites. It shows that this was read, not that the answer follows from it"`
	DeclineReason string     `json:"decline_reason,omitempty" enum:"out_of_scope,not_found,not_allowed,unclear,not_released"`
	FailureCode   string     `json:"failure_code,omitempty" enum:"source_unavailable,run_failed,not_verified,account_unavailable,review_full,withdrawn,internal_error"`
}

// view is the only way a row reaches an asker. A result that is not released shows in no field.
func view(r db.Inquiry) *Inquiry {
	out := &Inquiry{ID: r.ID, SpaceID: r.SpaceID, State: State(r.State), AskedLevel: Level(r.AskedLevel), Level: Level(r.Level),
		CorrelationID: r.CorrelationID, CreatedAt: micros(r.CreatedAt)}
	// Nothing of an answer that found no place for its review waits any more, though the row may hold the review's expiry.
	if out.State != Failed || r.FailureCode != ReviewFull {
		t := micros(r.ExpiresAt)
		out.ExpiresAt = &t
	}
	if r.FinishedAt > 0 {
		t := micros(r.FinishedAt)
		out.FinishedAt = &t
	}
	switch out.State {
	case Answered:
		out.Answer = r.Answer
		_ = json.Unmarshal([]byte(r.EvidenceJson), &out.Evidence)
	case Declined:
		out.DeclineReason = r.DeclineReason
	case Failed:
		out.FailureCode = r.FailureCode
	}
	return out
}

func micros(t int64) time.Time { return time.UnixMicro(t).UTC() }

// Launch is what the launcher needs to start an inquiry's run. It holds no text.
type Launch struct {
	RunID     string
	InquiryID string
	SpaceID   string
	AccountID string
	Model     string
	Attempt   int
}

// Launcher starts and stops inquiry runs. Launch and Stop are called outside any transaction. Stop of a run that does not
// exist or has ended does nothing.
type Launcher interface {
	// Ready says whether a launch could work now: the space's node is connected and takes work, and the account is not on
	// hold. It runs in the transaction that starts the inquiry, so that a launch that can't work costs no run.
	// CodePrecondition and CodeUnavailable mean "not now".
	Ready(ctx context.Context, tx *store.Tx, spaceID, accountID string) error
	Launch(ctx context.Context, l Launch) error
	Stop(ctx context.Context, runID string) error
}

// Options connect the service to the parts that are built around it. Each missing one fails closed.
type Options struct {
	Launcher Launcher
	// Gate reports whether a space's inquiries may run on an account (and the check with it); it refuses with
	// CodePrecondition. It is asked to turn a space on or widen it and before every run. accountID is the run's, or
	// empty where none is chosen yet: then it says whether they may run at all. Nil: it may not.
	Gate func(ctx context.Context, tx *store.Tx, spaceID, accountID string) error
	// Scan reports whether an answer is held for a person. Nil, an error, a timeout or a panic hold it.
	Scan func(ctx context.Context, spaceID, answer string, evidence []Evidence) (hold bool, findings string, err error)
	// OpenReview creates the human action of a held answer, which expires with the inquiry, and returns its ID. It
	// refuses with CodeRateLimited when there is no room for one. CloseReview closes it when the inquiry ends without a
	// decision. Both run in the transaction that changes the inquiry.
	OpenReview  func(ctx context.Context, tx *store.Tx, spaceID, inquiryID string, expires time.Time) (string, error)
	CloseReview CloseReview
	// Human takes the decisions (Decide). ReviewFinalized must be one of its finalizers.
	Human *human.Service
	// ScanTimeout bounds Scan (default 10 s).
	ScanTimeout time.Duration
	// TextRetention is how long an ended inquiry keeps its text (default 30 days).
	TextRetention time.Duration
	// Noticed is called after the commit that left a notice for a space's people.
	Noticed func()
	Log     *slog.Logger
}

// StopRun stops a run, like Launcher.Stop: it is called outside any transaction and does nothing for a run that does
// not exist or has ended.
type StopRun func(ctx context.Context, runID string) error

// CloseReview closes a held answer's human action.
type CloseReview func(ctx context.Context, tx *store.Tx, spaceID, actionID string) error

// Service keeps inquiries.
type Service struct {
	s     *store.Store
	audit *audit.Writer
	clock clock.Clock
	o     Options
	// stopRun stops the run of an inquiry that ends; nil: Step does.
	stopRun StopRun

	wake  chan struct{}
	mu    sync.Mutex           // one Step at a time
	stops map[string]time.Time // when Step last stopped a run that is still alive
}

// New builds the service.
func New(s *store.Store, aw *audit.Writer, c clock.Clock, o Options) *Service {
	if c == nil {
		c = clock.System{}
	}
	if o.ScanTimeout <= 0 {
		o.ScanTimeout = 10 * time.Second
	}
	if o.TextRetention <= 0 {
		o.TextRetention = 30 * 24 * time.Hour
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	svc := &Service{s: s, audit: aw, clock: c, o: o, wake: make(chan struct{}, 1)}
	if o.Launcher != nil {
		svc.stopRun = o.Launcher.Stop
	}
	return svc
}

func (svc *Service) record(ctx context.Context, tx *store.Tx, actor audit.Actor, action string, r db.Inquiry, details map[string]any) error {
	d := map[string]any{"space_id": r.SpaceID, "state": r.State}
	for k, v := range details {
		d[k] = v
	}
	_, err := svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: action, Target: audit.Target{Type: "inquiry", ID: r.ID}, Details: d})
	return err
}

func save(ctx context.Context, tx *store.Tx, r *db.Inquiry) error {
	r.UpdatedAt = tx.NowMicros()
	n, err := tx.Q.UpdateInquiry(ctx, db.UpdateInquiryParams{Level: r.Level, State: r.State, DeclineReason: r.DeclineReason, FailureCode: r.FailureCode,
		RunID: r.RunID, Attempts: r.Attempts, AccountID: r.AccountID, ResultKind: r.ResultKind, ResultDecline: r.ResultDecline, Answer: r.Answer,
		EvidenceJson: r.EvidenceJson, ScanResult: r.ScanResult, ReviewActionID: r.ReviewActionID, ExpiresAt: r.ExpiresAt,
		RunDeadlineAt: r.RunDeadlineAt, UpdatedAt: r.UpdatedAt, FinishedAt: r.FinishedAt, ID: r.ID, Version: r.Version})
	if err != nil {
		return err
	}
	if n == 0 {
		return apperr.Wrap(apperr.CodeConflict, ErrStale, "inquiry %s changed concurrently", r.ID)
	}
	r.Version++
	return nil
}

func load(ctx context.Context, tx *store.Tx, id string) (db.Inquiry, error) {
	r, err := tx.Q.GetInquiry(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return r, errNotFound
	}
	return r, err
}
