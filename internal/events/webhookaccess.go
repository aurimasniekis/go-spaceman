package events

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/eventwaits"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
	"github.com/aurimasniekis/go-spaceman/internal/webhooks/gitlab"
)

// The space boundary of webhook sources (ADR-0129 decision 2): a space sees its own sources, and an installation source
// only within a grant. It is checked with WebhookAccess when a subscription is created, when an event is assigned to
// subscriptions and when it is processed, and fails closed.

// webhookPath is a project (group/project) or, entered with a slash at the end, a group with its subgroups (group/).
type webhookPath struct {
	segments []string
	group    bool
}

func parseWebhookPath(s string) (webhookPath, bool) {
	p, group := strings.CutSuffix(s, "/")
	valid := gitlab.ValidProjectPath
	if group {
		valid = gitlab.ValidGroupPath
	}
	if !valid(p) {
		return webhookPath{}, false
	}
	return webhookPath{segments: strings.Split(p, "/"), group: group}, true
}

// matches compares whole segments, without regard to case. A group holds what is below it, not itself.
func (p webhookPath) matches(project []string) bool {
	n := len(p.segments)
	if (p.group && len(project) <= n) || (!p.group && len(project) != n) {
		return false
	}
	return slices.EqualFunc(p.segments, project[:n], strings.EqualFold)
}

type webhookGrant struct {
	path webhookPath
	// projectID, when not 0, pins the grant to GitLab's project ID.
	projectID int64
}

// WebhookScope is what one space may see of one source. The nil scope sees nothing.
type WebhookScope struct {
	own     bool
	allowed []webhookPath // empty: the source has no allowed-projects list
	grants  []webhookGrant
}

func errNoWebhookAccess() error { return notFound("webhook source") }

// WebhookAccess returns what the space may see of a webhook source, or "not found" when that is nothing: the source does
// not exist, is another space's, or is the installation's and the space has no grant on it. A disabled source keeps its
// scope: disabling stops the intake.
func WebhookAccess(ctx context.Context, q *db.Queries, sourceID, spaceID string) (*WebhookScope, error) {
	src, err := q.GetWebhookSource(ctx, sourceID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (spaceID == "" || (src.SpaceID.Valid && src.SpaceID.String != spaceID))) {
		return nil, errNoWebhookAccess()
	} else if err != nil {
		return nil, err
	}
	var rows []db.WebhookGrant
	if !src.SpaceID.Valid {
		if rows, err = q.ListWebhookGrantsOfSpace(ctx, db.ListWebhookGrantsOfSpaceParams{ConnectionID: sourceID, SpaceID: spaceID}); err != nil {
			return nil, err
		}
	}
	allowed, err := webhookAllowed(src)
	if err != nil {
		return nil, err
	}
	s := webhookScopeOf(src, allowed, rows)
	if s == nil {
		return nil, errNoWebhookAccess()
	}
	return s, nil
}

// webhookScopes returns what every space may see of the source, as WebhookAccess would one by one, with the grants of all
// of them read at once. A space without access is not in it.
func webhookScopes(ctx context.Context, q *db.Queries, src db.GetWebhookSourceRow) (map[string]*WebhookScope, error) {
	bySpace := map[string][]db.WebhookGrant{}
	if src.SpaceID.Valid {
		bySpace[src.SpaceID.String] = nil
	} else {
		rows, err := q.ListWebhookGrants(ctx, src.ID)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			bySpace[r.SpaceID] = append(bySpace[r.SpaceID], r)
		}
	}
	allowed, err := webhookAllowed(src)
	if err != nil {
		return nil, err
	}
	out := make(map[string]*WebhookScope, len(bySpace))
	for spaceID, rows := range bySpace {
		if s := webhookScopeOf(src, allowed, rows); s != nil {
			out[spaceID] = s
		}
	}
	return out, nil
}

// webhookAllowed reads the source's allowed-projects list.
func webhookAllowed(src db.GetWebhookSourceRow) ([]webhookPath, error) {
	var list []string
	if err := json.Unmarshal([]byte(src.AllowedProjectsJson), &list); err != nil {
		return nil, err
	}
	var allowed []webhookPath
	for _, a := range list {
		p, ok := parseWebhookPath(a)
		if !ok {
			// Dropping the entry could leave an empty list, which restricts nothing.
			return nil, errors.New("events: a source's allowed-projects list is damaged")
		}
		allowed = append(allowed, p)
	}
	return allowed, nil
}

// webhookScopeOf is the rule for a space that is the source's own, or any space of an installation source: grants are that
// space's, and nil means it sees nothing.
func webhookScopeOf(src db.GetWebhookSourceRow, allowed []webhookPath, grants []db.WebhookGrant) *WebhookScope {
	s := &WebhookScope{own: src.SpaceID.Valid, allowed: allowed}
	if s.own {
		return s
	}
	for _, r := range grants {
		if p, ok := parseWebhookPath(r.Path); ok {
			s.grants = append(s.grants, webhookGrant{path: p, projectID: r.ProjectID.Int64})
		}
	}
	if len(s.grants) == 0 {
		return nil
	}
	return s
}

// Covers reports whether the space may see an event of the project. projectID is 0 when unknown, which no pinned grant
// covers.
func (s *WebhookScope) Covers(project string, projectID int64) bool {
	if s == nil || !gitlab.ValidProjectPath(project) {
		return false
	}
	segments := strings.Split(project, "/")
	isAllowed := slices.ContainsFunc(s.allowed, func(p webhookPath) bool { return p.matches(segments) })
	if len(s.allowed) > 0 && !isAllowed {
		return false
	}
	return s.own || slices.ContainsFunc(s.grants, func(g webhookGrant) bool {
		return g.path.matches(segments) && (g.projectID == 0 || g.projectID == projectID)
	})
}

// mayCover is Covers for a project known by its path only, as an event wait names it: a grant pinned to a project ID
// counts. It only decides whether a wait may be made; every event is still checked with its ID.
func (s *WebhookScope) mayCover(project string) bool {
	if s == nil {
		return false
	}
	any := *s
	any.grants = slices.Clone(s.grants)
	for i := range any.grants {
		any.grants[i].projectID = 0
	}
	return any.Covers(project, 0)
}

// WebhookProjectSource returns the key of the webhook source a connection is, when it may show the space events of the
// project, else "" (eventwaits.Options.GitLabSource).
func WebhookProjectSource(ctx context.Context, q *db.Queries, connectionID, spaceID, project string) (string, error) {
	scope, err := WebhookAccess(ctx, q, connectionID, spaceID)
	if apperr.CodeOf(err) == apperr.CodeNotFound {
		return "", nil
	} else if err != nil || !scope.mayCover(project) {
		return "", err
	}
	src, err := q.GetWebhookSource(ctx, connectionID)
	if err != nil {
		return "", err
	}
	return src.SourceKey, nil
}

// WebhookSourceDisabled reports whether a connection is a webhook source that is disabled, so that nothing arrives from
// it (eventwaits.Options.SourceDisabled).
func WebhookSourceDisabled(ctx context.Context, q *db.Queries, connectionID string) (bool, error) {
	src, err := q.GetWebhookSource(ctx, connectionID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil // a Pulse connection
	} else if err != nil {
		return false, err
	}
	return src.Enabled == 0, nil
}

// KeepsReference reports whether an event may name another project to the space (gitlab.Stored.Filter): one inside its
// grant, or for its own source on the allowed-projects list. Without a list, its own source keeps none. A reference has
// no project ID, so a pinned grant keeps none.
func (s *WebhookScope) KeepsReference(project string) bool {
	if s == nil || (s.own && len(s.allowed) == 0) {
		return false
	}
	return s.Covers(project, 0)
}

// webhookSubscriptionAllowed checks a new subscription on a connection that is not a Pulse one. To a space without
// access the source does not exist.
func webhookSubscriptionAllowed(ctx context.Context, q *db.Queries, spaceID string, in SubscriptionInput) error {
	if _, err := WebhookAccess(ctx, q, in.ConnectionID, spaceID); err != nil {
		if apperr.CodeOf(err) == apperr.CodeNotFound {
			return apperr.New(apperr.CodeInvalid, "connection %q not found", in.ConnectionID)
		}
		return err
	}
	if in.Delivery != DeliveryDurable || in.Start.Policy != StartNew {
		return apperr.New(apperr.CodeInvalid, "a webhook source has durable delivery and no history: start.policy must be new")
	}
	if in.IngestOwn {
		return apperr.New(apperr.CodeInvalid, "ingest_own is for this SpaceMan's own events, not for a webhook source")
	}
	return nil
}

// webhookSubjectAllowed checks that the subject of a subscription on a webhook source names that source. Event-wait
// coverage looks at subjects and not at connections, so a subject of another source or of another kind of event would
// count as covering a wait that this subscription can never resolve.
func webhookSubjectAllowed(ctx context.Context, q *db.Queries, sourceID, subject string) error {
	src, err := q.GetWebhookSource(ctx, sourceID)
	if err != nil {
		return err
	}
	if prefix := "evt.gitlab." + src.SourceKey + ".webhook."; !strings.HasPrefix(subject, prefix) {
		return apperr.New(apperr.CodeInvalid, "the subject of a subscription on this source must start with %s, not be %s", prefix, subject)
	}
	return nil
}

// isWebhookConnection reports whether a subscription's connection, which exists, is a webhook source.
func isWebhookConnection(ctx context.Context, q *db.Queries, id string) (bool, error) {
	_, err := q.GetEventConnection(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	return false, err
}

func errWebhookCursor() error {
	return apperr.New(apperr.CodePrecondition, "a webhook source keeps no history: there is no cursor to set and nothing to replay")
}

// WebhookGrant lets a space see the events of a project or group of an installation source.
type WebhookGrant struct {
	ID       string `json:"id"`
	SourceID string `json:"source_id"`
	SpaceID  string `json:"space_id"`
	// Path is a project (group/project) or, with a slash at the end, a group and its subgroups (group/).
	Path string `json:"path"`
	// ProjectID pins a project's grant to GitLab's project ID, so it does not pass to a new project on the same path.
	ProjectID int64     `json:"project_id,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	CreatedBy string    `json:"created_by"`
}

// WebhookGrantInput creates a grant.
type WebhookGrantInput struct {
	SpaceID   string
	Path      string
	ProjectID int64
}

func webhookGrantFromRow(r db.WebhookGrant) *WebhookGrant {
	return &WebhookGrant{ID: r.ID, SourceID: r.ConnectionID, SpaceID: r.SpaceID, Path: r.Path, ProjectID: r.ProjectID.Int64,
		CreatedAt: fromMicros(r.CreatedAt), CreatedBy: r.CreatedBy}
}

// AddWebhookGrant grants a space a project or group of an installation source. Only installation administrators may; the
// caller checks that.
func (svc *Service) AddWebhookGrant(ctx context.Context, actor audit.Actor, sourceID string, in WebhookGrantInput) (*WebhookGrant, error) {
	p, ok := parseWebhookPath(in.Path)
	if !ok {
		return nil, apperr.New(apperr.CodeInvalid, "path must be a project (group/project) or a group (group/)")
	}
	if in.ProjectID < 0 || (in.ProjectID != 0 && p.group) {
		return nil, apperr.New(apperr.CodeInvalid, "project_id is the positive ID of one project, not of a group")
	}
	id := ids.New(ids.WebhookGrant)
	var out *WebhookGrant
	err := svc.s.W().TxNamed(ctx, "events.webhook_grant", func(tx *store.Tx) error {
		src, err := tx.Q.GetWebhookSource(ctx, sourceID)
		if errors.Is(err, sql.ErrNoRows) {
			return notFound("webhook source")
		} else if err != nil {
			return err
		}
		if src.SpaceID.Valid {
			return apperr.New(apperr.CodePrecondition, "a space's own source has no grants")
		}
		sp, err := tx.Q.GetSpace(ctx, in.SpaceID)
		if errors.Is(err, sql.ErrNoRows) {
			return notFound("space")
		} else if err != nil {
			return err
		}
		if sp.State == "archived" {
			return apperr.New(apperr.CodePrecondition, "the space is archived")
		}
		out = &WebhookGrant{ID: id, SourceID: sourceID, SpaceID: in.SpaceID, Path: in.Path, ProjectID: in.ProjectID,
			CreatedAt: fromMicros(tx.NowMicros()), CreatedBy: actor.ID}
		if _, err := tx.Q.InsertWebhookGrant(ctx, db.InsertWebhookGrantParams{ID: id, ConnectionID: sourceID, SpaceID: in.SpaceID, Path: in.Path,
			ProjectID: sql.NullInt64{Int64: in.ProjectID, Valid: in.ProjectID != 0}, Now: tx.NowMicros(), CreatedBy: actor.ID}); err != nil {
			if isUnique(err) {
				return apperr.New(apperr.CodeAlreadyExists, "the space already has a grant for %s", in.Path)
			}
			return err
		}
		_, err = svc.audit.Append(ctx, tx, webhookAudit(actor, "webhook_grant.created", sourceID,
			map[string]any{"grant_id": id, "space_id": in.SpaceID, "path": in.Path, "project_id": in.ProjectID}))
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// RemoveWebhookGrant revokes a grant. It applies to events already waiting, because processing checks again.
func (svc *Service) RemoveWebhookGrant(ctx context.Context, actor audit.Actor, sourceID, grantID string) error {
	return svc.s.W().TxNamed(ctx, "events.webhook_revoke", func(tx *store.Tx) error {
		rows, err := tx.Q.ListWebhookGrants(ctx, sourceID)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(rows, func(r db.WebhookGrant) bool { return r.ID == grantID })
		if i < 0 {
			return notFound("grant")
		}
		if _, err := tx.Q.DeleteWebhookGrant(ctx, db.DeleteWebhookGrantParams{ID: grantID, ConnectionID: sourceID}); err != nil {
			return err
		}
		if _, err := svc.audit.Append(ctx, tx, webhookAudit(actor, "webhook_grant.revoked", sourceID,
			map[string]any{"grant_id": grantID, "space_id": rows[i].SpaceID, "path": rows[i].Path})); err != nil {
			return err
		}
		// An event wait that the grant let through no longer is: it ends as uncovered now rather than at its timeout.
		subs, err := tx.Q.ListEventSubscriptionsBySpace(ctx, rows[i].SpaceID)
		if err != nil {
			return err
		}
		for _, s := range subs {
			if s.ConnectionID != sourceID {
				continue
			}
			if err := svc.recheckWaits(ctx, tx, eventwaits.CoverageChange{SpaceID: s.SpaceID, SubscriptionID: s.ID, Name: s.Name,
				Reason: eventwaits.ReasonSubscriptionChanged}); err != nil {
				return err
			}
		}
		return nil
	})
}

// ListWebhookGrants returns a source's grants, for installation administrators.
func (svc *Service) ListWebhookGrants(ctx context.Context, sourceID string) ([]*WebhookGrant, error) {
	if _, err := svc.GetWebhookSource(ctx, sourceID); err != nil {
		return nil, err
	}
	rows, err := svc.s.R().ListWebhookGrants(ctx, sourceID)
	if err != nil {
		return nil, err
	}
	out := make([]*WebhookGrant, 0, len(rows))
	for _, r := range rows {
		out = append(out, webhookGrantFromRow(r))
	}
	return out, nil
}
