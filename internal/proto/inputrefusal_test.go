package proto

import (
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/obs/redact"
)

// A refusal is logged as it is only when it is one of the fixed texts; anything else a node sends is replaced. Its log
// key is not one the logger redacts.
func TestKnownRefusal(t *testing.T) {
	for _, r := range refusals {
		if KnownRefusal(r) != r {
			t.Errorf("%q is not known", r)
		}
	}
	for _, r := range []string{"", "busy: token abc", RefusedBusy + " x"} {
		if got := KnownRefusal(r); got != RefusedUnlisted {
			t.Errorf("KnownRefusal(%q) = %q", r, got)
		}
	}
	if redact.IsSensitiveKey(RefusalKey) {
		t.Error("the refusal is redacted from the logs")
	}
}
