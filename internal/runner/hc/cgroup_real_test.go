//go:build real && linux

package hc

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/runner"
)

// ADR-0127, S-15: a real core names the holder that starts new programs, and its ID finds a holder here. The core and the
// holder were started from this process, so both are in its cgroup.
func TestRealHolderPlacement(t *testing.T) {
	r, _ := realCore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	look := func() (bool, string) {
		t.Helper()
		outside, holder, _, err := holderOutside(ctx, r.client(), os.Getpid(), procCgroup, procArgs)
		if err != nil {
			t.Fatal(err)
		}
		return outside, holder
	}
	if outside, holder := look(); outside || holder != "" {
		t.Fatalf("a core without programs: outside %v, holder in %q", outside, holder)
	}
	if _, err := r.Start(ctx, runner.Spec{Name: "r-holder", Argv: []string{"sleep", "60"}, Cwd: "/tmp"}); err != nil {
		t.Fatal(err)
	}
	if outside, holder := look(); outside || holder == "" {
		t.Fatalf("outside %v, holder in %q", outside, holder)
	}
}
