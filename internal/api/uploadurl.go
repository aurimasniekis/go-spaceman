package api

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"golang.org/x/time/rate"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/attachments"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/auth"
	"github.com/aurimasniekis/go-spaceman/internal/authz"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
)

// One-time upload URLs (ADR-0134): create-attachment-upload opens one for an API token, and a PUT to it uploads the file
// without the token. The secret is in the Authorization header, never in the URL, so no log of a path can hold it.

// UploadURLPath is where files are put: UploadURLPath + the upload's ID. Main host only.
const UploadURLPath = Prefix + "/attachment-uploads/"

// Failed requests per address, as for failed bearer authentications.
const (
	uploadURLFailRate  = rate.Limit(20.0 / 60)
	uploadURLFailBurst = 20
)

// uploadURLFilePlaceholder stands for the local file in the curl command: the server doesn't know its path, and the
// command holds no text a caller chose.
const uploadURLFilePlaceholder = "PATH_TO_FILE"

// AttachmentUploadOut is an opened upload URL.
type AttachmentUploadOut struct {
	ID            string    `json:"id"`
	URL           string    `json:"url" doc:"Send the file's bytes here as the body of one PUT request, without the API token"`
	Authorization string    `json:"authorization" doc:"The Authorization header of that request. It is the secret of the upload URL, shown once: do not log or share it"`
	ExpiresAt     time.Time `json:"expires_at" doc:"The request must start before this time"`
	MaxBytes      int64     `json:"max_bytes" doc:"The size limit of one attachment"`
	Curl          string    `json:"curl" doc:"The upload as a command for a POSIX shell: replace PATH_TO_FILE, keeping the quotes"`
}

type attachmentUploadIn struct {
	SpacePath
	IdempotencyKey
	Body struct {
		Name        string `json:"name" minLength:"1" maxLength:"255" doc:"The attachment's file name"`
		Size        int64  `json:"size" minimum:"0" doc:"The file's exact size in bytes; an upload of any other size is refused"`
		ContentType string `json:"content_type,omitempty" maxLength:"100" doc:"A hint, used only where the type can't be told from the content"`
		SHA256      string `json:"sha256,omitempty" pattern:"^[0-9a-fA-F]{64}$" doc:"The file's SHA-256 in hex; an upload with another one is refused"`
	}
}

func registerUploadURL(api huma.API, d *Deps, svc *attachments.Service) {
	huma.Register(api, huma.Operation{OperationID: "create-attachment-upload", Method: http.MethodPost, Path: "/spaces/{space_id}/attachment-uploads",
		Summary: "Open a one-time URL to upload an attachment",
		Description: "For a file that can't be sent with upload-attachment, e.g. from an MCP client: run the returned curl command where the file is. " +
			"The upload answers like upload-attachment; use its id in attachment_ids. The URL is for one file of this name and size, works once and for 10 minutes. " +
			"An upload that breaks off uses it up: open a new one. Needs an API token, which the uploaded file then belongs to; the token is checked again at the upload.",
		Tags: []string{"attachments"}, DefaultStatus: http.StatusCreated},
		func(ctx context.Context, in *attachmentUploadIn) (*struct{ Body *AttachmentUploadOut }, error) {
			p := PrincipalFrom(ctx)
			switch {
			case p.Internal():
				return nil, d.fail(ctx, "attachments.upload_url", apperr.New(apperr.CodeForbidden, "agents upload files with spaceman_attachment_upload"))
			case p.MCPClientID != "":
				// The URL works outside the MCP endpoint, where a connection is nothing (ADR-0135).
				return nil, d.fail(ctx, "attachments.upload_url", apperr.New(apperr.CodeForbidden, "an MCP client connected with OAuth can't upload files"))
			case p.TokenID == "" || p.User == nil:
				return nil, d.fail(ctx, "attachments.upload_url", apperr.New(apperr.CodeForbidden, "an upload URL needs a user's API token; use upload-attachment instead"))
			}
			base, ok := uploadURLBase(d.PublicURL)
			if !ok {
				return nil, d.fail(ctx, "attachments.upload_url", apperr.New(apperr.CodePrecondition, "no public address (public_url) is configured"))
			}
			b := in.Body
			out, _, err := Idempotent(ctx, d, "create-attachment-upload", in.IdempotencyKey, map[string]any{"space": in.SpaceID, "body": b}, true,
				func() (*AttachmentUploadOut, error) {
					actor := Actor(ctx)
					g, secret, err := svc.OpenUploadURL(ctx, actor, attachments.UploadGrant{SpaceID: in.SpaceID, UserID: p.User.ID, TokenID: p.TokenID,
						Channel: actor.Channel, Name: b.Name, Size: b.Size, ContentType: b.ContentType, SHA256: b.SHA256})
					if err != nil {
						return nil, err
					}
					o := &AttachmentUploadOut{ID: g.ID, URL: base + UploadURLPath + g.ID, Authorization: bearerPrefix + secret, ExpiresAt: g.ExpiresAt,
						MaxBytes: svc.MaxBytes()}
					o.Curl = uploadCurl(o.URL, o.Authorization)
					return o, nil
				})
			if err != nil {
				return nil, d.fail(ctx, "attachments.upload_url", err)
			}
			return &struct{ Body *AttachmentUploadOut }{Body: out}, nil
		})
}

// uploadURLBase is the configured public address without a trailing slash. Nothing of the request goes into it.
func uploadURLBase(public string) (string, bool) {
	u, err := url.Parse(public)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return "", false
	}
	return strings.TrimRight(public, "/"), true
}

// uploadCurl is the upload as a shell command. --globoff keeps curl from reading brackets in the file's name as a pattern.
func uploadCurl(u, authorization string) string {
	return "curl -sS --globoff -H " + shellQuoted("Authorization: "+authorization) + " -T " + shellQuoted(uploadURLFilePlaceholder) + " " + shellQuoted(u)
}

// shellQuoted quotes s as one word of a POSIX shell.
func shellQuoted(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// uploadURLs serves PUT UploadURLPath<id> and passes every other request on. It comes before authenticate: the request has
// no principal and no cookie counts. In this order, and nothing later happens once a step refuses:
//
//  1. a request from a browser is refused, and so is any method but PUT;
//  2. one read of the database finds the URL by the hash of its secret;
//  3. the API token it was opened with, its user and attachment:write in the space are checked as they are now;
//  4. the declared length, the space's state and its quota;
//  5. the URL is used up, and only then is the body read;
//  6. size, SHA-256 and point 3 again, then the attachment is recorded.
//
// A refusal at 2 or 3 is the same answer for every cause, and only these count towards an address's failed requests.
func (d *Deps) uploadURLs(next http.Handler) http.Handler {
	if d.UploadURLs == nil {
		return next
	}
	failures := newIPLimiter(uploadURLFailRate, uploadURLFailBurst)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := strings.CutPrefix(r.URL.Path, UploadURLPath)
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		if r.Header.Get("Origin") != "" || r.Header.Get("Sec-Fetch-Site") != "" || r.Header.Get("Sec-Fetch-Mode") != "" {
			writeProblem(w, newProblem(http.StatusForbidden, apperr.CodeForbidden, "upload URLs do not serve browsers", nil))
			return
		}
		if r.Method != http.MethodPut {
			w.Header().Set("Allow", http.MethodPut)
			writeProblem(w, newProblem(http.StatusMethodNotAllowed, "", "send the file with PUT", nil))
			return
		}
		a, err := d.putUpload(w, r, id)
		if err != nil {
			if errors.Is(err, attachments.ErrUploadURL) && !failures.allow(ClientIP(r.Context())) {
				err = errRateLimited
			}
			var p *Problem
			if !errors.As(d.fail(r.Context(), "attachments.upload_url_put", err), &p) {
				p = newProblem(http.StatusInternalServerError, "internal_error", "internal error", nil)
			}
			writeProblem(w, p)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = jsonEncode(w, attachmentOut(a))
	})
}

func (d *Deps) putUpload(w http.ResponseWriter, r *http.Request, id string) (*attachments.Attachment, error) {
	ctx := r.Context()
	secret, ok := strings.CutPrefix(r.Header.Get("Authorization"), bearerPrefix)
	if !ok {
		return nil, attachments.ErrUploadURL
	}
	g, err := d.UploadURLs.FindUploadURL(ctx, id, secret)
	if err != nil {
		return nil, err
	}
	p, err := d.uploadURLPrincipal(ctx, g)
	if err != nil {
		return nil, err
	}
	ctx = context.WithValue(obs.WithIDs(ctx, obs.UserID(p.User.ID), obs.TokenID(p.TokenID)), principalKey{}, p)
	if r.ContentLength >= 0 && r.ContentLength != g.Size {
		return nil, apperr.New(apperr.CodeInvalid, "the file is %d bytes, but the upload URL is for %d bytes", r.ContentLength, g.Size)
	}
	if err := d.UploadURLs.CheckRoom(ctx, g.SpaceID, g.Size); err != nil {
		return nil, err
	}
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(UploadBodyReadTimeout)) // real time: it is for the network connection
	a, err := d.UploadURLs.UploadWithURL(ctx, Actor(ctx), g, http.MaxBytesReader(w, r.Body, g.Size), func() error {
		_, err := d.uploadURLPrincipal(ctx, g)
		return err
	})
	if err == nil {
		_ = rc.SetReadDeadline(time.Time{})
		return a, nil
	}
	var tooLarge *http.MaxBytesError
	var timeout net.Error
	switch {
	case errors.As(err, &tooLarge):
		err = apperr.New(apperr.CodeInvalid, "the file is larger than the %d bytes the upload URL is for", g.Size)
	case errors.Is(err, io.ErrUnexpectedEOF), errors.As(err, &timeout) && timeout.Timeout():
		err = apperr.New(apperr.CodeInvalid, "the upload broke off or took too long; the upload URL is used up, open a new one")
	}
	d.log().InfoContext(ctx, "an upload through an upload URL failed", slog.String("upload.id", g.ID), slog.String("error.code", string(apperr.CodeOf(err))))
	return nil, err
}

// uploadURLPrincipal is who an upload URL acts for, if they may still upload to its space; otherwise ErrUploadURL.
func (d *Deps) uploadURLPrincipal(ctx context.Context, g *attachments.UploadGrant) (*auth.Principal, error) {
	p, err := d.Auth.TokenPrincipal(ctx, g.TokenID)
	if errors.Is(err, auth.ErrUnauthorized) {
		return nil, attachments.ErrUploadURL
	} else if err != nil {
		return nil, err
	}
	if p.User.ID != g.UserID || !d.Authz.AllowedAll(p.Subjects(), g.SpaceID, authz.AttachmentWrite) {
		return nil, attachments.ErrUploadURL
	}
	p.MCPEndpoint = g.Channel == audit.ChannelMCPEndpoint // so that the audit names the same actor
	return p, nil
}
