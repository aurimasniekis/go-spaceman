package attachments

import "testing"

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
