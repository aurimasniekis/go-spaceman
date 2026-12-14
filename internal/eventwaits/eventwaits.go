// Package eventwaits holds what SpaceMan knows of GitHub CI objects and pull requests from the events it receives, so an
// agent can later wait for them instead of polling (ADR-0123). This part records facts and repository coverage only; it
// creates no waits.
package eventwaits

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/events/template"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// Retention of what ingestion records here.
const (
	FactRetention     = 72 * time.Hour
	CoverageRetention = 30 * 24 * time.Hour
	// maxText bounds the free text kept in a fact (workflow name, path, app).
	maxText = 200
)

// The GitHub kinds that have facts.
const (
	KindWorkflowRun       = "workflow_run"
	KindCheckSuite        = "check_suite"
	KindPullRequest       = "pull_request"
	KindPullRequestReview = "pull_request_review"
)

// Delivery outcomes Observe accepts (the values of events.Outcome*; this package cannot import events).
const (
	outcomeAccepted  = "accepted"
	outcomeDuplicate = "duplicate"
	outcomeFiltered  = "filtered"
	outcomeReplayed  = "replayed"
)

// Options configure the service.
type Options struct {
	Clock clock.Clock
	Log   *slog.Logger
}

// Service records facts.
type Service struct {
	s *store.Store
	o Options
}

// New returns the service.
func New(s *store.Store, o Options) *Service {
	if o.Clock == nil {
		o.Clock = clock.System{}
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	return &Service{s: s, o: o}
}

// Observation is one event that reached a subscription and whose delivery is already recorded.
type Observation struct {
	SpaceID        string
	SubscriptionID string
	Event          template.Event
	// Outcome is the delivery outcome: accepted, duplicate, replayed or filtered. Quarantined events are never observed.
	Outcome string
	// InboxItemID is the item of an accepted event; empty for a filtered one.
	InboxItemID string
	// InScope is Bound.InScope for the event: it passed the subscription's repository scope.
	InScope bool
	// AccountWide is Bound.AccountWide: the subscription has no repository or owner filter. Only such subscriptions leave
	// coverage rows (ADR-0123 §4 (3)); a repository- or owner-scoped one proves its scope by its filters.
	AccountWide bool
}

// ghEvent is the part of a go-pulse-github envelope facts read. Every value is untrusted.
type ghEvent struct {
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
	Payload struct {
		WorkflowRun struct {
			ID           json.Number `json:"id"`
			Name         string      `json:"name"`
			Path         string      `json:"path"`
			HeadSHA      string      `json:"head_sha"`
			RunAttempt   int64       `json:"run_attempt"`
			Conclusion   string      `json:"conclusion"`
			HTMLURL      string      `json:"html_url"`
			PullRequests []prRef     `json:"pull_requests"`
		} `json:"workflow_run"`
		CheckSuite struct {
			ID           json.Number `json:"id"`
			HeadSHA      string      `json:"head_sha"`
			Conclusion   string      `json:"conclusion"`
			PullRequests []prRef     `json:"pull_requests"`
			App          struct {
				Slug string `json:"slug"`
			} `json:"app"`
		} `json:"check_suite"`
		PullRequest struct {
			Number  int64  `json:"number"`
			State   string `json:"state"`
			Merged  bool   `json:"merged"`
			HTMLURL string `json:"html_url"`
			Head    struct {
				SHA string `json:"sha"`
			} `json:"head"`
		} `json:"pull_request"`
		Review struct {
			ID      json.Number `json:"id"`
			State   string      `json:"state"`
			HTMLURL string      `json:"html_url"`
		} `json:"review"`
	} `json:"payload"`
}

type prRef struct {
	Number int64 `json:"number"`
}

// fact is what one event says about an object.
type fact struct {
	kind, key, headSHA, name, path, status, conclusion, prState, htmlURL, prs string
	attempt                                                                   int64
}

func statusRank(s string) int {
	switch s {
	case "requested":
		return 0
	case "in_progress":
		return 1
	case "completed":
		return 2
	}
	return 0
}

// subjectParts splits evt.github.<account>.webhook.<event>.<action>.
func subjectParts(subject string) (event, action string, ok bool) {
	p := strings.Split(subject, ".")
	if len(p) != 6 || p[0] != "evt" || p[1] != "github" || p[3] != "webhook" {
		return "", "", false
	}
	return p[4], p[5], true
}

// parse reads the fact an event states, or ok=false for an event that has none (another kind, an action that carries no
// state, an unreadable payload). The subject names the kind and action: it is not payload content.
func parse(e template.Event) (f fact, repo string, ok bool) {
	event, action, ok := subjectParts(e.Subject)
	if !ok {
		return f, "", false
	}
	var g ghEvent
	if err := json.Unmarshal(e.Data, &g); err != nil || g.Repository.FullName == "" {
		return f, "", false
	}
	p := g.Payload
	f.kind = event
	switch event {
	case KindWorkflowRun:
		w := p.WorkflowRun
		if !validStatusAction(action, "requested", "in_progress", "completed") || !validKey(w.ID.String()) {
			return f, "", false
		}
		f.key, f.headSHA, f.name, f.path, f.attempt = w.ID.String(), w.HeadSHA, trunc(w.Name), trunc(w.Path), w.RunAttempt
		f.status, f.conclusion, f.htmlURL, f.prs = action, w.Conclusion, trunc(w.HTMLURL), prNumbers(w.PullRequests)
	case KindCheckSuite:
		c := p.CheckSuite
		if !validStatusAction(action, "requested", "rerequested", "completed") || !validKey(c.ID.String()) {
			return f, "", false
		}
		f.key, f.headSHA, f.name, f.conclusion, f.prs = c.ID.String(), c.HeadSHA, trunc(c.App.Slug), c.Conclusion, prNumbers(c.PullRequests)
		f.status = "requested" // a rerequested suite is a new request: it ranks with requested
		if action == "completed" {
			f.status = "completed"
		}
	case KindPullRequest:
		r := p.PullRequest
		if r.Number <= 0 {
			return f, "", false
		}
		f.key, f.headSHA, f.htmlURL, f.prs = strconv.FormatInt(r.Number, 10), r.Head.SHA, trunc(r.HTMLURL), "["+strconv.FormatInt(r.Number, 10)+"]"
		f.prState = "open"
		if action == "closed" || (action != "reopened" && r.State == "closed") {
			f.prState = "closed"
			if r.Merged {
				f.prState = "merged"
			}
		}
	case KindPullRequestReview:
		r, n := p.Review, p.PullRequest.Number
		if !validKey(r.ID.String()) || n <= 0 {
			return f, "", false
		}
		f.key, f.headSHA, f.status, f.conclusion = r.ID.String(), p.PullRequest.Head.SHA, "completed", strings.ToLower(r.State)
		f.htmlURL, f.prs = trunc(r.HTMLURL), "["+strconv.FormatInt(n, 10)+"]"
	default:
		return f, "", false
	}
	if f.prs == "" {
		f.prs = "[]"
	}
	return f, g.Repository.FullName, true
}

func validStatusAction(action string, allowed ...string) bool {
	for _, a := range allowed {
		if action == a {
			return true
		}
	}
	return false
}

// validKey accepts a non-empty plain decimal object ID.
func validKey(s string) bool {
	return s != "" && len(s) <= 20 && strings.TrimLeft(s, "0123456789") == ""
}

func prNumbers(refs []prRef) string {
	n := []int64{}
	for _, r := range refs {
		if r.Number > 0 && len(n) < 20 {
			n = append(n, r.Number)
		}
	}
	b, _ := json.Marshal(n)
	return string(b)
}

func trunc(s string) string {
	if len(s) <= maxText {
		return s
	}
	s = s[:maxText]
	for !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

// Observe records what an event says about its object (the newest state per object wins, ADR-0123 §7) and the
// repository's coverage. The caller has already recorded the delivery and applied the depth check. Observe is idempotent:
// a redelivery, or a retry after an earlier failure, leaves the same state. It writes nothing for an event outside the
// subscription's repository scope, for a kind that has no fact, or for an outcome other than accepted, duplicate, replayed
// or filtered.
func (svc *Service) Observe(ctx context.Context, o Observation) error {
	switch o.Outcome {
	case outcomeAccepted, outcomeDuplicate, outcomeFiltered, outcomeReplayed:
	default:
		return nil
	}
	if !o.InScope {
		return nil
	}
	f, repo, ok := parse(o.Event)
	if !ok {
		return nil
	}
	return svc.s.W().TxNamed(ctx, "eventwaits.observe", func(tx *store.Tx) error {
		first, err := tx.Q.FirstEventDeliveryAt(ctx, db.FirstEventDeliveryAtParams{EventID: o.Event.ID, SpaceID: o.SpaceID})
		if err != nil {
			return err
		}
		if first == 0 {
			first = tx.NowMicros()
		}
		cur, err := tx.Q.GetEventFact(ctx, db.GetEventFactParams{SpaceID: o.SpaceID, Kind: f.kind, Repository: repo, ObjectKey: f.key})
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return err
		case !newer(f, o.Event.ID, first, cur):
			return svc.coverage(ctx, tx, o, repo)
		}
		if err := tx.Q.UpsertEventFact(ctx, db.UpsertEventFactParams{SpaceID: o.SpaceID, Repository: repo, Kind: f.kind, ObjectKey: f.key,
			HeadSha: f.headSHA, Name: f.name, Path: f.path, PullRequests: f.prs, Status: f.status, Conclusion: f.conclusion, Attempt: f.attempt,
			PrState: f.prState, HtmlUrl: f.htmlURL, SubscriptionID: o.SubscriptionID, EventID: o.Event.ID, InboxItemID: o.InboxItemID, ReceivedAt: first}); err != nil {
			return err
		}
		return svc.coverage(ctx, tx, o, repo)
	})
}

func (svc *Service) coverage(ctx context.Context, tx *store.Tx, o Observation, repo string) error {
	if !o.AccountWide {
		return nil
	}
	return tx.Q.TouchEventWaitCoverage(ctx, db.TouchEventWaitCoverageParams{SpaceID: o.SpaceID, SubscriptionID: o.SubscriptionID, Repository: repo, SeenAt: tx.NowMicros()})
}

// newer reports whether an event's state replaces the stored fact: a higher attempt always does; within an attempt a later
// status does; at an equal (attempt, status) the same event ID (a redelivery) does not, and a different event ID does when
// its first receive time is not before the stored one, so a redelivered older event never replaces a newer one.
func newer(f fact, eventID string, first int64, cur db.EventFact) bool {
	if f.attempt != cur.Attempt {
		return f.attempt > cur.Attempt
	}
	if a, b := statusRank(f.status), statusRank(cur.Status); a != b {
		return a > b
	}
	if eventID == cur.EventID {
		return false
	}
	return first >= cur.ReceivedAt
}

// pruneBatch bounds the rows one retention transaction deletes.
const pruneBatch = 1000

// Prune deletes facts older than FactRetention and coverage older than CoverageRetention, in batches of pruneBatch rows
// per transaction.
func (svc *Service) Prune(ctx context.Context) (facts, coverage int64, err error) {
	now := svc.o.Clock.Now()
	batched := func(name string, cutoff time.Time, del func(tx *store.Tx, cutoff, lim int64) (int64, error)) (total int64, err error) {
		for ctx.Err() == nil {
			var n int64
			if err = svc.s.W().TxNamed(ctx, name, func(tx *store.Tx) (err error) {
				n, err = del(tx, cutoff.UnixMicro(), pruneBatch)
				return err
			}); err != nil {
				return total, err
			}
			total += n
			if n < pruneBatch {
				break
			}
		}
		return total, ctx.Err()
	}
	facts, err = batched("retention.event_facts", now.Add(-FactRetention), func(tx *store.Tx, c, l int64) (int64, error) {
		return tx.Q.PruneEventFacts(ctx, db.PruneEventFactsParams{Cutoff: c, Lim: l})
	})
	if err != nil {
		return facts, 0, err
	}
	coverage, err = batched("retention.event_wait_coverage", now.Add(-CoverageRetention), func(tx *store.Tx, c, l int64) (int64, error) {
		return tx.Q.PruneEventWaitCoverage(ctx, db.PruneEventWaitCoverageParams{Cutoff: c, Lim: l})
	})
	return facts, coverage, err
}
