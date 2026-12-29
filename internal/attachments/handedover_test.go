package attachments

import (
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// ADR-0132: the clean-up of unreferenced uploads leaves a handed-over file alone, and one taken back for the grace period.
func TestGCKeepsHandedOverFiles(t *testing.T) {
	f := newFx(t, Options{})
	exec := func(q string, args ...any) {
		t.Helper()
		if err := f.s.W().TxNamed(f.ctx, "test.exec", func(tx *store.Tx) error {
			_, err := tx.SQL.ExecContext(f.ctx, q, args...)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	a, err := f.svc.Upload(f.ctx, actor, "spc_a", "shot.png", strings.NewReader("x"))
	if err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO tasks (id, space_id, title, rank, status, created_at, created_by, updated_at) VALUES ('tsk_1', 'spc_a', 'T', 1, 'done', 1, 't', 1)`)
	exec(`INSERT INTO requester_files (task_id, attachment_id, handed_over_by, handed_over_at) VALUES ('tsk_1', ?, 'run_1', 1)`, a.ID)
	gc := func(want int64) {
		t.Helper()
		if n, _, err := f.svc.GC(f.ctx); err != nil || n != want {
			t.Fatalf("gc removed %d (%v), want %d", n, err, want)
		}
	}
	f.clk.Advance(100 * 24 * time.Hour)
	gc(0)
	exec("UPDATE requester_files SET taken_back_at = ?", f.clk.Now().UnixMicro())
	f.clk.Advance(UnreferencedGrace - time.Minute)
	gc(0)
	f.clk.Advance(2 * time.Minute)
	gc(1)
}
