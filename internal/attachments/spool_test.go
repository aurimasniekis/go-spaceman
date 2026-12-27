package attachments

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A stop of central while an upload is written leaves a spool file; garbage collection removes it once it is old.
func TestRemoveStaleSpool(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	b := NewLocal(dir)
	if n, err := b.RemoveStaleSpool(time.Now()); err != nil || n != 0 {
		t.Fatalf("without a spool directory: %d %v", n, err)
	}
	tmp := filepath.Join(dir, "tmp")
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	for name, at := range map[string]time.Time{"upload-old": old, "upload-new": time.Now(), "other": old} {
		p := filepath.Join(tmp, name)
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := b.RemoveStaleSpool(time.Now().Add(-24 * time.Hour)); err != nil || n != 1 {
		t.Fatalf("removed %d %v", n, err)
	}
	left, err := os.ReadDir(tmp)
	if err != nil || len(left) != 2 || left[0].Name() != "other" || left[1].Name() != "upload-new" {
		t.Fatalf("left %v %v", left, err)
	}
}
