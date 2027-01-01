// Package attachments stores files that people and agents attach to inbox items, tasks, human actions, comments and
// messages (SM-ATT-001…006, ADR-0013). Content is content-addressed in a blob store; each upload is a row in its space,
// counted against the space's quota and referenced by the items that use it. Unreferenced uploads are removed after a
// grace period, and content is removed once no row points to it.
package attachments

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"path"
	"strings"
	"time"
	"unicode"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// URIScheme prefixes attachment references in Markdown bodies: spaceman://attachment/<id>.
const URIScheme = "spaceman://attachment/"

// UnreferencedGrace is how long an upload may stay unreferenced before garbage collection removes it.
const UnreferencedGrace = 24 * time.Hour

// Attachment is one uploaded file.
type Attachment struct {
	ID         string    `json:"id"`
	SpaceID    string    `json:"space_id"`
	Name       string    `json:"name"`
	Size       int64     `json:"size"`
	MIME       string    `json:"mime" doc:"Media type sniffed from the content (never the uploader's claim)"`
	SHA256     string    `json:"sha256"`
	UploadedBy string    `json:"uploaded_by"`
	CreatedAt  time.Time `json:"created_at"`
	// UploadedToken is the API token that uploaded the file, "" for none. Only an upload sets it; reads leave it out.
	UploadedToken string `json:"-"`
	// Inline reports whether browsers may display it inline (raster images only); everything else is downloaded.
	Inline bool `json:"inline"`
}

// Options configure the service.
type Options struct {
	MaxBytes   int64 // per upload
	QuotaBytes int64 // per space
	// QuotaFor returns a space's effective quota inside the upload transaction (the limits model, ADR-0036); nil or a
	// non-positive result uses QuotaBytes.
	QuotaFor func(ctx context.Context, q *db.Queries, spaceID string) int64
	Clock    clock.Clock
	Log      *slog.Logger // nil: the default logger
}

// Service manages attachments.
type Service struct {
	s     *store.Store
	blobs Blobs
	audit *audit.Writer
	o     Options
}

// New returns the service.
func New(s *store.Store, blobs Blobs, aw *audit.Writer, o Options) *Service {
	if o.MaxBytes <= 0 {
		o.MaxBytes = 25 << 20
	}
	if o.QuotaBytes <= 0 {
		o.QuotaBytes = 1 << 30
	}
	if o.Clock == nil {
		o.Clock = clock.System{}
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	return &Service{s: s, blobs: blobs, audit: aw, o: o}
}

// MaxBytes is the per-upload limit.
func (svc *Service) MaxBytes() int64 { return svc.o.MaxBytes }

var errNotFound = apperr.New(apperr.CodeNotFound, "attachment not found")

// inlineTypes are the only types served inline (ADR-0013): raster images. SVG and HTML are always downloads.
var inlineTypes = map[string]bool{"image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true}

// InlineAllowed reports whether a sniffed media type may be displayed inline.
func InlineAllowed(mime string) bool { return inlineTypes[mime] }

// CleanName makes an uploaded file name safe to store and to put in a Content-Disposition header.
func CleanName(name string) string {
	name = path.Base(strings.ReplaceAll(name, "\\", "/"))
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '"' || r == '/' {
			return -1
		}
		return r
	}, name)
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." {
		name = "file"
	}
	if r := []rune(name); len(r) > 200 {
		name = string(r[:200])
	}
	return name
}

// Upload stores one file in a space. The content is written before the transaction (no I/O inside it); a rejected
// upload leaves unreferenced content that garbage collection removes.
func (svc *Service) Upload(ctx context.Context, actor audit.Actor, spaceID, name string, r io.Reader) (*Attachment, error) {
	return svc.UploadWith(ctx, actor, "", spaceID, name, r)
}

// UploadWith is Upload for a request that used an API token ("" for none): the token is recorded, so that CheckOwn
// recognizes its uploads.
func (svc *Service) UploadWith(ctx context.Context, actor audit.Actor, tokenID, spaceID, name string, r io.Reader) (*Attachment, error) {
	return svc.upload(ctx, actor, tokenID, spaceID, name, "", r, nil)
}

// upload is UploadWith with a type the uploader claims (contentType) and, unless nil, a check of the written content
// before it is recorded.
func (svc *Service) upload(ctx context.Context, actor audit.Actor, tokenID, spaceID, name, hint string, r io.Reader, check func(Content) error) (*Attachment, error) {
	c, err := svc.WriteContent(ctx, r)
	if err != nil {
		return nil, err
	}
	if check != nil {
		if err := check(c); err != nil {
			return nil, err
		}
	}
	a := svc.Prepare(actor, spaceID, name, c, hint)
	a.UploadedToken = tokenID
	return svc.register(ctx, actor, a)
}

// Register records content already written with WriteContent as an attachment of a space, checking the space and its
// quota and auditing the upload. The media type is sniffed from the content's first bytes; hint (a type the uploader
// claims) refines it only where sniffing cannot tell (contentType).
func (svc *Service) Register(ctx context.Context, actor audit.Actor, spaceID, name string, c Content, hint string) (*Attachment, error) {
	return svc.register(ctx, actor, svc.Prepare(actor, spaceID, name, c, hint))
}

func (svc *Service) register(ctx context.Context, actor audit.Actor, a *Attachment) (*Attachment, error) {
	if err := svc.s.W().TxNamed(ctx, "attachments.upload", func(tx *store.Tx) error { return svc.RegisterTx(ctx, tx, actor, a) }); err != nil {
		return nil, err
	}
	return a, nil
}

// Prepare describes the attachment that content would be in a space, without recording it: RegisterTx does that. With the
// two, a caller knows the attachment's ID before the transaction that records it with what uses it.
func (svc *Service) Prepare(actor audit.Actor, spaceID, name string, c Content, hint string) *Attachment {
	mime := contentType(c.Head, hint)
	return &Attachment{ID: ids.New(ids.Attachment), SpaceID: spaceID, Name: CleanName(name), Size: c.Size, MIME: mime, SHA256: c.SHA256,
		UploadedBy: actor.ID, Inline: InlineAllowed(mime)}
}

// RegisterTx is Register, inside the caller's transaction, for an attachment from Prepare.
func (svc *Service) RegisterTx(ctx context.Context, tx *store.Tx, actor audit.Actor, a *Attachment) error {
	sp, err := tx.Q.GetSpace(ctx, a.SpaceID)
	if errors.Is(err, sql.ErrNoRows) {
		return apperr.New(apperr.CodeNotFound, "space not found")
	} else if err != nil {
		return err
	}
	if sp.State == "archived" {
		return apperr.New(apperr.CodePrecondition, "the space is archived")
	}
	used, err := tx.Q.SpaceAttachmentBytes(ctx, a.SpaceID)
	if err != nil {
		return err
	}
	quota := svc.o.QuotaBytes
	if svc.o.QuotaFor != nil {
		if n := svc.o.QuotaFor(ctx, tx.Q, a.SpaceID); n > 0 {
			quota = n
		}
	}
	if used+a.Size > quota {
		return apperr.New(apperr.CodePrecondition, "the space's attachment quota (%d bytes) is full", quota)
	}
	a.CreatedAt = tx.Now
	if err := tx.Q.InsertAttachment(ctx, db.InsertAttachmentParams{ID: a.ID, SpaceID: a.SpaceID, Sha256: a.SHA256, Size: a.Size, Mime: a.MIME,
		Name: a.Name, UploadedBy: actor.ID, UploadedTokenID: sql.NullString{String: a.UploadedToken, Valid: true}, CreatedAt: tx.NowMicros()}); err != nil {
		return err
	}
	if actor.Type == audit.ActorSystem {
		return nil // retained event payloads: the delivery history records them, the audit log stays about people
	}
	_, err = svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: "attachment.uploaded", Target: audit.Target{Type: "attachment", ID: a.ID},
		Details: map[string]any{"space_id": a.SpaceID, "name": a.Name, "size": a.Size, "mime": a.MIME}})
	return err
}

// FromRow converts a stored attachment (for packages that list attachments by owner in their own reads).
func FromRow(r db.Attachment) *Attachment { return fromRow(r) }

func fromRow(r db.Attachment) *Attachment {
	return &Attachment{ID: r.ID, SpaceID: r.SpaceID, Name: r.Name, Size: r.Size, MIME: r.Mime, SHA256: r.Sha256, UploadedBy: r.UploadedBy,
		CreatedAt: time.UnixMicro(r.CreatedAt).UTC(), Inline: InlineAllowed(r.Mime)}
}

// Get returns an attachment of a space (an attachment of another space is not found).
func (svc *Service) Get(ctx context.Context, spaceID, id string) (*Attachment, error) {
	r, err := svc.s.R().GetAttachment(ctx, id)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && r.SpaceID != spaceID) {
		return nil, errNotFound
	} else if err != nil {
		return nil, err
	}
	return fromRow(r), nil
}

// GetFiled returns an attachment only while it is handed over (ADR-0132) for a task that an inbox item filed by the user's
// API token is linked to. Anything else is not found, exactly like a missing attachment: one query decides.
func (svc *Service) GetFiled(ctx context.Context, spaceID, id, userID, tokenID string) (*Attachment, error) {
	if userID == "" || tokenID == "" {
		return nil, errNotFound
	}
	r, err := svc.s.R().GetFiledRequesterAttachment(ctx, db.GetFiledRequesterAttachmentParams{ID: id, SpaceID: spaceID, UserID: userID, TokenID: tokenID})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNotFound
	} else if err != nil {
		return nil, err
	}
	return fromRow(r), nil
}

// Open returns an attachment and its content.
func (svc *Service) Open(ctx context.Context, spaceID, id string) (*Attachment, io.ReadSeekCloser, error) {
	a, err := svc.Get(ctx, spaceID, id)
	return svc.content(ctx, a, err)
}

// OpenFiled is Open for what GetFiled returns.
func (svc *Service) OpenFiled(ctx context.Context, spaceID, id, userID, tokenID string) (*Attachment, io.ReadSeekCloser, error) {
	a, err := svc.GetFiled(ctx, spaceID, id, userID, tokenID)
	return svc.content(ctx, a, err)
}

func (svc *Service) content(ctx context.Context, a *Attachment, err error) (*Attachment, io.ReadSeekCloser, error) {
	if err != nil {
		return nil, nil, err
	}
	rc, err := svc.blobs.Open(ctx, a.SHA256)
	if err != nil {
		return nil, nil, err
	}
	return a, rc, nil
}

// OpenContent returns stored content by its SHA-256 (the space export reads it for rows of its own snapshot).
func (svc *Service) OpenContent(ctx context.Context, sha256 string) (io.ReadSeekCloser, error) {
	return svc.blobs.Open(ctx, sha256)
}

func errNotOfSpace(id string) error {
	return apperr.New(apperr.CodeInvalid, "attachment %q is not an attachment of this space", id)
}

// CheckOwn is the check of attachment references for a caller that may not read the space's attachments: each must be a file
// the user uploaded to the space with this very API token (without one, when tokenID is ""), or, with filed, one GetFiled
// returns to the token. Any other is refused with the error Reference has for an unknown ID. Uploads from before the token
// was recorded are nobody's own.
func CheckOwn(ctx context.Context, q *db.Queries, spaceID, userID, tokenID string, filed bool, attachmentIDs []string) error {
	for _, id := range attachmentIDs {
		if userID == "" {
			return errNotOfSpace(id)
		}
		own, err := q.IsOwnUpload(ctx, db.IsOwnUploadParams{ID: id, SpaceID: spaceID, UserID: userID, TokenID: sql.NullString{String: tokenID, Valid: true}})
		if err != nil {
			return err
		}
		if own {
			continue
		}
		if !filed || tokenID == "" {
			return errNotOfSpace(id)
		}
		_, err = q.GetFiledRequesterAttachment(ctx, db.GetFiledRequesterAttachmentParams{ID: id, SpaceID: spaceID, UserID: userID, TokenID: tokenID})
		if errors.Is(err, sql.ErrNoRows) {
			return errNotOfSpace(id)
		} else if err != nil {
			return err
		}
	}
	return nil
}

// Reference records, inside the caller's transaction, that an item uses attachments. Every attachment must belong to the
// item's space.
func Reference(ctx context.Context, tx *store.Tx, spaceID, ownerKind, ownerID string, attachmentIDs []string) error {
	for _, id := range attachmentIDs {
		r, err := tx.Q.GetAttachment(ctx, id)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && r.SpaceID != spaceID) {
			return errNotOfSpace(id)
		} else if err != nil {
			return err
		}
		if err := tx.Q.InsertAttachmentRef(ctx, db.InsertAttachmentRefParams{AttachmentID: id, OwnerKind: ownerKind, OwnerID: ownerID,
			CreatedAt: tx.NowMicros()}); err != nil {
			return err
		}
	}
	return nil
}

// ListByOwner returns the attachments an item references.
func (svc *Service) ListByOwner(ctx context.Context, ownerKind, ownerID string) ([]*Attachment, error) {
	rows, err := svc.s.R().ListAttachmentsByOwner(ctx, db.ListAttachmentsByOwnerParams{OwnerKind: ownerKind, OwnerID: ownerID})
	if err != nil {
		return nil, err
	}
	out := make([]*Attachment, 0, len(rows))
	for _, r := range rows {
		out = append(out, fromRow(r))
	}
	return out, nil
}

// ByOwners returns the attachments of several items of one owner kind, keyed by owner ID, in one query (list views).
func ByOwners(ctx context.Context, q *db.Queries, ownerKind string, ownerIDs []string) (map[string][]*Attachment, error) {
	out := map[string][]*Attachment{}
	if len(ownerIDs) == 0 {
		return out, nil
	}
	rows, err := q.ListAttachmentsByOwners(ctx, db.ListAttachmentsByOwnersParams{OwnerKind: ownerKind, OwnerIds: ownerIDs})
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		out[r.OwnerID] = append(out[r.OwnerID], fromRow(db.Attachment{ID: r.ID, SpaceID: r.SpaceID, Sha256: r.Sha256, Size: r.Size, Mime: r.Mime, Name: r.Name,
			UploadedBy: r.UploadedBy, CreatedAt: r.CreatedAt}))
	}
	return out, nil
}

// GC removes expired upload URLs and uploads that nothing referenced within UnreferencedGrace, then content no upload
// points to. A file handed to a requester is not unreferenced, nor is one taken back within UnreferencedGrace (ADR-0132).
// Content touched within the last hour is kept (a concurrent upload of the same bytes).
func (svc *Service) GC(ctx context.Context) (removedRows int64, removedBlobs int, err error) {
	now := svc.o.Clock.Now()
	err = svc.s.W().TxNamed(ctx, "attachments.gc", func(tx *store.Tx) error {
		if _, err := tx.Q.DeleteExpiredAttachmentUploads(ctx, now.UnixMicro()); err != nil {
			return err
		}
		removedRows, err = tx.Q.DeleteUnreferencedAttachments(ctx, now.Add(-UnreferencedGrace).UnixMicro())
		return err
	})
	if err != nil {
		return 0, 0, err
	}
	if spool, ok := svc.blobs.(interface{ RemoveStaleSpool(time.Time) (int, error) }); ok {
		// The spool's file times are the system's, like the content's below.
		// A file that cannot be removed must not keep the content below from being collected.
		if _, err := spool.RemoveStaleSpool(time.Now().Add(-staleSpoolAge)); err != nil {
			svc.o.Log.Warn("remove stale upload files", obs.Err(err))
		}
	}
	sums, err := svc.blobs.List(ctx)
	if err != nil {
		return removedRows, 0, err
	}
	for _, sum := range sums {
		n, err := svc.s.R().CountAttachmentsBySHA(ctx, sum)
		if err != nil {
			return removedRows, removedBlobs, err
		}
		if n > 0 {
			continue
		}
		if err := svc.blobs.Remove(ctx, sum, time.Now().Add(-time.Hour)); err != nil {
			return removedRows, removedBlobs, err
		}
		removedBlobs++
	}
	return removedRows, removedBlobs, nil
}
