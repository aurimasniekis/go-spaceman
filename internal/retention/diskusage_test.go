package retention

import (
	"fmt"
	"testing"
	"time"
)

// ADR-0121 §9 Q3: daily disk usage totals are kept 90 days (whole UTC days); a second pass has nothing left to do.
func TestPassPrunesDiskUsageDaily(t *testing.T) {
	t.Parallel()
	f := newFx(t, 0)
	// The fixture clock is 2026-11-03 09:00; the cutoff is 2026-08-05 00:00 (whole days).
	day := func(y int, m time.Month, d int) int64 { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC).UnixMicro() }
	row := func(space string, at int64) string {
		return fmt.Sprintf(`INSERT INTO disk_usage_daily (node_id, space_id, day, bytes) VALUES ('nod_1', '%s', %d, 1)`, space, at)
	}
	f.exec(row("spc_a", day(2026, 8, 3)), row("spc_b", day(2026, 8, 4)), row("spc_a", day(2026, 8, 5)), row("spc_a", day(2026, 11, 3)))
	p, err := f.svc.Run(f.ctx, admin)
	must(t, err)
	if p.Deleted[KindDiskUsageDaily] != 2 {
		t.Errorf("deleted %d daily totals, want 2", p.Deleted[KindDiskUsageDaily])
	}
	if got := f.count(`SELECT count(*) FROM disk_usage_daily`); got != 2 {
		t.Errorf("%d rows left, want 2", got)
	}
	if got := f.count(`SELECT count(*) FROM disk_usage_daily WHERE day = ?`, day(2026, 8, 5)); got != 1 {
		t.Error("the first day inside 90 days went")
	}
	p, err = f.svc.Run(f.ctx, admin)
	must(t, err)
	if p.Deleted[KindDiskUsageDaily] != 0 {
		t.Errorf("second pass deleted %d", p.Deleted[KindDiskUsageDaily])
	}
}
