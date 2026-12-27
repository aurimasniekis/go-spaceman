package events

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// What the API reads of webhook sources (ADR-0129, GL-T6). Nothing here authorizes: the API does.

// SpaceWebhookSource is a webhook source as a space that may use it sees it: never with the hook ID. Of an installation
// source the space sees what it needs to subscribe and its own grants, and nothing that tells of the source's events or
// of other spaces.
type SpaceWebhookSource struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// SourceKey is the source's part of an event's subject: evt.gitlab.<source_key>.webhook.<event>.<action>.
	SourceKey string `json:"source_key"`
	GitLabURL string `json:"gitlab_url"`
	Enabled   bool   `json:"enabled"`
	// DisabledReason says why SpaceMan itself disabled the source; empty when it did not.
	DisabledReason string `json:"disabled_reason,omitempty"`
	Owned          bool   `json:"owned" doc:"The space's own source; false: an installation source the space has a grant on"`
	// Grants are the space's, on an installation source.
	Grants []SpaceWebhookGrant `json:"grants,omitempty"`

	// Of the space's own source only.
	AuthMode            string     `json:"auth_mode,omitempty" enum:"signing,secret_token"`
	AllowedProjects     []string   `json:"allowed_projects,omitempty"`
	AllowedAddresses    []string   `json:"allowed_addresses,omitempty"`
	SecretSetAt         *time.Time `json:"secret_set_at,omitempty"`
	PreviousSecretUntil *time.Time `json:"previous_secret_until,omitempty"`
	LastEventAt         *time.Time `json:"last_event_at,omitempty"`
}

// SpaceWebhookGrant is a project or group of an installation source granted to the space.
type SpaceWebhookGrant struct {
	Path      string `json:"path"`
	ProjectID int64  `json:"project_id,omitempty"`
}

// WebhookDelivery is one accepted message, without its content.
type WebhookDelivery struct {
	ID           string    `json:"id"`
	ReceivedAt   time.Time `json:"received_at"`
	Event        string    `json:"event"`
	Action       string    `json:"action,omitempty"`
	Project      string    `json:"project,omitempty"`
	ProjectID    int64     `json:"project_id,omitempty"`
	Confidential bool      `json:"confidential"`
	Unmatched    bool      `json:"unmatched" doc:"No grant covered the project when it was received"`
	Waiting      int64     `json:"waiting" doc:"Subscriptions it waits for (0 in the list of unmatched events)"`
	Done         int64     `json:"done" doc:"Subscriptions that handled it"`
	Expired      int64     `json:"expired" doc:"Subscriptions for which it expired unhandled: over a budget, older than 7 days or dropped from quarantine over a limit"`
}

// WebhookSubscriptionState is what a subscription on a webhook source says about that source. It tells of no event.
type WebhookSubscriptionState struct {
	Access bool `json:"access" doc:"false: the space may not use the source any more (no grant), so the subscription receives nothing"`
	// The counts are left out without access.
	Waiting       int64      `json:"waiting" doc:"Events waiting to be processed"`
	Expired       int64      `json:"expired" doc:"Events that expired unprocessed (over a budget, older than 7 days or dropped from quarantine over a limit), as far as their records are kept"`
	LastExpiredAt *time.Time `json:"last_expired_at,omitempty"`
}

// ListWebhookSourcesForSpace returns the sources the space may use: its own and the installation sources it has a grant on.
func (svc *Service) ListWebhookSourcesForSpace(ctx context.Context, spaceID string) ([]*SpaceWebhookSource, error) {
	own, err := svc.s.R().ListWebhookSourcesOfSpace(ctx, sql.NullString{String: spaceID, Valid: true})
	if err != nil {
		return nil, err
	}
	granted, err := svc.s.R().ListWebhookGrantedSourceIDs(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(own)+len(granted))
	for _, r := range own {
		ids = append(ids, r.ID)
	}
	ids = append(ids, granted...)
	out := make([]*SpaceWebhookSource, 0, len(ids))
	for _, id := range ids {
		s, err := svc.WebhookSourceForSpace(ctx, spaceID, id)
		if apperr.CodeOf(err) == apperr.CodeNotFound {
			continue // gone or revoked meanwhile
		} else if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

// WebhookSourceForSpace returns one source the space may use. Another space's source, one without a grant and a missing
// one are all "not found".
func (svc *Service) WebhookSourceForSpace(ctx context.Context, spaceID, id string) (*SpaceWebhookSource, error) {
	q := svc.s.R()
	scope, err := WebhookAccess(ctx, q, id, spaceID)
	if err != nil {
		return nil, err
	}
	s, err := svc.readWebhookSource(ctx, q, id)
	if err != nil {
		return nil, err
	}
	out := &SpaceWebhookSource{ID: s.ID, Name: s.Name, SourceKey: s.SourceKey, GitLabURL: s.GitLabURL, Enabled: s.Enabled, DisabledReason: s.DisabledReason,
		Owned: s.SpaceID != ""}
	if out.Owned {
		out.AuthMode, out.AllowedProjects, out.AllowedAddresses = s.AuthMode, s.AllowedProjects, s.AllowedAddresses
		out.SecretSetAt, out.PreviousSecretUntil = &s.SecretSetAt, s.PreviousSecretUntil
		// Not the source's own time, which confidential events and projects outside the list move too.
		if out.LastEventAt, err = svc.spaceLastEvent(ctx, id, scope); err != nil {
			return nil, err
		}
		return out, nil
	}
	rows, err := q.ListWebhookGrantsOfSpace(ctx, db.ListWebhookGrantsOfSpaceParams{ConnectionID: id, SpaceID: spaceID})
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		out.Grants = append(out.Grants, SpaceWebhookGrant{Path: r.Path, ProjectID: r.ProjectID.Int64})
	}
	return out, nil
}

// spaceLastEvent returns when the space's own source last had an event that is not confidential of a project the scope
// covers; nil: none. It looks up the allowed-projects list's entries, so it does not get slower with the messages.
func (svc *Service) spaceLastEvent(ctx context.Context, sourceID string, scope *WebhookScope) (*time.Time, error) {
	q := svc.s.R()
	var last int64
	if len(scope.allowed) == 0 {
		var err error
		if last, err = q.GetWebhookLastEvent(ctx, sourceID); err != nil {
			return nil, err
		}
	}
	for _, p := range scope.allowed {
		path := strings.Join(p.segments, "/")
		var at int64
		var err error
		if p.group {
			at, err = q.GetWebhookGroupLastEvent(ctx, db.GetWebhookGroupLastEventParams{ConnectionID: sourceID, FromPath: path + "/", ToPath: path + "0"})
		} else {
			at, err = q.GetWebhookProjectLastEvent(ctx, db.GetWebhookProjectLastEventParams{ConnectionID: sourceID, ProjectPath: path})
		}
		if err != nil {
			return nil, err
		}
		last = max(last, at)
	}
	if last == 0 {
		return nil, nil
	}
	t := fromMicros(last)
	return &t, nil
}

// ListWebhookDeliveries returns a source's newest messages, for installation administrators. unmatched lists only those
// no grant covered.
func (svc *Service) ListWebhookDeliveries(ctx context.Context, sourceID string, unmatched bool, limit int) ([]*WebhookDelivery, error) {
	if _, err := svc.GetWebhookSource(ctx, sourceID); err != nil {
		return nil, err
	}
	out := []*WebhookDelivery{}
	if unmatched {
		rows, err := svc.s.R().ListUnmatchedWebhookDeliveries(ctx, db.ListUnmatchedWebhookDeliveriesParams{ConnectionID: sourceID, Batch: int64(limit)})
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			out = append(out, &WebhookDelivery{ID: r.ID, ReceivedAt: fromMicros(r.ReceivedAt), Event: r.Event, Action: r.Action, Project: r.ProjectPath,
				ProjectID: r.ProjectID.Int64, Confidential: r.Confidential == 1, Unmatched: true})
		}
		return out, nil
	}
	rows, err := svc.s.R().ListWebhookDeliveries(ctx, db.ListWebhookDeliveriesParams{ConnectionID: sourceID, Batch: int64(limit)})
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		out = append(out, webhookDeliveryOf(db.ListVisibleWebhookDeliveriesRow(r)))
	}
	return out, nil
}

func webhookDeliveryOf(r db.ListVisibleWebhookDeliveriesRow) *WebhookDelivery {
	return &WebhookDelivery{ID: r.ID, ReceivedAt: fromMicros(r.ReceivedAt), Event: r.Event, Action: r.Action, Project: r.ProjectPath,
		ProjectID: r.ProjectID.Int64, Confidential: r.Confidential == 1, Unmatched: r.Unmatched == 1, Waiting: r.Waiting, Done: r.Done,
		Expired: r.Expired}
}

// ListSpaceWebhookDeliveries returns the newest messages of a source the space owns. Confidential events are left out for
// everybody in the space, whatever its subscriptions include (ADR-0129); only the installation administrators' list shows
// them. Those outside the source's allowed-projects list leave no trace either, so fewer than limit can be returned. An
// installation source is "not found": its messages are not one space's to read.
func (svc *Service) ListSpaceWebhookDeliveries(ctx context.Context, spaceID, sourceID string, limit int) ([]*WebhookDelivery, error) {
	src, err := svc.GetSpaceWebhookSource(ctx, spaceID, sourceID)
	if err != nil {
		return nil, err
	}
	scope, err := WebhookAccess(ctx, svc.s.R(), src.ID, spaceID)
	if err != nil {
		return nil, err
	}
	rows, err := svc.s.R().ListVisibleWebhookDeliveries(ctx, db.ListVisibleWebhookDeliveriesParams{ConnectionID: sourceID, Batch: int64(limit)})
	if err != nil {
		return nil, err
	}
	out := []*WebhookDelivery{}
	for _, r := range rows {
		if d := webhookDeliveryOf(r); scope.Covers(d.Project, d.ProjectID) {
			d.Unmatched = false
			out = append(out, d)
		}
	}
	return out, nil
}

// webhookSubscriptionState describes the source of a subscription on a webhook source.
func (svc *Service) webhookSubscriptionState(ctx context.Context, r db.EventSubscription) (*WebhookSubscriptionState, error) {
	q := svc.s.R()
	if _, err := WebhookAccess(ctx, q, r.ConnectionID, r.SpaceID); apperr.CodeOf(err) == apperr.CodeNotFound {
		return &WebhookSubscriptionState{}, nil
	} else if err != nil {
		return nil, err
	}
	s := &WebhookSubscriptionState{Access: true}
	b, err := q.GetWebhookBacklog(ctx, r.ID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	s.Waiting = b.Events
	if r.IncludeConfidential != 1 {
		// Those queued while the subscription still included them.
		n, err := q.CountWaitingConfidentialWebhookTargets(ctx, r.ID)
		if err != nil {
			return nil, err
		}
		s.Waiting = max(0, s.Waiting-n)
	}
	x, err := q.CountExpiredWebhookTargets(ctx, db.CountExpiredWebhookTargetsParams{SubscriptionID: r.ID,
		ConfidentialToo: r.IncludeConfidential})
	if err != nil {
		return nil, err
	}
	s.Expired = x.Expired
	if x.LastExpiredAt > 0 {
		t := fromMicros(x.LastExpiredAt)
		s.LastExpiredAt = &t
	}
	return s, nil
}
