package api

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/attachments"
	"github.com/aurimasniekis/go-spaceman/internal/authz"
)

// AttachmentRules are the authorization rules of the attachment operations (SM-ATT-004: authorization matches the
// owning space).
var AttachmentRules = map[string]Rule{
	"upload-attachment": InSpace(authz.AttachmentWrite),
	// Only for API tokens (the handler); the upload itself is uploadURLs, which has no principal to check a rule with.
	"create-attachment-upload": InSpace(authz.AttachmentWrite),
	// An API token holding attachment:read_own instead of attachment:read reads only files handed over for the items it filed
	// (ADR-0132).
	"get-attachment": InSpaceOwn(authz.AttachmentRead, authz.AttachmentReadOwn),
}

// AttachmentPath identifies an attachment of a space.
type AttachmentPath struct {
	SpaceID      string `path:"space_id" maxLength:"64"`
	AttachmentID string `path:"attachment_id" maxLength:"64"`
}

// AttachmentOut is an attachment with the URL that serves its content.
type AttachmentOut struct {
	*attachments.Attachment
	URL string `json:"url" doc:"Content URL (same origin); Markdown bodies reference the attachment as spaceman://attachment/<id>"`
	URI string `json:"uri" doc:"The spaceman://attachment/<id> reference to put in Markdown bodies"`
}

func attachmentOut(a *attachments.Attachment) *AttachmentOut {
	return &AttachmentOut{Attachment: a, URL: fmt.Sprintf("%s/spaces/%s/attachments/%s/content", Prefix, a.SpaceID, a.ID),
		URI: attachments.URIScheme + a.ID}
}

// checkAttachments checks the attachment IDs a caller names in something it writes. With attachment:read any attachment of
// the space passes (attachments.Reference checks the space); without it only the caller's own (attachments.CheckOwn). Every
// operation that takes attachment_ids calls it.
func (d *Deps) checkAttachments(ctx context.Context, spaceID string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	p := PrincipalFrom(ctx)
	if d.Authz == nil || p == nil {
		return apperr.New(apperr.CodeForbidden, "forbidden")
	}
	if d.Authz.AllowedAll(p.Subjects(), spaceID, authz.AttachmentRead) {
		return nil
	}
	user := ""
	if p.User != nil {
		user = p.User.ID
	}
	return attachments.CheckOwn(ctx, d.Store.R(), spaceID, user, p.TokenID, d.Authz.AllowedAll(p.Subjects(), spaceID, authz.AttachmentReadOwn), ids)
}

// attachmentIDsHint ends the description of every operation that takes attachment_ids: how a caller gets one.
const attachmentIDsHint = "An attachment ID comes from uploading the file: over MCP open a URL with create_attachment_upload and send the file there, " +
	"over the API use upload-attachment (a run in a space uses spaceman_attachment_upload)."

// UploadBodyReadTimeout is the total time an attachment upload's body may take to arrive. Every other operation keeps
// huma's 5 s default; an upload of up to http.max_upload_bytes (25 MiB by default) needs more, and 10 minutes is a
// floor of about 43 KiB/s at that size. The idle bound (http.read_idle_timeout) still applies to each read within it.
const UploadBodyReadTimeout = 10 * time.Minute

// RegisterAttachments registers the upload and metadata operations.
func RegisterAttachments(svc *attachments.Service) func(api huma.API, d *Deps) {
	return func(api huma.API, d *Deps) {
		tags := []string{"attachments"}
		huma.Register(api, huma.Operation{OperationID: "upload-attachment", Method: http.MethodPost, Path: "/spaces/{space_id}/attachments",
			Summary: "Upload an attachment", Description: "A multipart form with one `file` field. The media type is sniffed from the content. " +
				"Reference the returned `uri` (or `id`) from the item that uses it; unreferenced uploads are removed after 24 hours. " +
				"A caller without attachment:read can reference only what it uploaded itself, with the same API token, and files handed over for the inbox items it filed.",
			Tags: tags, DefaultStatus: http.StatusCreated, BodyReadTimeout: UploadBodyReadTimeout},
			func(ctx context.Context, in *struct {
				SpacePath
				IdempotencyKey
				RawBody huma.MultipartFormFiles[struct {
					File huma.FormFile `form:"file" required:"true"`
				}]
			}) (*struct{ Body *AttachmentOut }, error) {
				f := in.RawBody.Data().File
				defer func() { _ = f.Close() }()
				out, _, err := Idempotent(ctx, d, "upload-attachment", in.IdempotencyKey, map[string]any{"space": in.SpaceID, "name": f.Filename, "size": f.Size}, false,
					func() (*AttachmentOut, error) {
						a, err := svc.UploadWith(ctx, Actor(ctx), PrincipalFrom(ctx).TokenID, in.SpaceID, f.Filename, f)
						if err != nil {
							return nil, err
						}
						return attachmentOut(a), nil
					})
				if err != nil {
					return nil, d.fail(ctx, "attachments.upload", err)
				}
				return &struct{ Body *AttachmentOut }{Body: out}, nil
			})
		registerUploadURL(api, d, svc)
		huma.Register(api, huma.Operation{OperationID: "get-attachment", Method: http.MethodGet, Path: "/spaces/{space_id}/attachments/{attachment_id}",
			Summary: "Attachment metadata", Description: "The content is at the returned url. An API token with attachment:read_own instead of attachment:read " +
				"gets only a file handed over for an inbox item it filed (requester_files), metadata and content; any other is not found.", Tags: tags},
			func(ctx context.Context, in *AttachmentPath) (*struct{ Body *AttachmentOut }, error) {
				sc, err := ReadScopeFrom(ctx)
				if err != nil {
					return nil, d.fail(ctx, "attachments.get", err)
				}
				var a *attachments.Attachment
				if sc.Full {
					a, err = svc.Get(ctx, in.SpaceID, in.AttachmentID)
				} else {
					a, err = svc.GetFiled(ctx, in.SpaceID, in.AttachmentID, sc.UserID, sc.TokenID)
				}
				if err != nil {
					return nil, d.fail(ctx, "attachments.get", err)
				}
				return &struct{ Body *AttachmentOut }{Body: attachmentOut(a)}, nil
			})
	}
}

// AttachmentContent serves an attachment's bytes (SM-ATT-004): raster images inline, everything else as a download
// with a neutral type; always nosniff and a sandboxing CSP, so nothing uploaded can run in SpaceMan's origin.
func AttachmentContent(svc *attachments.Service) RawRoute {
	return RawRoute{Pattern: "GET " + Prefix + "/spaces/{space_id}/attachments/{attachment_id}/content", Perm: authz.AttachmentRead,
		Own:      authz.AttachmentReadOwn,
		Telegram: TelegramMiniApp,
		Handler: func(d *Deps) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) {
				sc, err := ReadScopeFrom(r.Context())
				var a *attachments.Attachment
				var rc io.ReadSeekCloser
				cache := "private, max-age=3600"
				switch {
				case err != nil:
				case sc.Full:
					a, rc, err = svc.Open(r.Context(), r.PathValue("space_id"), r.PathValue("attachment_id"))
				default:
					// A cache asks again each time, so a hand-over that was taken back is gone at once.
					cache = "private, no-cache"
					a, rc, err = svc.OpenFiled(r.Context(), r.PathValue("space_id"), r.PathValue("attachment_id"), sc.UserID, sc.TokenID)
				}
				if err != nil {
					writeProblem(w, newProblem(http.StatusNotFound, "not_found", "attachment not found", nil))
					return
				}
				defer func() { _ = rc.Close() }()
				h := w.Header()
				disposition := "attachment"
				ctype := "application/octet-stream"
				if a.Inline {
					disposition, ctype = "inline", a.MIME
				}
				h.Set("Content-Type", ctype)
				h.Set("Content-Disposition", fmt.Sprintf("%s; filename*=UTF-8''%s", disposition, url.PathEscape(a.Name)))
				h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
				h.Set("X-Content-Type-Options", "nosniff")
				h.Set("Cache-Control", cache)
				h.Set("ETag", `"`+a.SHA256+`"`)
				http.ServeContent(w, r, "", a.CreatedAt, rc)
			}
		}}
}
