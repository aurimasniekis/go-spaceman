package limits

import (
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// SM-INQ-019: an inquiry run takes no worker slot, counts for no 24-hour budget and is not refused by one; its usage warns
// nobody about the space's budgets.
func TestInquiryRunsStayOutOfSlotsAndBudget(t *testing.T) {
	f := newFx(t)
	_, err := f.svc.Set(f.ctx, admin, "spc_a", 0, Input{Values: map[string]int64{ConcurrentRuns: 1, BudgetTokens: 1000, BudgetTokensPerRun: 1000}})
	must(t, err)
	inq := f.run("spc_a", proto.KindInquiry)
	f.usage(inq, "spc_a", 5000, 9)
	f.svc.OnUsage(f.ctx, inq)
	if len(f.notes) != 0 {
		t.Fatalf("notices %+v", f.notes)
	}
	if err := f.admit("spc_a", "worker"); err != nil {
		t.Fatalf("a worker beside an inquiry run: %v", err)
	}
	w := f.run("spc_a", "worker")
	f.usage(w, "spc_a", 2000, 0)
	if err := f.admit("spc_a", "worker"); err == nil {
		t.Fatal("the space's limits don't hold: the test proves nothing")
	}
	if err := f.admit("spc_a", proto.KindInquiry); err != nil {
		t.Fatalf("an inquiry in a space over its limits: %v", err)
	}
}
