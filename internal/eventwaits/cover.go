package eventwaits

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/events/template"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// cover is which enabled subscriptions of a space deliver what a matcher needs (ADR-0123 §4).
type cover struct {
	ids, names []string
	// could names the subscriptions on a needed subject whose repository scope does not (or not yet) admit the repository.
	could []string
	// disabled names the subscriptions on a needed subject whose webhook source is disabled.
	disabled []string
	// missing are the needed subjects no covering subscription delivers.
	missing []string
	// sources are the webhook sources of the covering subscriptions (GitLab kinds), sorted.
	sources []string
}

func (c cover) ok() bool { return len(c.ids) > 0 && len(c.missing) == 0 }

// bindSubscription binds a subscription's definition (custom, or its template version) with its variables.
func bindSubscription(ctx context.Context, q *db.Queries, s db.EventSubscription) (*template.Bound, error) {
	var def template.Definition
	if s.CustomJson.Valid {
		if err := json.Unmarshal([]byte(s.CustomJson.String), &def); err != nil {
			return nil, err
		}
	} else {
		v, err := q.GetEventTemplateVersion(ctx, s.TemplateVersionID.String)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(v.DefinitionJson), &def); err != nil {
			return nil, err
		}
	}
	vars := map[string]string{}
	_ = json.Unmarshal([]byte(s.VarsJson), &vars)
	return def.Bind(vars)
}

// cover computes which enabled subscriptions of the space cover the matcher: their effective subject can deliver a
// needed subject (NATS wildcard rules), and, for the GitHub kinds, their repository scope admits the repository
// (Bound.Admits), or they are account-wide (Bound.AccountWide, the definition ingestion uses for evidence) and have
// delivered an event of the repository within CoverageRetention. The event kind needs the subject only. For the GitLab
// kinds the subscription's source must also let the space see the project (Options.GitLabVisible), and a filter on a
// group's path names the projects below it.
func (svc *Service) cover(ctx context.Context, q *db.Queries, spaceID string, m *Matcher, now time.Time) (cover, error) {
	var c cover
	subs, err := q.ListEventSubscriptionsBySpace(ctx, spaceID)
	if err != nil {
		return c, err
	}
	need := m.subjects()
	got := map[string]bool{}
	for _, s := range subs {
		if s.Enabled != 1 {
			continue
		}
		b, err := bindSubscription(ctx, q, s)
		if err != nil {
			continue // a subscription that no longer binds delivers nothing (its events are quarantined)
		}
		if m.Kind == KindEvent && b.Def.FactsOnly {
			continue // the event kind takes accepted deliveries only, and a facts-only subscription accepts none
		}
		var hits []string
		for _, n := range need {
			if intersect(b.Subject, n) {
				hits = append(hits, n)
			}
		}
		if len(hits) == 0 {
			continue
		}
		source := ""
		if gitlabKind(m.Kind) {
			// Fail closed: without the check no subscription covers.
			if svc.o.GitLabSource != nil {
				if source, err = svc.o.GitLabSource(ctx, q, s.ConnectionID, spaceID, m.Repository); err != nil {
					return c, err
				}
			}
			if source == "" || (m.Source != "" && source != m.Source) {
				c.could = append(c.could, s.Name)
				continue
			}
		}
		if svc.o.SourceDisabled != nil {
			off, err := svc.o.SourceDisabled(ctx, q, s.ConnectionID)
			if err != nil {
				return c, err
			}
			if off {
				c.disabled = append(c.disabled, s.Name)
				continue
			}
		}
		if m.Kind != KindEvent {
			ok, err := admits(ctx, q, spaceID, s.ID, b, m.Repository, source, now)
			if err != nil {
				return c, err
			}
			if !ok {
				c.could = append(c.could, s.Name)
				continue
			}
		}
		c.ids, c.names = append(c.ids, s.ID), append(c.names, s.Name)
		if source != "" && !slices.Contains(c.sources, source) {
			c.sources = append(c.sources, source)
			slices.Sort(c.sources)
		}
		for _, h := range hits {
			got[h] = true
		}
	}
	for _, n := range need {
		if !got[n] {
			c.missing = append(c.missing, n)
		}
	}
	return c, nil
}

// source is the webhook source of a GitLab subscription, else "": only then does a group's path name its projects.
func admits(ctx context.Context, q *db.Queries, spaceID, subID string, b *template.Bound, repo, source string, now time.Time) (bool, error) {
	if b.Admits(repo) || (source != "" && b.AdmitsBelow(repo)) {
		return true, nil
	}
	if !b.AccountWide() {
		return false, nil
	}
	seen, err := q.GetEventWaitCoverage(ctx, db.GetEventWaitCoverageParams{SpaceID: spaceID, SubscriptionID: subID, Repository: repo, Source: source})
	if err != nil {
		return false, err
	}
	return seen > 0 && seen >= now.Add(-CoverageRetention).UnixMicro(), nil
}

// suggestion names the built-in template that delivers a kind.
var suggestion = map[string]string{
	KindWorkflowRun:       "a github-workflow-run or github-workflow-run-progress subscription for this repository, or check CI yourself",
	KindCheckSuite:        "a github-check-suite subscription for this repository, or check CI yourself",
	KindPullRequest:       "a github-pull-request subscription for this repository, or check the pull request yourself",
	KindPullRequestReview: "a github-pr-review subscription for this repository, or check the pull request yourself",
	KindEvent:             "a subscription on this subject, or check it yourself",

	KindGitLabPipeline:     "a gitlab-pipeline subscription for this project, or check the pipeline yourself",
	KindGitLabMergeRequest: "a gitlab-merge-request subscription for this project, or check the merge request yourself",
}

// what says, in the refusal, what the space does not receive and what the agent could not be told.
func (m *Matcher) what(c cover) string {
	switch m.Kind {
	case KindEvent:
		return fmt.Sprintf("no events on %s, so SpaceMan cannot tell you when one arrives", m.Subject)
	case KindPullRequest, KindPullRequestReview, KindGitLabMergeRequest:
		var ev []string
		for _, s := range c.missing {
			p := strings.Split(s, ".")
			ev = append(ev, p[len(p)-2]+"."+p[len(p)-1])
		}
		if len(ev) == 0 {
			for _, s := range m.subjects() {
				p := strings.Split(s, ".")
				ev = append(ev, p[len(p)-2]+"."+p[len(p)-1])
			}
		}
		return fmt.Sprintf("no %s events for %s, so SpaceMan cannot tell you when it happens", strings.Join(ev, ", "), m.Repository)
	}
	return fmt.Sprintf("no %s events for %s, so SpaceMan cannot tell you when it finishes", m.Kind, m.Repository)
}

func notCovered(m *Matcher, c cover) error {
	if len(c.disabled) > 0 {
		return errPrecondition("The webhook source behind %s is disabled, so nothing arrives and SpaceMan cannot tell you. "+
			"Ask a person through spaceman_human_ask for an installation administrator to enable it, or check yourself.", strings.Join(c.disabled, ", "))
	}
	could := "none"
	if len(c.could) > 0 {
		why := "their repository scope does not name it, and no event of it arrived through them in the last 30 days"
		if gitlabKind(m.Kind) {
			why = "their scope does not name the project and no event of it arrived through them in the last 30 days, or their source does not show it to this space"
		}
		could = strings.Join(c.could, ", ") + " (" + why + ")"
	}
	return errPrecondition("This space receives %s. Subscriptions that could: %s. Ask control (or a person through spaceman_human_ask) to add %s.",
		m.what(c), could, suggestion[m.Kind])
}

// Reasons a covering subscription went away (end_reason of an uncovered wait).
const (
	ReasonSubscriptionDisabled = "subscription_disabled"
	ReasonSubscriptionDeleted  = "subscription_deleted"
	ReasonSubscriptionChanged  = "subscription_changed"
)

// CoverageChange describes a write that may have taken a subscription's coverage away.
type CoverageChange struct {
	SpaceID        string
	SubscriptionID string
	// Name is the subscription's name, for the result.
	Name string
	// Reason is ReasonSubscriptionDisabled, ReasonSubscriptionDeleted or ReasonSubscriptionChanged.
	Reason string
	// Rescoped: the subscription was deleted or its subject changed, so the repositories it delivered before are no
	// evidence for it any more; its coverage rows are deleted.
	Rescoped bool
	// Source: not the subscription changed, but the webhook source that delivers to it.
	Source bool
}

// RecheckCoverage runs inside the write transaction that disabled, deleted or changed a subscription (UpdateSubscription,
// DeleteSubscription, a template publish's moveFollowers), after the subscription row is written (decision B). Every
// open wait of the space that the subscription covered is checked again against the space's enabled subscriptions: a
// wait still covered keeps waiting (its covered_by is updated), one no longer covered resolves as uncovered.
func (svc *Service) RecheckCoverage(ctx context.Context, tx *store.Tx, ch CoverageChange) error {
	if ch.Rescoped {
		if err := tx.Q.DeleteEventWaitCoverageOf(ctx, db.DeleteEventWaitCoverageOfParams{SpaceID: ch.SpaceID, SubscriptionID: ch.SubscriptionID}); err != nil {
			return err
		}
	}
	rows, err := tx.Q.ListOpenEventWaitsOfSpace(ctx, ch.SpaceID)
	if err != nil {
		return err
	}
	for _, r := range rows {
		var ids []string
		_ = json.Unmarshal([]byte(r.CoveredBy), &ids)
		if !slices.Contains(ids, ch.SubscriptionID) {
			continue
		}
		w, err := fromRow(r)
		if err != nil {
			if _, err := svc.resolveError(ctx, tx, w, err); err != nil {
				return err
			}
			continue
		}
		c, err := svc.cover(ctx, tx.Q, ch.SpaceID, &w.Matcher, tx.Now)
		if err != nil {
			return err
		}
		if !c.ok() {
			how := map[string]string{ReasonSubscriptionDisabled: "disabled", ReasonSubscriptionDeleted: "deleted"}[ch.Reason]
			if how == "" {
				how = "changed"
			}
			what := fmt.Sprintf("The subscription %q that delivered these events was %s", ch.Name, how)
			if ch.Source {
				what = fmt.Sprintf("The webhook source behind the subscription %q was disabled or no longer shows this project", ch.Name)
			}
			w.Outcome = Outcome{Subscriptions: []string{ch.Name}, Reason: what + "; SpaceMan can no longer tell you. Check it yourself or ask control."}
			if _, err := svc.resolve(ctx, tx, w, StateUncovered, ch.Reason, systemActor); err != nil {
				return err
			}
			continue
		}
		if slices.Equal(c.ids, ids) {
			continue
		}
		n, err := tx.Q.UpdateEventWaitCoveredBy(ctx, db.UpdateEventWaitCoveredByParams{CoveredBy: mustJSON(c.ids), ID: w.ID, Version: w.Version})
		if err != nil {
			return err
		}
		if n == 1 {
			if err := svc.record(ctx, tx, w.SpaceID, w.ID, w.Version+1); err != nil {
				return err
			}
		}
	}
	return nil
}

var errNoMatcher = errors.New("the stored matcher cannot be read")
