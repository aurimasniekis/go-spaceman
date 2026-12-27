package api

import (
	"context"
	"net/http"
	"slices"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/authz"
	"github.com/aurimasniekis/go-spaceman/internal/events"
	"github.com/aurimasniekis/go-spaceman/internal/obs/metrics"
	"github.com/aurimasniekis/go-spaceman/internal/webhooks"
)

// WebhookRules are the authorization rules of webhook sources (ADR-0129, SM-EVT-027). Only installation administrators
// (event_connection:write, a global permission) create, change, rotate or delete a source, a space's own included, and
// give grants, always with step-up, so SpaceMan MCP and Telegram cannot open an endpoint. Their reads hold the hook ID
// and events no space may see, so they need the same permission. A space reads what it may use with subscription:read.
var WebhookRules = map[string]Rule{
	"list-webhook-sources":          Global(authz.ConnectionWrite),
	"get-webhook-source":            Global(authz.ConnectionWrite),
	"create-webhook-source":         StepUp(authz.ConnectionWrite),
	"update-webhook-source":         StepUp(authz.ConnectionWrite),
	"delete-webhook-source":         StepUp(authz.ConnectionWrite),
	"rotate-webhook-secret":         StepUp(authz.ConnectionWrite),
	"change-webhook-auth-mode":      StepUp(authz.ConnectionWrite),
	"drop-previous-webhook-secret":  StepUp(authz.ConnectionWrite),
	"list-webhook-deliveries":       Global(authz.ConnectionWrite),
	"get-webhook-source-requests":   Global(authz.ConnectionWrite),
	"list-webhook-grants":           Global(authz.ConnectionWrite),
	"add-webhook-grant":             StepUp(authz.ConnectionWrite),
	"delete-webhook-grant":          StepUp(authz.ConnectionWrite),
	"list-space-webhook-sources":    InSpace(authz.SubscriptionRead),
	"get-space-webhook-source":      InSpace(authz.SubscriptionRead),
	"list-space-webhook-deliveries": InSpace(authz.SubscriptionRead),
}

// WebhookRequests is what the endpoint counted per source (webhooks.Handler).
type WebhookRequests interface {
	Results(sourceID string) map[metrics.WebhookResult]webhooks.ResultCount
}

// WebhookSourcePath identifies a webhook source.
type WebhookSourcePath struct {
	SourceID string `path:"source_id" maxLength:"64"`
}

// SpaceWebhookSourcePath identifies a webhook source as a space sees it.
type SpaceWebhookSourcePath struct {
	SpaceID  string `path:"space_id" maxLength:"64"`
	SourceID string `path:"source_id" maxLength:"64"`
}

const (
	signingAdvice = "Signing mode (the default, GitLab 19.0 and later) verifies GitLab's signature. Set an allowed-addresses list as well, " +
		"above all for a GitLab that sends from several addresses: without one, someone who knows the hook ID can hold the source's " +
		"body slots and stop a sender on an address the source has not seen verify yet."
	secretTokenAdvice = "Secret-token mode (before GitLab 19.0) has no replay protection: whoever sees one request can resend it or forge others " +
		"until the secret is rotated. It needs an https public address; an allowed-addresses list is advised."
	secretOnce = "A secret SpaceMan generated is in this response only: it is never shown again."
)

// WebhookSourceBody creates a source.
type WebhookSourceBody struct {
	Name             string   `json:"name" maxLength:"63" doc:"Lowercase letters, digits and dashes"`
	SpaceID          string   `json:"space_id,omitempty" maxLength:"64" doc:"The owning space; empty: the installation's source, which spaces reach through grants. Fixed at creation"`
	GitLabURL        string   `json:"gitlab_url" maxLength:"500" doc:"The GitLab's address; links to other hosts are dropped from events"`
	AuthMode         string   `json:"auth_mode,omitempty" enum:"signing,secret_token" doc:"Default signing"`
	SigningToken     string   `json:"signing_token,omitempty" maxLength:"100" doc:"A token GitLab generated (whsec_…), signing mode only, write-only; empty: SpaceMan generates the secret"`
	Enabled          *bool    `json:"enabled,omitempty" doc:"Default true"`
	AllowedProjects  []string `json:"allowed_projects,omitempty" maxItems:"200" doc:"Projects (group/project) and groups (group/) the source accepts; empty: no restriction"`
	AllowedAddresses []string `json:"allowed_addresses,omitempty" maxItems:"100" doc:"IP addresses and CIDR ranges requests may come from; empty: no restriction"`
}

// WebhookSourcePatch changes a source. Every field is the new value, so an omitted list cannot lift a restriction.
type WebhookSourcePatch struct {
	Name             string   `json:"name" maxLength:"63"`
	GitLabURL        string   `json:"gitlab_url" maxLength:"500"`
	Enabled          bool     `json:"enabled"`
	AllowedProjects  []string `json:"allowed_projects" maxItems:"200" doc:"Empty: no restriction"`
	AllowedAddresses []string `json:"allowed_addresses" maxItems:"100" doc:"Empty: no restriction"`
}

// WebhookRotationBody replaces a source's secret.
type WebhookRotationBody struct {
	SigningToken   string `json:"signing_token,omitempty" maxLength:"100" doc:"A token GitLab generated, signing mode only, write-only; empty: SpaceMan generates the secret"`
	OverlapSeconds *int64 `json:"overlap_seconds,omitempty" minimum:"0" maximum:"604800" doc:"How long the old secret stays valid: default 86400, 0 drops it at once (a leak), at most 7 days"`
}

// WebhookModeBody moves a source to the other authentication mode.
type WebhookModeBody struct {
	AuthMode     string `json:"auth_mode" enum:"signing,secret_token"`
	SigningToken string `json:"signing_token,omitempty" maxLength:"100" doc:"A token GitLab generated, signing mode only, write-only; empty: SpaceMan generates the secret"`
}

// WebhookSecretOut is a source with the secret SpaceMan generated for it, if it did.
type WebhookSecretOut struct {
	Source *events.WebhookSource `json:"source"`
	Secret string                `json:"secret,omitempty" doc:"The generated secret, shown this once"`
	// Warning comes with a new source or mode in signing mode where central has no https public address.
	Warning string `json:"warning,omitempty" doc:"Why GitLab cannot post to this source safely: there is no https public address"`
}

// WebhookGrantBody creates a grant.
type WebhookGrantBody struct {
	SpaceID   string `json:"space_id" maxLength:"64"`
	Path      string `json:"path" maxLength:"500" doc:"A project (group/project) or a group with its subgroups (group/)"`
	ProjectID int64  `json:"project_id,omitempty" minimum:"0" doc:"Pins a project's grant to GitLab's project ID"`
}

// WebhookRequestCount is how often the endpoint ended a source's requests one way.
type WebhookRequestCount struct {
	Result string    `json:"result"`
	Count  int64     `json:"count"`
	Last   time.Time `json:"last"`
}

type webhookSourceOut struct {
	ETag string `header:"ETag"`
	Body *events.WebhookSource
}

type webhookSecretOut struct {
	ETag         string `header:"ETag"`
	CacheControl string `header:"Cache-Control"`
	Body         WebhookSecretOut
}

func secretResult(s *events.WebhookSource, secret string) *webhookSecretOut {
	return &webhookSecretOut{ETag: ETag(s.Version), CacheControl: "no-store", Body: WebhookSecretOut{Source: s, Secret: secret}}
}

// warned adds the missing public address to a source that was made or moved to a mode which still allows that.
func warned(out *webhookSecretOut, svc *events.Service) *webhookSecretOut {
	out.Body.Warning = svc.WebhookAddressWarning()
	return out
}

type itemsOut[T any] struct {
	Body struct {
		Items []T `json:"items"`
	}
}

func items[T any](l []T) *itemsOut[T] {
	out := &itemsOut[T]{}
	out.Body.Items = l
	if out.Body.Items == nil {
		out.Body.Items = []T{}
	}
	return out
}

// RegisterWebhooks registers the webhook source operations.
func RegisterWebhooks(svc *events.Service, requests WebhookRequests) func(api huma.API, d *Deps) {
	return func(api huma.API, d *Deps) {
		tags := []string{"webhook-sources"}
		op := func(id, method, path, summary, description string) huma.Operation {
			return huma.Operation{OperationID: id, Method: method, Path: path, Summary: summary, Description: description, Tags: tags}
		}
		with := func(o huma.Operation, status int) huma.Operation {
			o.DefaultStatus = status
			return o
		}
		huma.Register(api, op("list-webhook-sources", http.MethodGet, "/webhook-sources", "GitLab webhook sources",
			"Every source, with its hook ID: the endpoint is POST /webhooks/gitlab/<hook_id>. Installation administrators only."),
			func(ctx context.Context, _ *struct{}) (*itemsOut[*events.WebhookSource], error) {
				l, err := svc.ListWebhookSources(ctx)
				if err != nil {
					return nil, d.fail(ctx, "webhooks.sources", err)
				}
				return items(l), nil
			})
		huma.Register(api, op("get-webhook-source", http.MethodGet, "/webhook-sources/{source_id}", "A webhook source (never its secret)",
			"No last_event_at: the source still waits for its first verified event. Installation administrators only."),
			func(ctx context.Context, in *WebhookSourcePath) (*webhookSourceOut, error) {
				s, err := svc.GetWebhookSource(ctx, in.SourceID)
				if err != nil {
					return nil, d.fail(ctx, "webhooks.source", err)
				}
				return &webhookSourceOut{ETag: ETag(s.Version), Body: s}, nil
			})
		huma.Register(api, with(op("create-webhook-source", http.MethodPost, "/webhook-sources", "Add a GitLab webhook source",
			signingAdvice+" "+secretTokenAdvice+" "+secretOnce+" One source is one trust boundary: whoever holds its secret can forge events for every project it covers. "+
				"Needs event_connection:write with step-up."), http.StatusCreated),
			func(ctx context.Context, in *struct{ Body WebhookSourceBody }) (*webhookSecretOut, error) {
				b := in.Body
				s, secret, err := svc.CreateWebhookSource(ctx, Actor(ctx), events.WebhookSourceInput{Name: b.Name, SpaceID: b.SpaceID,
					GitLabURL: b.GitLabURL, AuthMode: b.AuthMode, SigningToken: b.SigningToken, Enabled: b.Enabled == nil || *b.Enabled,
					AllowedProjects: b.AllowedProjects, AllowedAddresses: b.AllowedAddresses})
				if err != nil {
					return nil, d.fail(ctx, "webhooks.source_create", err)
				}
				return warned(secretResult(s, secret), svc), nil
			})
		huma.Register(api, op("update-webhook-source", http.MethodPut, "/webhook-sources/{source_id}", "Change, enable or disable a webhook source",
			"The owner, mode and secret stay. Needs event_connection:write with step-up."),
			func(ctx context.Context, in *struct {
				WebhookSourcePath
				IfMatch
				Body WebhookSourcePatch
			}) (*webhookSourceOut, error) {
				v, err := in.Version()
				if err != nil {
					return nil, d.fail(ctx, "webhooks.source_update", err)
				}
				b := in.Body
				s, err := svc.UpdateWebhookSource(ctx, Actor(ctx), in.SourceID, v, events.WebhookSourceUpdate{Name: b.Name, GitLabURL: b.GitLabURL,
					Enabled: b.Enabled, AllowedProjects: b.AllowedProjects, AllowedAddresses: b.AllowedAddresses})
				if err != nil {
					return nil, d.fail(ctx, "webhooks.source_update", err)
				}
				return &webhookSourceOut{ETag: ETag(s.Version), Body: s}, nil
			})
		huma.Register(api, with(op("delete-webhook-source", http.MethodDelete, "/webhook-sources/{source_id}", "Delete an unused webhook source",
			"Refused while a subscription uses it. Its grants and stored events go with it. Needs event_connection:write with step-up."), http.StatusNoContent),
			func(ctx context.Context, in *struct {
				WebhookSourcePath
				IfMatch
			}) (*struct{}, error) {
				v, err := in.Version()
				if err != nil {
					return nil, d.fail(ctx, "webhooks.source_delete", err)
				}
				if err := svc.DeleteWebhookSource(ctx, Actor(ctx), in.SourceID, v); err != nil {
					return nil, d.fail(ctx, "webhooks.source_delete", err)
				}
				return &struct{}{}, nil
			})
		huma.Register(api, op("rotate-webhook-secret", http.MethodPost, "/webhook-sources/{source_id}/rotate-secret", "Replace a webhook source's secret",
			"Within the source's mode; the old secret stays valid for the overlap. "+secretOnce+" Needs event_connection:write with step-up."),
			func(ctx context.Context, in *struct {
				WebhookSourcePath
				IfMatch
				Body WebhookRotationBody
			}) (*webhookSecretOut, error) {
				v, err := in.Version()
				if err != nil {
					return nil, d.fail(ctx, "webhooks.rotate", err)
				}
				rot := events.WebhookRotation{SigningToken: in.Body.SigningToken}
				if in.Body.OverlapSeconds != nil {
					o := time.Duration(*in.Body.OverlapSeconds) * time.Second
					rot.Overlap = &o
				}
				s, secret, err := svc.RotateWebhookSecret(ctx, Actor(ctx), in.SourceID, v, rot)
				if err != nil {
					return nil, d.fail(ctx, "webhooks.rotate", err)
				}
				return secretResult(s, secret), nil
			})
		huma.Register(api, op("change-webhook-auth-mode", http.MethodPost, "/webhook-sources/{source_id}/auth-mode", "Move a webhook source to the other authentication mode",
			"The old secret ends at once. "+signingAdvice+" "+secretTokenAdvice+" "+secretOnce+" Needs event_connection:write with step-up."),
			func(ctx context.Context, in *struct {
				WebhookSourcePath
				IfMatch
				Body WebhookModeBody
			}) (*webhookSecretOut, error) {
				v, err := in.Version()
				if err != nil {
					return nil, d.fail(ctx, "webhooks.auth_mode", err)
				}
				s, secret, err := svc.ChangeWebhookAuthMode(ctx, Actor(ctx), in.SourceID, v, events.WebhookModeChange{AuthMode: in.Body.AuthMode,
					SigningToken: in.Body.SigningToken})
				if err != nil {
					return nil, d.fail(ctx, "webhooks.auth_mode", err)
				}
				return warned(secretResult(s, secret), svc), nil
			})
		huma.Register(api, op("drop-previous-webhook-secret", http.MethodDelete, "/webhook-sources/{source_id}/previous-secret", "End a rotation's overlap at once",
			"Needs event_connection:write with step-up."),
			func(ctx context.Context, in *struct {
				WebhookSourcePath
				IfMatch
			}) (*webhookSourceOut, error) {
				v, err := in.Version()
				if err != nil {
					return nil, d.fail(ctx, "webhooks.drop_secret", err)
				}
				s, err := svc.DropPreviousWebhookSecret(ctx, Actor(ctx), in.SourceID, v)
				if err != nil {
					return nil, d.fail(ctx, "webhooks.drop_secret", err)
				}
				return &webhookSourceOut{ETag: ETag(s.Version), Body: s}, nil
			})
		huma.Register(api, op("list-webhook-deliveries", http.MethodGet, "/webhook-sources/{source_id}/deliveries", "A webhook source's recent events",
			"Newest first, without content. unmatched lists only those no grant covered (a missing grant, or a renamed project). Installation administrators only."),
			func(ctx context.Context, in *struct {
				WebhookSourcePath
				Unmatched bool `query:"unmatched"`
				Limit     int  `query:"limit" minimum:"1" maximum:"500" default:"100"`
			}) (*itemsOut[*events.WebhookDelivery], error) {
				l, err := svc.ListWebhookDeliveries(ctx, in.SourceID, in.Unmatched, in.Limit)
				if err != nil {
					return nil, d.fail(ctx, "webhooks.deliveries", err)
				}
				return items(l), nil
			})
		huma.Register(api, op("get-webhook-source-requests", http.MethodGet, "/webhook-sources/{source_id}/requests", "What became of the requests to a webhook source",
			"Counts by result since central started, refusals and their reasons included. Refusals are also summed up in the audit log. Installation administrators only."),
			func(ctx context.Context, in *WebhookSourcePath) (*itemsOut[WebhookRequestCount], error) {
				if _, err := svc.GetWebhookSource(ctx, in.SourceID); err != nil {
					return nil, d.fail(ctx, "webhooks.requests", err)
				}
				var l []WebhookRequestCount
				for r, c := range requests.Results(in.SourceID) {
					l = append(l, WebhookRequestCount{Result: string(r), Count: c.Count, Last: c.Last.UTC()})
				}
				slices.SortFunc(l, func(a, b WebhookRequestCount) int { return b.Last.Compare(a.Last) })
				return items(l), nil
			})
		huma.Register(api, op("list-webhook-grants", http.MethodGet, "/webhook-sources/{source_id}/grants", "Which spaces receive which projects of a source",
			"Installation administrators only."),
			func(ctx context.Context, in *WebhookSourcePath) (*itemsOut[*events.WebhookGrant], error) {
				l, err := svc.ListWebhookGrants(ctx, in.SourceID)
				if err != nil {
					return nil, d.fail(ctx, "webhooks.grants", err)
				}
				return items(l), nil
			})
		huma.Register(api, with(op("add-webhook-grant", http.MethodPost, "/webhook-sources/{source_id}/grants", "Grant a space a project or group of a source",
			"Installation sources only. Needs event_connection:write with step-up."), http.StatusCreated),
			func(ctx context.Context, in *struct {
				WebhookSourcePath
				Body WebhookGrantBody
			}) (*struct{ Body *events.WebhookGrant }, error) {
				g, err := svc.AddWebhookGrant(ctx, Actor(ctx), in.SourceID, events.WebhookGrantInput{SpaceID: in.Body.SpaceID, Path: in.Body.Path,
					ProjectID: in.Body.ProjectID})
				if err != nil {
					return nil, d.fail(ctx, "webhooks.grant_add", err)
				}
				return &struct{ Body *events.WebhookGrant }{Body: g}, nil
			})
		huma.Register(api, with(op("delete-webhook-grant", http.MethodDelete, "/webhook-sources/{source_id}/grants/{grant_id}", "Revoke a grant",
			"Applies to events already waiting. Items made while the grant held stay. Needs event_connection:write with step-up."), http.StatusNoContent),
			func(ctx context.Context, in *struct {
				WebhookSourcePath
				GrantID string `path:"grant_id" maxLength:"64"`
			}) (*struct{}, error) {
				if err := svc.RemoveWebhookGrant(ctx, Actor(ctx), in.SourceID, in.GrantID); err != nil {
					return nil, d.fail(ctx, "webhooks.grant_delete", err)
				}
				return &struct{}{}, nil
			})

		huma.Register(api, op("list-space-webhook-sources", http.MethodGet, "/spaces/{space_id}/webhook-sources", "The webhook sources a space may use",
			"The space's own sources and the installation sources it has a grant on, without hook IDs. A subscription's subject starts with evt.gitlab.<source_key>.webhook."),
			func(ctx context.Context, in *struct {
				SpaceID string `path:"space_id" maxLength:"64"`
			}) (*itemsOut[*events.SpaceWebhookSource], error) {
				l, err := svc.ListWebhookSourcesForSpace(ctx, in.SpaceID)
				if err != nil {
					return nil, d.fail(ctx, "webhooks.space_sources", err)
				}
				return items(l), nil
			})
		huma.Register(api, op("get-space-webhook-source", http.MethodGet, "/spaces/{space_id}/webhook-sources/{source_id}", "A webhook source a space may use",
			"Another space's source, one without a grant and a missing one are all not found."),
			func(ctx context.Context, in *SpaceWebhookSourcePath) (*struct{ Body *events.SpaceWebhookSource }, error) {
				s, err := svc.WebhookSourceForSpace(ctx, in.SpaceID, in.SourceID)
				if err != nil {
					return nil, d.fail(ctx, "webhooks.space_source", err)
				}
				return &struct{ Body *events.SpaceWebhookSource }{Body: s}, nil
			})
		huma.Register(api, op("list-space-webhook-deliveries", http.MethodGet, "/spaces/{space_id}/webhook-sources/{source_id}/deliveries",
			"Recent events of a space's own webhook source",
			"Newest first, without content, only those within the source's allowed projects, and never confidential events (the installation administrators' list shows them). An installation source is not found: see the deliveries of the subscription."),
			func(ctx context.Context, in *struct {
				SpaceWebhookSourcePath
				Limit int `query:"limit" minimum:"1" maximum:"500" default:"100"`
			}) (*itemsOut[*events.WebhookDelivery], error) {
				l, err := svc.ListSpaceWebhookDeliveries(ctx, in.SpaceID, in.SourceID, in.Limit)
				if err != nil {
					return nil, d.fail(ctx, "webhooks.space_deliveries", err)
				}
				return items(l), nil
			})
	}
}

// confidentialAuthority says whether the request may let a subscription receive confidential events (ADR-0129): an
// installation administrator only, with step-up as for every change of a webhook source, so never SpaceMan MCP or
// Telegram.
func (d *Deps) confidentialAuthority(ctx context.Context) func() error {
	return func() error {
		p := PrincipalFrom(ctx)
		if d.Authz == nil || p == nil || p.ViaMCP() || p.ViaTelegram() || !d.Authz.AllowedAll(p.Subjects(), authz.Global, authz.ConnectionWrite) {
			return apperr.New(apperr.CodeForbidden, "only an installation administrator may let a subscription receive confidential events")
		}
		if p.TokenID == "" && p.RootTokenID == "" {
			return d.Auth.RequireRecentAuth(p, true)
		}
		return nil
	}
}
