package attachments

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
)

// Content is file content written to the blob store that is not, or not yet, an attachment: an upload's bytes, before
// Register records them in a space. Content nothing records is removed by garbage collection (GC).
type Content struct {
	SHA256 string
	Size   int64
	// Head is the content's first bytes, for sniffing its media type.
	Head []byte
}

// WriteContent streams r into the blob store, at most the per-upload limit.
func (svc *Service) WriteContent(ctx context.Context, r io.Reader) (Content, error) {
	sum, size, head, err := svc.blobs.Write(ctx, r, svc.o.MaxBytes)
	if errors.Is(err, ErrTooLarge) {
		return Content{}, apperr.New(apperr.CodeInvalid, "attachments are limited to %d bytes", svc.o.MaxBytes)
	} else if err != nil {
		return Content{}, err
	}
	return Content{SHA256: sum, Size: size, Head: head}, nil
}

// CheckRoom reports, without changing anything, whether an upload of size bytes would be accepted in the space now: the
// per-upload limit, the space's state and its quota. Register checks again; this only refuses early, before the bytes
// are sent (ADR-0109).
func (svc *Service) CheckRoom(ctx context.Context, spaceID string, size int64) error {
	if size > svc.o.MaxBytes {
		return apperr.New(apperr.CodeInvalid, "the file is %d bytes; attachments are limited to %d bytes", size, svc.o.MaxBytes)
	}
	q := svc.s.R()
	sp, err := q.GetSpace(ctx, spaceID)
	if errors.Is(err, sql.ErrNoRows) {
		return apperr.New(apperr.CodeNotFound, "space not found")
	} else if err != nil {
		return err
	}
	if sp.State == "archived" {
		return apperr.New(apperr.CodePrecondition, "the space is archived")
	}
	used, err := q.SpaceAttachmentBytes(ctx, spaceID)
	if err != nil {
		return err
	}
	quota := svc.o.QuotaBytes
	if svc.o.QuotaFor != nil {
		if n := svc.o.QuotaFor(ctx, q, spaceID); n > 0 {
			quota = n
		}
	}
	if used+size > quota {
		return apperr.New(apperr.CodePrecondition, "the space's attachment quota (%d bytes) is full", quota)
	}
	return nil
}

// textual reports whether readers would take content of type m for text (the agent read returns such content as text,
// not base64), so a hint can't give binary content such a type.
func textual(m string) bool {
	if strings.HasPrefix(m, "text/") {
		return true
	}
	for _, s := range []string{"json", "xml", "javascript", "ecmascript", "yaml", "toml", "csv", "html", "svg", "x-sh", "/sql"} {
		if strings.Contains(m, s) {
			return true
		}
	}
	return false
}

// contentType is the media type of content starting with head. It is sniffed (ADR-0013); a hint from the uploader is
// used only where sniffing cannot tell: for content sniffed as plain text, a text type (never HTML); for content
// sniffed as unknown binary, a type that is neither text nor an image. A hint can therefore never make content inline
// (only sniffed raster images are, InlineAllowed) nor turn binary into text.
func contentType(head []byte, hint string) string {
	sniffed := http.DetectContentType(head)
	if i := strings.IndexByte(sniffed, ';'); i > 0 && !strings.HasPrefix(sniffed, "text/") {
		sniffed = sniffed[:i]
	}
	h, params, err := mime.ParseMediaType(strings.TrimSpace(hint))
	if err != nil || len(params) > 0 || len(h) > 100 {
		return sniffed
	}
	switch {
	case strings.HasPrefix(sniffed, "text/plain"):
		if strings.HasPrefix(h, "text/") && h != "text/html" {
			return h + strings.TrimPrefix(sniffed, "text/plain") // the sniffed charset stays
		}
		if h == "application/json" && sniffed == "text/plain; charset=utf-8" {
			return h
		}
	case sniffed == "application/octet-stream":
		if !textual(h) && !strings.HasPrefix(h, "image/") && h != "application/octet-stream" {
			return h
		}
	}
	return sniffed
}
