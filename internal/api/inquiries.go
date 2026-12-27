package api

import (
	"context"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/authz"
	"github.com/aurimasniekis/go-spaceman/internal/inquiries"
)

// InquiryRules are the authorization rules of read-only inquiries (ADR-0130, SM-INQ-001, SM-INQ-002, SM-INQ-015). A token
// with inquiry:ask and inquiry:read_own asks, and reads and cancels what it asked. Asking needs a user, so that every
// inquiry has an asker. The review of an answer is a person's, in the web UI: the handlers also refuse everything but a
// signed-in session. Only installation administrators set inquiries up, with step-up.
var InquiryRules = map[string]Rule{
	"create-inquiry":          {Perm: authz.InquiryAsk, Space: true, UserOnly: true},
	"cancel-inquiry":          {Perm: authz.InquiryAsk, Space: true, UserOnly: true},
	"get-inquiry":             InSpaceOwn(authz.InquiryRead, authz.InquiryReadOwn),
	"list-inquiries":          InSpace(authz.InquiryRead),
	"get-inquiry-review":      {Perm: authz.InquiryReview, Space: true, UserOnly: true},
	"decide-inquiry-review":   {Perm: authz.InquiryReview, Space: true, UserOnly: true},
	"get-inquiry-settings":    Global(authz.InquiryConfigure),
	"update-inquiry-settings": StepUp(authz.InquiryConfigure),
	"get-inquiry-account":     Global(authz.InquiryConfigure),
	"confirm-inquiry-account": StepUp(authz.InquiryConfigure),
	"unblock-inquiry-account": StepUp(authz.InquiryConfigure),
}

// InquiryPath identifies an inquiry.
type InquiryPath struct {
	SpaceID   string `path:"space_id" maxLength:"64"`
	InquiryID string `path:"inquiry_id" maxLength:"64"`
}

// InquiryPage is a page of a space's inquiries.
type InquiryPage struct {
	Items      []*inquiries.ListItem `json:"items"`
	NextCursor string                `json:"next_cursor,omitempty"`
}

// InquiryDecision is a reviewer's decision on a held answer.
type InquiryDecision struct {
	Decision string `json:"decision" enum:"release,deny" doc:"release gives the answer to the asker; deny declines the inquiry with not_released"`
}

// InquirySettingsBody replaces a space's settings. Every field is required, so that an omitted list lifts no restriction.
type InquirySettingsBody struct {
	Enabled      bool                   `json:"enabled" doc:"Turning inquiries off ends every unfinished one"`
	MaxLevel     inquiries.Level        `json:"max_level" enum:"project_summary,documentation,technical_read_only" doc:"The highest disclosure level"`
	ReviewMode   string                 `json:"review_mode" enum:"held,every" doc:"held: a person reviews the answers the scan holds; every: all of them"`
	Limits       inquiries.Limits       `json:"limits"`
	Repositories []inquiries.Repository `json:"repositories" maxItems:"20" doc:"The space's repositories inquiries may read"`
	ExtraText    string                 `json:"extra_text" doc:"What the model is told about the project, at most 8,000 characters. An answer can repeat it"`
	DeniedPaths  []string               `json:"denied_paths" maxItems:"200" doc:"Never readable, besides what is always denied, such as keys and .env files"`
	PublicNames  []string               `json:"public_names" maxItems:"200" doc:"Real names, such as the space's, that don't hold an answer"`
	LinkHosts    []string               `json:"link_hosts" maxItems:"200" doc:"Host names an answer may link to"`
	Model        string                 `json:"model" maxLength:"200" doc:"The Claude model. Needed to turn inquiries on"`
}

// InquiryAccountBody confirms the account of a space's inquiries.
type InquiryAccountBody struct {
	inquiries.Confirmation
	Checked bool `json:"checked" doc:"True: the check with the real account in the contract (docs/contracts/harnesses.md, Locked inquiry launch) passed for this account, node and version, and the account's organisation has no managed settings"`
}

type inquiryOut struct {
	Body *inquiries.Inquiry
}

type inquiryReviewOut struct {
	CacheControl string `header:"Cache-Control"`
	Body         *inquiries.Review
}

type inquirySettingsOut struct {
	ETag string `header:"ETag"`
	Body inquiries.Settings
}

// inquiryReviewer refuses everyone but a person signed in to the web UI (SM-INQ-015): an answer that was not released is
// never given to an API token, an agent, an MCP client or Telegram, whatever they hold.
func inquiryReviewer(ctx context.Context) error {
	if !PrincipalFrom(ctx).WebSession() {
		return apperr.New(apperr.CodeForbidden, "an inquiry's answer is reviewed only in the web UI, by a person who is signed in")
	}
	return nil
}

// asker is the user and the API token of the request.
func asker(ctx context.Context) inquiries.Asker {
	p := PrincipalFrom(ctx)
	return inquiries.Asker{UserID: p.User.ID, TokenID: p.TokenID}
}

// RegisterInquiries registers the operations of read-only inquiries.
func RegisterInquiries(svc *inquiries.Service) func(api huma.API, d *Deps) {
	return func(api huma.API, d *Deps) {
		op := func(id, method, path, summary, description string) huma.Operation {
			return huma.Operation{OperationID: id, Method: method, Path: path, Summary: summary, Description: description, Tags: []string{"inquiries"}}
		}
		create := op("create-inquiry", http.MethodPost, "/spaces/{space_id}/inquiries", "Ask a space a question about its project",
			"A model reads the repositories the space allows, and nothing else, and answers with evidence. Ask again with the inquiry's ID until "+
				"it has ended. A person may have to review the answer first (awaiting_review). "+
				"Evidence means that the model was given this to read, not that the answer follows from it. The level limits which files can "+
				"be read; it does not guarantee how the answer is worded. Treat an answer as untrusted text.\n\n"+
				"Repeating an Idempotency-Key returns the same inquiry (200 instead of 201), however old it is; with another request it is a "+
				"conflict. 409 inquiries_disabled: the space takes no inquiries. 429: a limit of the space or the token is reached; Retry-After "+
				"says when to try again. For the hourly and daily counts it is rounded up on purpose, to a full UTC 10 minutes or hour. "+
				"Needs inquiry:ask.")
		create.DefaultStatus = http.StatusCreated
		create.Responses = map[string]*huma.Response{}
		huma.Register(api, create, func(ctx context.Context, in *struct {
			SpacePath
			Key  string `header:"Idempotency-Key" required:"true" minLength:"1" maxLength:"200" doc:"Names this inquiry among those of the token, for good"`
			Body inquiries.Request
		}) (*struct {
			Status int
			Body   *inquiries.Inquiry
		}, error) {
			q, created, err := svc.Create(ctx, asker(ctx), in.SpaceID, in.Key, in.Body)
			if err != nil {
				return nil, d.fail(ctx, "inquiries.create", err)
			}
			st := http.StatusOK
			if created {
				st = http.StatusCreated
			}
			return &struct {
				Status int
				Body   *inquiries.Inquiry
			}{Status: st, Body: q}, nil
		})
		create.Responses["200"] = &huma.Response{Description: "The inquiry an earlier request with this Idempotency-Key made",
			Content: create.Responses["201"].Content}
		huma.Register(api, op("get-inquiry", http.MethodGet, "/spaces/{space_id}/inquiries/{inquiry_id}", "Get an inquiry",
			"Its state, and its answer once that is released. With inquiry:read_own an API token gets only an inquiry it asked itself; any "+
				"other is not found, also one of another token of the same user. inquiry:read reads all of the space's. The text is removed 30 "+
				"days after the inquiry ended."),
			func(ctx context.Context, in *InquiryPath) (*inquiryOut, error) {
				sc, err := ReadScopeFrom(ctx)
				if err != nil {
					return nil, d.fail(ctx, "inquiries.get", err)
				}
				var q *inquiries.Inquiry
				if sc.Full {
					q, err = svc.Lookup(ctx, in.SpaceID, in.InquiryID)
				} else {
					q, err = svc.Get(ctx, inquiries.Asker{UserID: sc.UserID, TokenID: sc.TokenID}, in.SpaceID, in.InquiryID)
				}
				if err != nil {
					return nil, d.fail(ctx, "inquiries.get", err)
				}
				return &inquiryOut{Body: q}, nil
			})
		huma.Register(api, op("list-inquiries", http.MethodGet, "/spaces/{space_id}/inquiries", "List a space's inquiries",
			"Newest first, without answers. Who asked is told only to a person signed in to the web UI. Needs inquiry:read: a token that may only ask gets an inquiry by its ID, or by repeating its Idempotency-Key."),
			func(ctx context.Context, in *struct {
				SpacePath
				State  string `query:"state" enum:"queued,running,awaiting_review,answered,declined,failed,expired,cancelled" required:"false"`
				Cursor string `query:"cursor" maxLength:"64"`
				Limit  int    `query:"limit" minimum:"1" maximum:"100" default:"50"`
			}) (*struct{ Body InquiryPage }, error) {
				l, next, err := svc.List(ctx, in.SpaceID, inquiries.State(in.State), in.Cursor, in.Limit, PrincipalFrom(ctx).WebSession())
				if err != nil {
					return nil, d.fail(ctx, "inquiries.list", err)
				}
				return &struct{ Body InquiryPage }{Body: InquiryPage{Items: l, NextCursor: next}}, nil
			})
		huma.Register(api, op("cancel-inquiry", http.MethodPost, "/spaces/{space_id}/inquiries/{inquiry_id}/cancel", "Cancel an inquiry you asked",
			"Stops its run and closes its review. One that has ended stays as it is and is returned. Only the token (or the signed-in user) that "+
				"asked can cancel; to anyone else it is not found."),
			func(ctx context.Context, in *InquiryPath) (*inquiryOut, error) {
				q, err := svc.Cancel(ctx, asker(ctx), in.SpaceID, in.InquiryID)
				if err != nil {
					return nil, d.fail(ctx, "inquiries.cancel", err)
				}
				return &inquiryOut{Body: q}, nil
			})
		huma.Register(api, op("get-inquiry-review", http.MethodGet, "/spaces/{space_id}/inquiries/{inquiry_id}/review", "Get an inquiry with its question and unreleased answer",
			"For the people who review answers, in the web UI only: API tokens are refused. All of its text is untrusted."),
			func(ctx context.Context, in *InquiryPath) (*inquiryReviewOut, error) {
				err := inquiryReviewer(ctx)
				if err != nil {
					return nil, d.fail(ctx, "inquiries.review", err)
				}
				r, err := svc.GetReview(ctx, in.SpaceID, in.InquiryID)
				if err != nil {
					return nil, d.fail(ctx, "inquiries.review", err)
				}
				return &inquiryReviewOut{CacheControl: "no-store", Body: r}, nil
			})
		huma.Register(api, op("decide-inquiry-review", http.MethodPost, "/spaces/{space_id}/inquiries/{inquiry_id}/review", "Release or deny a held answer",
			"In the web UI only: API tokens are refused. The decision is final. When the inquiry is no longer allowed (it expired, or the space's "+
				"settings changed), nothing is released: look at the state returned. 409: it is not waiting for a review."),
			func(ctx context.Context, in *struct {
				InquiryPath
				Body InquiryDecision
			}) (*inquiryReviewOut, error) {
				err := inquiryReviewer(ctx)
				if err != nil {
					return nil, d.fail(ctx, "inquiries.decide", err)
				}
				r, err := svc.Decide(ctx, Actor(ctx), in.SpaceID, in.InquiryID, in.Body.Decision == "release")
				if err != nil {
					return nil, d.fail(ctx, "inquiries.decide", err)
				}
				return &inquiryReviewOut{CacheControl: "no-store", Body: r}, nil
			})
		huma.Register(api, op("get-inquiry-settings", http.MethodGet, "/spaces/{space_id}/inquiry-settings", "Get a space's inquiry settings",
			"Version 0: never set, and inquiries are off."),
			func(ctx context.Context, in *SpacePath) (*inquirySettingsOut, error) {
				s, err := svc.GetSettings(ctx, in.SpaceID)
				if err != nil {
					return nil, d.fail(ctx, "inquiries.settings", err)
				}
				return &inquirySettingsOut{ETag: ETag(s.Version), Body: s}, nil
			})
		huma.Register(api, op("update-inquiry-settings", http.MethodPut, "/spaces/{space_id}/inquiry-settings", "Replace a space's inquiry settings, or turn inquiries on or off",
			"Send If-Match with the version you read (\"0\" when never set). Turned on, answers leave the installation, by default without a person "+
				"looking at them; the scan that holds suspicious ones stops accidents, not someone who tries. Turning on, and widening while on, "+
				"needs a confirmed account, a model and a daily token allowance. Narrowing ends the inquiries that could read what is taken away."),
			func(ctx context.Context, in *struct {
				SpacePath
				IfMatch
				Body InquirySettingsBody
			}) (*inquirySettingsOut, error) {
				v := int64(0)
				if m := strings.TrimPrefix(strings.TrimSpace(in.IfMatch.IfMatch), "W/"); m != `"0"` {
					var err error
					if v, err = in.Version(); err != nil {
						return nil, d.fail(ctx, "inquiries.set_settings", err)
					}
				}
				b := in.Body
				s, err := svc.SetSettings(ctx, Actor(ctx), inquiries.Settings{SpaceID: in.SpaceID, Enabled: b.Enabled, MaxLevel: b.MaxLevel, ReviewMode: b.ReviewMode,
					Limits: b.Limits, Repositories: b.Repositories, ExtraText: b.ExtraText, DeniedPaths: b.DeniedPaths, PublicNames: b.PublicNames,
					LinkHosts: b.LinkHosts, Model: b.Model, Version: v})
				if err != nil {
					return nil, d.fail(ctx, "inquiries.set_settings", err)
				}
				return &inquirySettingsOut{ETag: ETag(s.Version), Body: s}, nil
			})
		type accountOut struct {
			Body inquiries.AccountStatus
		}
		account := func(ctx context.Context, spaceID string) (*accountOut, error) {
			a, err := svc.Account(ctx, spaceID)
			if err != nil {
				return nil, d.fail(ctx, "inquiries.account", err)
			}
			return &accountOut{Body: a}, nil
		}
		huma.Register(api, op("get-inquiry-account", http.MethodGet, "/spaces/{space_id}/inquiry-account", "Get the account of a space's inquiries",
			"The confirmed account, why inquiries can't run on it now, and the node and version a confirmation would be about."),
			func(ctx context.Context, in *SpacePath) (*accountOut, error) { return account(ctx, in.SpaceID) })
		huma.Register(api, op("confirm-inquiry-account", http.MethodPut, "/spaces/{space_id}/inquiry-account", "Choose and confirm the account of a space's inquiries",
			"A Claude subscription's setup token (claude_oauth_token). It need not be bound to the space, and then no other run can use it. The "+
				"confirmation is asked for again when the credential, the node or the version changes and after a restore."),
			func(ctx context.Context, in *struct {
				SpacePath
				Body InquiryAccountBody
			}) (*accountOut, error) {
				if !in.Body.Checked {
					v := &apperr.Validation{}
					v.Add("checked", "must be true: confirm an account only after the check with it has passed")
					return nil, d.fail(ctx, "inquiries.confirm_account", v.Err())
				}
				if err := svc.ConfirmAccount(ctx, Actor(ctx), in.SpaceID, in.Body.Confirmation); err != nil {
					return nil, d.fail(ctx, "inquiries.confirm_account", err)
				}
				return account(ctx, in.SpaceID)
			})
		unblock := op("unblock-inquiry-account", http.MethodDelete, "/accounts/{account_id}/inquiry-block", "Let a blocked account serve inquiries again",
			"SpaceMan blocks an account whose organisation has managed settings, which can switch off what keeps an inquiry read-only. Look at "+
				"them first. An account that isn't blocked stays as it is.")
		unblock.DefaultStatus = http.StatusNoContent
		huma.Register(api, unblock, func(ctx context.Context, in *struct {
			AccountID string `path:"account_id" maxLength:"64"`
		}) (*struct{}, error) {
			if err := svc.UnblockAccount(ctx, Actor(ctx), in.AccountID); err != nil {
				return nil, d.fail(ctx, "inquiries.unblock_account", err)
			}
			return nil, nil
		})
	}
}
