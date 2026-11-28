package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/memory"
)

// SM-MEM-005: an index.lock left by a git that was killed mid-write (a cancelled flush) does not block checkpoints for
// ever: an old lock is removed and the checkpoint succeeds; a fresh one (a live git) is left alone.
func TestCheckpointRecoversStaleIndexLock(t *testing.T) {
	a := memAgent(t)
	m := a.mem
	ctx := context.Background()
	inst, err := m.prepare(ctx, "spc_a", "implementor-backend", "ins_one")
	if err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(inst, ".git", "index.lock")
	write(t, inst, "note.md", "one\n")
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	// Fresh lock: could belong to a running git, so the checkpoint fails and leaves it.
	if err := m.checkpointErr(ctx, "spc_a", "implementor-backend", "ins_one", "idle"); err == nil {
		t.Fatal("a checkpoint went through a fresh index.lock")
	}
	if _, err := os.Stat(lock); err != nil {
		t.Fatalf("a fresh lock was removed: %v", err)
	}

	// Old lock: abandoned.
	old := time.Now().Add(-2 * memory.StaleLockAge)
	if err := os.Chtimes(lock, old, old); err != nil {
		t.Fatal(err)
	}
	if err := m.checkpointErr(ctx, "spc_a", "implementor-backend", "ins_one", "idle"); err != nil {
		t.Fatalf("checkpoint after a stale lock: %v", err)
	}
	if _, err := os.Stat(lock); err == nil {
		t.Fatal("the stale lock is still there")
	}
}
