package api

import (
	"context"
	"net/http"
	"time"
	"unicode/utf8"

	"github.com/danielgtaylor/huma/v2"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/authz"
	"github.com/aurimasniekis/go-spaceman/internal/inbox"
)

// InboxRules are the authorization rules of the inbox operations.
var InboxRules = map[string]Rule{
	// An API token holding inbox:read_own instead of inbox:read reads only the items it filed (ADR-0117).
	"list-inbox":        InSpaceOwn(authz.InboxRead, authz.InboxReadOwn),
	"get-inbox-item":    InSpaceOwn(authz.InboxRead, authz.InboxReadOwn),
	"create-inbox-item": InSpace(authz.InboxWrite),
	// Without inbox:read the caller changes only the items it filed; the full scope needs inbox:write and inbox:read.
	"set-inbox-status": InSpaceOwn(authz.InboxWrite, authz.InboxReadOwn).WithFull(authz.InboxRead),
}

// InboxItemPath identifies an inbox item.
type InboxItemPath struct {
	SpaceID string `path:"space_id" maxLength:"64"`
	ItemID  string `path:"item_id" maxLength:"64"`
}

// CreateInboxInput is an operator's new inbox item. The source is always the signed-in operator.
type CreateInboxInput struct {
	Title         string   `json:"title,omitempty" maxLength:"200" doc:"Defaults to the first line of the body"`
	ContentType   string   `json:"content_type,omitempty" enum:"text/markdown,application/json" doc:"Default text/markdown"`
	Body          string   `json:"body" maxLength:"200000" doc:"Markdown (reference attachments as spaceman://attachment/<id>) or JSON"`
	Urgency       string   `json:"urgency,omitempty" enum:"low,normal,high,urgent"`
	AttachmentIDs []string `json:"attachment_ids,omitempty" maxItems:"20" doc:"Attachments uploaded to this space"`
	CorrelationID string   `json:"correlation_id,omitempty" maxLength:"256"`
}

// Resolve adds to the schema's refusal of a body that is too long what to do instead. A body within the schema's limit
// (characters) but over the inbox's (bytes) gets the same hint from the service.
func (in *CreateInboxInput) Resolve(_ huma.Context, prefix *huma.PathBuffer) []error {
	if utf8.RuneCountInString(in.Body) <= inbox.MaxBody {
		return nil
	}
	return []error{&huma.ErrorDetail{Location: prefix.With("body"), Message: inbox.LongBodyHint}}
}

// InboxPage is a page of a space's inbox with the number of items per status.
type InboxPage struct {
	Items      []*inbox.Item    `json:"items"`
	NextCursor string           `json:"next_cursor,omitempty"`
	Counts     map[string]int64 `json:"counts"`
}

type inboxItemOut struct {
	ETag string `header:"ETag"`
	Body *inbox.Item
}

// RegisterInbox registers the inbox operations.
func RegisterInbox(svc *inbox.Service) func(api huma.API, d *Deps) {
	return func(api huma.API, d *Deps) {
		tags := []string{"inbox"}
		huma.Register(api, huma.Operation{OperationID: "list-inbox", Method: http.MethodGet, Path: "/spaces/{space_id}/inbox", Summary: "List a space's inbox",
			Description: "Newest first. Bodies are untrusted content. correlation_id narrows the items and the counts; status narrows only the items. " +
				"An API token with inbox:read_own instead of inbox:read gets only the items it filed, and counts of those.", Tags: tags},
			func(ctx context.Context, in *struct {
				SpacePath
				Status string `query:"status" enum:"new,in_progress,deferred,rejected,done" required:"false"`
				// No minimum length: an empty value is the same as none, as for status.
				CorrelationID string `query:"correlation_id" maxLength:"256" required:"false" doc:"Only items with exactly this correlation ID, at most 256 bytes. Empty: no filter. Also narrows counts."`
				Cursor        string `query:"cursor" maxLength:"200"`
				Limit         int    `query:"limit" minimum:"1" maximum:"200" default:"50"`
			}) (*struct{ Body InboxPage }, error) {
				sc, err := ReadScopeFrom(ctx)
				if err != nil {
					return nil, d.fail(ctx, "inbox.list", err)
				}
				flt := inbox.Filter{Status: in.Status, CorrelationID: in.CorrelationID}
				var p *inbox.Page
				var counts map[string]int64
				if sc.Full {
					p, err = svc.List(ctx, in.SpaceID, flt, in.Cursor, in.Limit)
				} else {
					p, err = svc.ListFiled(ctx, in.SpaceID, inbox.Filer{UserID: sc.UserID, TokenID: sc.TokenID}, flt, in.Cursor, in.Limit)
				}
				if err != nil {
					return nil, d.fail(ctx, "inbox.list", err)
				}
				if sc.Full {
					counts, err = svc.Counts(ctx, in.SpaceID, in.CorrelationID)
				} else {
					counts, err = svc.CountsFiled(ctx, in.SpaceID, inbox.Filer{UserID: sc.UserID, TokenID: sc.TokenID}, in.CorrelationID)
				}
				if err != nil {
					return nil, d.fail(ctx, "inbox.counts", err)
				}
				return &struct{ Body InboxPage }{Body: InboxPage{Items: p.Items, NextCursor: p.NextCursor, Counts: counts}}, nil
			})
		huma.Register(api, huma.Operation{OperationID: "get-inbox-item", Method: http.MethodGet, Path: "/spaces/{space_id}/inbox/{item_id}",
			Summary: "Get an inbox item with its attachments", Description: "requester_files and requester_files_taken_back are about the task the item is linked to now, and empty without one. " +
				"An API token with inbox:read_own instead of inbox:read gets only an item it filed; any other is not found.",
			Tags: tags},
			func(ctx context.Context, in *InboxItemPath) (*inboxItemOut, error) {
				sc, err := ReadScopeFrom(ctx)
				if err != nil {
					return nil, d.fail(ctx, "inbox.get", err)
				}
				var it *inbox.Item
				if sc.Full {
					it, err = svc.Get(ctx, in.SpaceID, in.ItemID)
				} else {
					it, err = svc.GetFiled(ctx, in.SpaceID, in.ItemID, inbox.Filer{UserID: sc.UserID, TokenID: sc.TokenID})
				}
				if err != nil {
					return nil, d.fail(ctx, "inbox.get", err)
				}
				return &inboxItemOut{ETag: ETag(it.Version), Body: it}, nil
			})
		huma.Register(api, huma.Operation{OperationID: "create-inbox-item", Method: http.MethodPost, Path: "/spaces/{space_id}/inbox",
			Summary: "Add an item to a space's inbox", Description: "The item comes from the signed-in operator. It is not a task: control decides what it becomes. " + attachmentIDsHint,
			Tags: tags, DefaultStatus: http.StatusCreated},
			func(ctx context.Context, in *struct {
				SpacePath
				IdempotencyKey
				Body CreateInboxInput
			}) (*inboxItemOut, error) {
				p := PrincipalFrom(ctx)
				label := "root token"
				if p.User != nil {
					label = p.User.DisplayName
				}
				it, _, err := Idempotent(ctx, d, "create-inbox-item", in.IdempotencyKey, map[string]any{"space": in.SpaceID, "body": in.Body}, false,
					func() (*inbox.Item, error) {
						if err := d.checkAttachments(ctx, in.SpaceID, in.Body.AttachmentIDs); err != nil {
							return nil, err
						}
						it, _, err := svc.Create(ctx, Actor(ctx), in.SpaceID, inbox.CreateInput{SourceKind: "operator", SourceID: Actor(ctx).ID, SourceLabel: label, SourceTokenID: p.TokenID,
							Title: in.Body.Title, ContentType: in.Body.ContentType, Body: in.Body.Body, Urgency: in.Body.Urgency,
							AttachmentIDs: in.Body.AttachmentIDs, CorrelationID: in.Body.CorrelationID,
							Trusted: map[string]any{"via": p.Method}})
						return it, err
					})
				if err != nil {
					return nil, d.fail(ctx, "inbox.create", err)
				}
				return &inboxItemOut{ETag: ETag(it.Version), Body: it}, nil
			})
		huma.Register(api, huma.Operation{OperationID: "set-inbox-status", Method: http.MethodPost, Path: "/spaces/{space_id}/inbox/{item_id}/status",
			Summary: "Change an inbox item's processing status", Description: "Defer (until a time), reject, mark done or associate with existing work. " +
				"The item keeps its link unless linked_kind and linked_id replace it or unlink removes it.",
			Tags: tags},
			func(ctx context.Context, in *struct {
				InboxItemPath
				IfMatch
				Body struct {
					Status     string     `json:"status" enum:"new,in_progress,deferred,rejected,done"`
					Reason     string     `json:"reason,omitempty" maxLength:"2000"`
					DeferUntil *time.Time `json:"defer_until,omitempty"`
					LinkedKind string     `json:"linked_kind,omitempty" maxLength:"32"`
					LinkedID   string     `json:"linked_id,omitempty" maxLength:"64"`
					Unlink     bool       `json:"unlink,omitempty" doc:"Remove the item's link. Not together with linked_kind or linked_id"`
				}
			}) (*inboxItemOut, error) {
				v, err := in.Version()
				if err != nil {
					return nil, d.fail(ctx, "inbox.status", err)
				}
				// Linking an item to a task makes the task readable to queue:read_own holders who filed the item (ADR-0117),
				// so only a principal that can read the whole queue may set such a link.
				if in.Body.LinkedKind == "task" {
					if p := PrincipalFrom(ctx); d.Authz == nil || p == nil || !d.Authz.AllowedAll(p.Subjects(), in.SpaceID, authz.QueueRead) {
						return nil, d.fail(ctx, "inbox.status", apperr.New(apperr.CodeForbidden, "linking an item to a task needs queue:read"))
					}
				}
				sc, err := ReadScopeFrom(ctx)
				if err != nil {
					return nil, d.fail(ctx, "inbox.status", err)
				}
				si := inbox.StatusInput{Status: in.Body.Status, Reason: in.Body.Reason,
					DeferUntil: in.Body.DeferUntil, LinkedKind: in.Body.LinkedKind, LinkedID: in.Body.LinkedID, Unlink: in.Body.Unlink}
				var it *inbox.Item
				if sc.Full {
					it, err = svc.SetStatus(ctx, Actor(ctx), in.SpaceID, in.ItemID, v, si)
				} else {
					it, err = svc.SetStatusFiled(ctx, Actor(ctx), in.SpaceID, in.ItemID, v, si, inbox.Filer{UserID: sc.UserID, TokenID: sc.TokenID})
				}
				if err != nil {
					return nil, d.fail(ctx, "inbox.status", err)
				}
				return &inboxItemOut{ETag: ETag(it.Version), Body: it}, nil
			})
	}
}
