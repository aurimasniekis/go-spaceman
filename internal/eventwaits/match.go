package eventwaits

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"

	"github.com/aurimasniekis/go-spaceman/internal/events/template"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// Delivery origins (the values of events.Origin*). Only live events and redeliveries count for a forward-only wait.
const (
	originLive       = "live"
	originRedelivery = "redelivery"
)

// successful are the conclusions a CI wait reports as success; every other conclusion is a failure.
var successful = []string{"success", "neutral", "skipped"}

func class(conclusion string) string {
	if slices.Contains(successful, conclusion) {
		return "success"
	}
	return "failure"
}

// linkOf keeps the link of a fact: GitHub's only when it points at GitHub; a GitLab one was checked against its source's
// address when the event was received (internal/webhooks/gitlab).
func linkOf(kind, u string) string {
	if !gitlabKind(kind) {
		return githubURL(u)
	}
	if (strings.HasPrefix(u, "https://") || strings.HasPrefix(u, "http://")) && !strings.ContainsAny(u, " \t\r\n\"<>") {
		return u
	}
	return ""
}

// githubURL keeps a link only when it points at GitHub; anything else is dropped.
func githubURL(u string) string {
	if strings.HasPrefix(u, "https://github.com/") && !strings.ContainsAny(u, " \t\r\n\"<>") {
		return u
	}
	return ""
}

func prList(s string) []int64 {
	var n []int64
	_ = json.Unmarshal([]byte(s), &n)
	return n
}

// seen is a fact as a wait reports it.
func seen(f fact, eventID, subID, itemID string, receivedAt int64) Seen {
	return Seen{Kind: f.kind, ObjectID: f.key, Name: f.name, Path: f.path, HeadSHA: f.headSHA, Attempt: f.attempt, Status: f.status, Conclusion: f.conclusion,
		Source: f.source, PRState: f.prState, HTMLURL: linkOf(f.kind, f.htmlURL), PullRequests: prList(f.prs), EventID: eventID, SubscriptionID: subID, InboxItemID: itemID, ReceivedAt: receivedAt}
}

func factOf(r db.EventFact) fact {
	return fact{source: r.Source, stateAt: r.StateAt, kind: r.Kind, key: r.ObjectKey, headSHA: r.HeadSha, name: r.Name, path: r.Path, status: r.Status, conclusion: r.Conclusion,
		prState: r.PrState, htmlURL: r.HtmlUrl, prs: r.PullRequests, attempt: r.Attempt}
}

// prActionsOf are the wait actions a pull request state satisfies: the event's own action, with closed also meaning
// merged when the pull request was merged. A lookback (action "") answers only the terminal states.
func prActionsOf(action string, f fact) []string {
	switch {
	case action == "closed" || (action == "" && (f.prState == "closed" || f.prState == "merged")):
		if f.prState == "merged" {
			return []string{"closed", "merged"}
		}
		return []string{"closed"}
	case action == "":
		return nil
	}
	return []string{action}
}

// consider evaluates one fact against a wait of a fixed GitHub kind. action is the event's action ("" for a lookback
// over stored facts). It reports whether the wait is resolved (its Outcome is then set) and whether its progress
// changed.
func (w *Wait) consider(f fact, action string, s Seen) (done, changed bool) {
	m := &w.Matcher
	if f.kind != m.Kind {
		return false, false
	}
	if gitlabKind(m.Kind) {
		return w.considerGitLab(f, action, s)
	}
	switch m.Kind {
	case KindWorkflowRun, KindCheckSuite:
		if f.status != "completed" {
			return false, false
		}
		switch {
		case m.RunID != 0:
			if f.key != itoa(m.RunID) {
				return false, false
			}
		case m.HeadSHA != "":
			if !strings.EqualFold(f.headSHA, m.HeadSHA) {
				return false, false
			}
		default:
			if !slices.Contains(prList(f.prs), m.PullRequest) {
				return false, false
			}
		}
		if m.MinAttempt != 0 && f.attempt < m.MinAttempt {
			return false, false
		}
		if a, known := w.AfterAttempts[f.key]; m.Fresh && known && f.attempt <= a {
			return false, false
		}
		if m.App != "" && f.name != m.App {
			return false, false
		}
		if len(m.Workflows) == 0 {
			w.Outcome = Outcome{Result: class(f.conclusion), Runs: []Seen{s}}
			return true, true
		}
		return w.progress(f, s)
	case KindPullRequest:
		if f.key != itoa(m.PullRequest) {
			return false, false
		}
		acts := prActionsOf(action, f)
		for _, a := range m.Actions {
			if slices.Contains(acts, a) {
				w.Outcome = Outcome{Result: a, PullRequest: &s}
				return true, true
			}
		}
	case KindPullRequestReview:
		// Reviews are recorded when edited or dismissed too; only a submitted one counts.
		if action != "submitted" || !slices.Contains(prList(f.prs), m.PullRequest) {
			return false, false
		}
		if len(m.Actions) > 0 && !slices.Contains(m.Actions, f.conclusion) {
			return false, false
		}
		w.Outcome = Outcome{Result: f.conclusion, PullRequest: &s}
		return true, true
	}
	return false, false
}

// unlistedName is how a run that no workflows entry names is shown: its name and file path.
func unlistedName(f fact) string {
	switch {
	case f.name == "" || f.name == f.path:
		return f.path
	case f.path == "":
		return f.name
	}
	return f.name + " (" + f.path + ")"
}

// progress records a completion against the workflows entries it satisfies (§5.4): a path entry names one workflow file;
// a name entry is satisfied by the first run with that name (later runs of the same name only add their path to the
// paths seen). A re-run of the run that satisfied an entry replaces it when its attempt is not older. The wait resolves
// as a failure at the first failing conclusion and as a success when every entry is satisfied.
func (w *Wait) progress(f fact, s Seen) (done, changed bool) {
	p := &w.Progress
	if p.Entries == nil {
		p.Entries = map[string]*Seen{}
	}
	failed := false
	var later []Seen // later failing runs of a path entry, which the outcome names beside the entry's first run
	listed := false
	for _, e := range w.Matcher.Workflows {
		isPath := strings.Contains(e, "/")
		if (isPath && f.path != e) || (!isPath && f.name != e) {
			continue
		}
		listed = true
		if !isPath && f.path != "" && !slices.Contains(p.Paths[e], f.path) {
			if p.Paths == nil {
				p.Paths = map[string][]string{}
			}
			if len(p.Paths[e]) < MaxWorkflows {
				p.Paths[e] = append(p.Paths[e], f.path)
				changed = true
			}
		}
		cur := p.Entries[e]
		if cur != nil && cur.ObjectID != f.key && isPath {
			// A path entry keeps its first run, but any later run of the same file that fails still fails the wait
			// (one file may run for several triggers of the same commit).
			if class(f.conclusion) == "failure" {
				failed = true
				later = append(later, s)
			}
			continue
		}
		if cur != nil && (cur.ObjectID != f.key || cur.Attempt > f.attempt) {
			continue
		}
		if cur == nil || cur.Attempt != s.Attempt || cur.Conclusion != s.Conclusion || cur.EventID != s.EventID {
			c := s
			p.Entries[e] = &c
			changed = true
		}
		failed = failed || class(f.conclusion) == "failure"
	}
	// A finished run that no entry names: a mistyped entry would otherwise show only as a timeout.
	if name := unlistedName(f); !listed && name != "" && len(p.Unlisted) < MaxWorkflows && !slices.Contains(p.Unlisted, name) {
		p.Unlisted = append(p.Unlisted, name)
		changed = true
	}
	out := Outcome{Expected: len(w.Matcher.Workflows)}
	for _, e := range w.Matcher.Workflows {
		if x := p.Entries[e]; x != nil {
			out.Completed++
			out.Runs = append(out.Runs, *x)
		}
	}
	switch {
	case failed:
		out.Result = "failure"
		out.Runs = append(out.Runs, later...)
	case out.Completed == out.Expected:
		out.Result = "success"
	default:
		return false, changed
	}
	w.Outcome = out
	return true, true
}

// lookback answers a new wait from the facts the space holds (§5.3), in the creating transaction, and stores the
// attempts fresh must exceed. It reports whether the wait is already satisfied.
func (svc *Service) lookback(ctx context.Context, tx *store.Tx, w *Wait) (bool, error) {
	m := &w.Matcher
	if !w.Lookback && !m.Fresh {
		return false, nil
	}
	facts, err := tx.Q.ListEventFactsByRepository(ctx, db.ListEventFactsByRepositoryParams{SpaceID: w.SpaceID, Repository: m.Repository, Kind: m.Kind})
	if err != nil {
		return false, err
	}
	if m.Fresh {
		// Every run the matcher already knows has completed, at the attempt it knows; an attempt still requested or
		// underway is not known yet, so its completion counts (a check suite has no attempt: fresh only drops the
		// lookback and cuts by receive time there).
		if m.Kind == KindWorkflowRun || m.Kind == KindGitLabPipeline {
			for _, r := range facts {
				f := factOf(r)
				if f.status != "completed" || f.source != m.Source {
					continue
				}
				if (m.RunID != 0 && f.key == itoa(m.RunID)) || (m.HeadSHA != "" && strings.EqualFold(f.headSHA, m.HeadSHA)) ||
					(m.PullRequest != 0 && slices.Contains(prList(f.prs), m.PullRequest)) ||
					(m.PipelineID != 0 && f.key == itoa(m.PipelineID)) || (m.MergeRequest != 0 && slices.Contains(prList(f.prs), m.MergeRequest)) {
					w.AfterAttempts[f.key] = f.attempt
					if m.Kind == KindGitLabPipeline {
						if w.Progress.Finished == nil {
							w.Progress.Finished = map[string]int64{}
						}
						w.Progress.Finished[f.key] = f.stateAt
					}
				}
			}
		}
		return false, nil
	}
	for _, r := range facts {
		// Only the waited merge request is looked up in the queue: a lookup per closed one holds the write lock too long.
		if m.Kind == KindGitLabMergeRequest && r.ObjectKey != itoa(m.MergeRequest) {
			continue
		}
		if undone, err := closeUndone(ctx, tx, w.SpaceID, factOf(r), m.Repository, r.ReceivedAt); err != nil {
			return false, err
		} else if undone {
			continue
		}
		if done, _ := w.consider(factOf(r), "", seen(factOf(r), r.EventID, r.SubscriptionID, r.InboxItemID, r.ReceivedAt)); done {
			return true, nil
		}
	}
	return false, nil
}

// closeUndone reports whether a GitLab merge request's closing, received at, no longer holds: a later reopening of it
// waits for delivery. A merge can't be undone.
func closeUndone(ctx context.Context, tx *store.Tx, spaceID string, f fact, repo string, at int64) (bool, error) {
	if f.kind != KindGitLabMergeRequest || f.prState != "closed" {
		return false, nil
	}
	n, err := strconv.ParseInt(f.key, 10, 64)
	if err != nil {
		return false, err
	}
	queued, err := tx.Q.HasQueuedMergeRequestReopen(ctx, db.HasQueuedMergeRequestReopenParams{SpaceID: spaceID, SourceKey: f.source, ProjectPath: repo, After: at, Number: n})
	return queued, err
}

// event is what Observe knows of the delivered event.
type event struct {
	o      Observation
	first  int64 // its first delivery to the space (central's clock)
	action string
	// stale: the fact is not newer than the stored one, so the state it names is not the object's.
	stale bool
}

// counts reports whether an event may resolve the wait by time and origin: a forward-only wait counts only events first
// received at or after its creation, live or redelivered (never a replay or a reprocessing).
func (e event) counts(w *Wait) bool {
	if !w.Matcher.forwardOnly() {
		return true
	}
	return e.first >= w.CreatedAt.UnixMicro() && (e.o.Origin == "" || e.o.Origin == originLive || e.o.Origin == originRedelivery)
}

// matchFact offers a fact the event just wrote to the space's open waits of its repository and kind.
func (svc *Service) matchFact(ctx context.Context, tx *store.Tx, e event, f fact, repo string) error {
	rows, err := tx.Q.ListOpenEventWaitsFor(ctx, db.ListOpenEventWaitsForParams{SpaceID: e.o.SpaceID, Repository: strings.ToLower(repo), Kind: f.kind})
	if err != nil {
		return err
	}
	s := seen(f, e.o.Event.ID, e.o.SubscriptionID, e.o.InboxItemID, e.first)
	if e.stale {
		f.prState = ""
	}
	for _, r := range rows {
		w, err := fromRow(r)
		if err != nil {
			if _, err := svc.resolveError(ctx, tx, w, err); err != nil {
				return err
			}
			continue
		}
		action := e.action
		if !e.counts(w) {
			// A GitLab merge request that is merged or closed stays so, however long its event waited for delivery: the
			// state answers as it does in the lookback, the action does not.
			if f.kind != KindGitLabMergeRequest {
				continue
			}
			action = ""
			if undone, err := closeUndone(ctx, tx, w.SpaceID, f, repo, e.first); err != nil {
				return err
			} else if undone {
				continue
			}
		}
		done, changed := w.consider(f, action, s)
		switch {
		case done:
			if _, err := svc.resolve(ctx, tx, w, StateMatched, "", systemActor); err != nil {
				return err
			}
		case changed:
			n, err := tx.Q.UpdateEventWaitProgress(ctx, db.UpdateEventWaitProgressParams{ProgressJson: mustJSON(w.Progress), ID: w.ID, Version: w.Version})
			if err != nil {
				return err
			}
			if n == 1 {
				if err := svc.record(ctx, tx, w.SpaceID, w.ID, w.Version+1); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// matchEvent offers an accepted event to the space's open event-kind waits (§5.1): its subject and the wait's filters.
func (svc *Service) matchEvent(ctx context.Context, tx *store.Tx, e event, rows []db.EventWait) error {
	name := ""
	for _, r := range rows {
		w, err := fromRow(r)
		if err != nil {
			if _, err := svc.resolveError(ctx, tx, w, err); err != nil {
				return err
			}
			continue
		}
		if !e.counts(w) || !SubjectMatches(w.Matcher.Subject, e.o.Event.Subject) || !template.FiltersMatch(e.o.Event, w.Matcher.Filters) {
			continue
		}
		if name == "" {
			if s, err := tx.Q.GetEventSubscription(ctx, e.o.SubscriptionID); err == nil {
				name = s.Name
			}
		}
		w.Outcome = Outcome{Event: &EventSeen{SubscriptionID: e.o.SubscriptionID, Subscription: name, Subject: e.o.Event.Subject, EventID: e.o.Event.ID,
			InboxItemID: e.o.InboxItemID, ReceivedAt: e.first}}
		if _, err := svc.resolve(ctx, tx, w, StateMatched, "", systemActor); err != nil {
			return err
		}
	}
	return nil
}
