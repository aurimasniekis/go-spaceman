package attachments

import (
	"bytes"
	"context"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// ADR-0109: CheckRoom refuses, without changing anything, what Register would refuse: over the upload limit, a space
// that is unknown or archived, a full quota (the QuotaFor limit when set). Register records written content with the
// hint applied and checks the quota again.
func TestCheckRoomAndRegister(t *testing.T) {
	f := newFx(t, Options{MaxBytes: 100, QuotaBytes: 150})
	is := func(err error, want apperr.Code) {
		t.Helper()
		if apperr.CodeOf(err) != want {
			t.Fatalf("got %v, want %s", err, want)
		}
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(f.svc.CheckRoom(f.ctx, "spc_a", 100))
	is(f.svc.CheckRoom(f.ctx, "spc_a", 101), apperr.CodeInvalid)
	is(f.svc.CheckRoom(f.ctx, "spc_missing", 1), apperr.CodeNotFound)
	_, err := f.svc.WriteContent(f.ctx, bytes.NewReader(make([]byte, 101)))
	is(err, apperr.CodeInvalid)

	c, err := f.svc.WriteContent(f.ctx, bytes.NewReader([]byte("# notes\n")))
	must(err)
	a, err := f.svc.Register(f.ctx, actor, "spc_a", "notes.md", c, "text/markdown")
	must(err)
	if a.MIME != "text/markdown; charset=utf-8" || a.Size != 8 || a.Inline {
		t.Fatalf("registered %+v", a)
	}
	big, err := f.svc.WriteContent(f.ctx, bytes.NewReader(make([]byte, 100)))
	must(err)
	must(f.svc.CheckRoom(f.ctx, "spc_a", 100))
	_, err = f.svc.Register(f.ctx, actor, "spc_a", "a.bin", big, "")
	must(err)
	is(f.svc.CheckRoom(f.ctx, "spc_a", 100), apperr.CodePrecondition)
	_, err = f.svc.Register(f.ctx, actor, "spc_a", "b.bin", big, "")
	is(err, apperr.CodePrecondition)

	// The QuotaFor limit wins when it is set.
	f.svc.o.QuotaFor = func(context.Context, *db.Queries, string) int64 { return 1 << 20 }
	must(f.svc.CheckRoom(f.ctx, "spc_a", 100))

	must(f.s.W().TxNamed(f.ctx, "test.archive", func(tx *store.Tx) error {
		_, err := tx.SQL.ExecContext(f.ctx, `UPDATE spaces SET state = 'archived' WHERE id = 'spc_b'`)
		return err
	}))
	is(f.svc.CheckRoom(f.ctx, "spc_b", 1), apperr.CodePrecondition)
}

// ADR-0109: the uploader's hint refines only what sniffing can't tell, and never makes content inline or binary text.
func TestContentTypeHint(t *testing.T) {
	png := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")
	text := []byte("# Title\nhello\n")
	bin := []byte{0x00, 0x01, 0x02, 0xfe, 0xff, 0x10}
	html := []byte("<html><body>x</body></html>")
	for _, tc := range []struct {
		head       []byte
		hint, want string
	}{
		{png, "", "image/png"},
		{png, "text/plain", "image/png"},
		{png, "application/pdf", "image/png"},
		{text, "", "text/plain; charset=utf-8"},
		{text, "text/markdown", "text/markdown; charset=utf-8"},
		{text, "text/csv", "text/csv; charset=utf-8"},
		{text, "application/json", "application/json"},
		{text, "text/html", "text/plain; charset=utf-8"},
		{text, "image/png", "text/plain; charset=utf-8"},
		{text, "text/markdown; charset=latin1", "text/plain; charset=utf-8"},
		{text, "not a type", "text/plain; charset=utf-8"},
		{bin, "", "application/octet-stream"},
		{bin, "application/x-sqlite3", "application/x-sqlite3"},
		{bin, "image/png", "application/octet-stream"},
		{bin, "image/svg+xml", "application/octet-stream"},
		{bin, "text/plain", "application/octet-stream"},
		{html, "text/plain", "text/html; charset=utf-8"},
		{bin, "application/xml", "application/octet-stream"},
		{bin, "application/vnd.x+json", "application/octet-stream"},
		{bin, "application/javascript", "application/octet-stream"},
		{[]byte("\xfe\xff\x00#\x00 \x00x"), "text/markdown", "text/markdown; charset=utf-16be"},
		{[]byte("\xfe\xff\x00{\x00}"), "application/json", "text/plain; charset=utf-16be"},
	} {
		got := contentType(tc.head, tc.hint)
		if got != tc.want {
			t.Errorf("contentType(%q, %q) = %q, want %q", tc.head, tc.hint, got, tc.want)
		}
		if InlineAllowed(got) && tc.hint != "" && got != contentType(tc.head, "") {
			t.Errorf("the hint %q made %q inline", tc.hint, got)
		}
	}
}
