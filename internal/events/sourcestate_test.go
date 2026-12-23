package events

import "testing"

// A subscription with no recorded runtime state (central just started) is unknown, not stopped; a recorded state is
// returned as is.
func TestSourceStateUnknownWhenUnrecorded(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	if st, last := f.svc.SourceState("sub_missing"); st != "unknown" || last != "" {
		t.Fatalf("unrecorded: %q %q", st, last)
	}
	f.svc.setState("sub_x", "error", "boom")
	if st, last := f.svc.SourceState("sub_x"); st != "error" || last != "boom" {
		t.Fatalf("recorded: %q %q", st, last)
	}
}
