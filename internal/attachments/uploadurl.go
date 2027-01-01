package attachments

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// One-time upload URLs (ADR-0134): an API token's holder opens one for one file, and whoever has its secret uploads that
// file once, without the token. This file keeps them; the API decides who may open and use one.

const (
	// UploadSecretPrefix starts the secret of an upload URL. No other check of a bearer accepts it.
	UploadSecretPrefix = "spaceman_up_"
	// UploadURLTTL is how long an upload URL can be used.
	UploadURLTTL = 10 * time.Minute
	// MaxOpenUploadURLs is how many unused, unexpired upload URLs one API token may have.
	MaxOpenUploadURLs = 10

	uploadSecretLen = len(UploadSecretPrefix) + 43
)

// UploadGrant is what an upload URL allows: one file of this name and size, to this space, as this user's API token.
type UploadGrant struct {
	ID      string
	SpaceID string
	UserID  string
	TokenID string
	// Channel is the audit channel the URL was opened through ("" for the API itself).
	Channel string
	Name    string
	Size    int64
	// ContentType and SHA256 (lowercase hex) are what the caller said about the content, "" for nothing.
	ContentType string
	SHA256      string
	ExpiresAt   time.Time
}

// ErrUploadURL is the one answer for an upload URL that is unknown, used, expired or not usable any more.
var ErrUploadURL = apperr.New(apperr.CodeNotFound, "this upload URL is not valid: it is unknown, was used or has expired")

func uploadSecretHash(secret string) []byte {
	h := sha256.Sum256([]byte(secret))
	return h[:]
}

// OpenUploadURL records a new upload URL for g and returns it, completed, with its secret, which is not kept. What an
// upload would be refused for now (size, archived space, quota) is refused here already.
func (svc *Service) OpenUploadURL(ctx context.Context, actor audit.Actor, g UploadGrant) (*UploadGrant, string, error) {
	if g.UserID == "" || g.TokenID == "" {
		return nil, "", apperr.New(apperr.CodeForbidden, "an upload URL needs an API token")
	}
	if err := svc.CheckRoom(ctx, g.SpaceID, g.Size); err != nil {
		return nil, "", err
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return nil, "", err
	}
	secret := UploadSecretPrefix + base64.RawURLEncoding.EncodeToString(b)
	g.ID, g.Name, g.SHA256 = ids.New(ids.Upload), CleanName(g.Name), strings.ToLower(g.SHA256)
	err := svc.s.W().TxNamed(ctx, "attachments.open_upload_url", func(tx *store.Tx) error {
		n, err := tx.Q.CountOpenAttachmentUploads(ctx, db.CountOpenAttachmentUploadsParams{TokenID: g.TokenID, Now: tx.NowMicros()})
		if err != nil {
			return err
		}
		if n >= MaxOpenUploadURLs {
			return apperr.New(apperr.CodeRateLimited, "this API token has %d unused upload URLs: use them or wait until they expire", n)
		}
		g.ExpiresAt = tx.Now.Add(UploadURLTTL).UTC()
		if err := tx.Q.InsertAttachmentUpload(ctx, db.InsertAttachmentUploadParams{ID: g.ID, SecretHash: uploadSecretHash(secret), SpaceID: g.SpaceID,
			UserID: g.UserID, TokenID: g.TokenID, Channel: g.Channel, Name: g.Name, Size: g.Size, ContentType: g.ContentType, Sha256: g.SHA256,
			CreatedAt: tx.NowMicros(), ExpiresAt: g.ExpiresAt.UnixMicro()}); err != nil {
			return err
		}
		_, err = svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: "attachment.upload_url_created",
			Target:  audit.Target{Type: "attachment_upload", ID: g.ID},
			Details: map[string]any{"space_id": g.SpaceID, "name": g.Name, "size": g.Size, "expires_at": g.ExpiresAt}})
		return err
	})
	if err != nil {
		return nil, "", err
	}
	return &g, secret, nil
}

// FindUploadURL returns what the upload URL with this ID and secret allows, or ErrUploadURL. It changes nothing.
func (svc *Service) FindUploadURL(ctx context.Context, id, secret string) (*UploadGrant, error) {
	if len(secret) != uploadSecretLen || !strings.HasPrefix(secret, UploadSecretPrefix) {
		return nil, ErrUploadURL
	}
	r, err := svc.s.R().GetAttachmentUpload(ctx, db.GetAttachmentUploadParams{SecretHash: uploadSecretHash(secret), ID: id, Now: svc.o.Clock.Now().UnixMicro()})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrUploadURL
	} else if err != nil {
		return nil, err
	}
	return &UploadGrant{ID: r.ID, SpaceID: r.SpaceID, UserID: r.UserID, TokenID: r.TokenID, Channel: r.Channel, Name: r.Name, Size: r.Size,
		ContentType: r.ContentType, SHA256: r.Sha256, ExpiresAt: time.UnixMicro(r.ExpiresAt).UTC()}, nil
}

// UploadWithURL uses an upload URL up and stores r as its file. Of several calls for one URL exactly one gets past the
// first step, and whatever happens after it the URL is gone. The content must be what g says; confirm is asked once
// all of it has arrived, right before the attachment is recorded.
func (svc *Service) UploadWithURL(ctx context.Context, actor audit.Actor, g *UploadGrant, r io.Reader, confirm func() error) (*Attachment, error) {
	err := svc.s.W().TxNamed(ctx, "attachments.take_upload_url", func(tx *store.Tx) error {
		n, err := tx.Q.TakeAttachmentUpload(ctx, db.TakeAttachmentUploadParams{ID: g.ID, Now: tx.NowMicros()})
		if err == nil && n != 1 {
			err = ErrUploadURL
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return svc.upload(ctx, actor, g.TokenID, g.SpaceID, g.Name, g.ContentType, r, func(c Content) error {
		if c.Size != g.Size {
			return apperr.New(apperr.CodeInvalid, "the file is %d bytes, but the upload URL is for %d bytes", c.Size, g.Size)
		}
		if g.SHA256 != "" && c.SHA256 != g.SHA256 {
			return apperr.New(apperr.CodeInvalid, "the file's SHA-256 is not the one the upload URL is for")
		}
		return confirm()
	})
}
