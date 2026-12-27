package attachments

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// stuckSpool cannot remove a stale file.
type stuckSpool struct {
	*StoreBlobs
	removed []string
}

func (b *stuckSpool) RemoveStaleSpool(time.Time) (int, error) {
	return 0, errors.New("permission denied")
}

func (b *stuckSpool) List(context.Context) ([]string, error) {
	return []string{strings.Repeat("a", 64)}, nil
}

func (b *stuckSpool) Remove(_ context.Context, sum string, _ time.Time) error {
	b.removed = append(b.removed, sum)
	return nil
}

// A spool file that cannot be removed does not keep unreferenced content from being collected.
func TestGCGoesOnPastAStuckSpoolFile(t *testing.T) {
	t.Parallel()
	var blobs *stuckSpool
	f := newFxWith(t, Options{}, func(dir string) Blobs {
		blobs = &stuckSpool{StoreBlobs: NewLocal(dir)}
		return blobs
	})
	if _, n, err := f.svc.GC(f.ctx); err != nil || n != 1 || len(blobs.removed) != 1 {
		t.Fatalf("removed %d %v %v", n, blobs.removed, err)
	}
}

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
