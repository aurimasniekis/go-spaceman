package attachments

import (
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
)

// CheckOwn without a token (a session) passes the user's own uploads made without one, and nobody else's. Without a user
// nothing passes.
func TestCheckOwnWithoutToken(t *testing.T) {
	f := newFx(t, Options{})
	up := func(a audit.Actor, token string) string {
		t.Helper()
		at, err := f.svc.UploadWith(f.ctx, a, token, "spc_a", "f.txt", strings.NewReader("x"))
		if err != nil {
			t.Fatal(err)
		}
		return at.ID
	}
	me := audit.Actor{Type: audit.ActorUser, ID: "usr_me"}
	mine, byToken, agents := up(me, ""), up(me, "atk_1"), up(audit.Actor{Type: audit.ActorAgent, ID: "run_1"}, "")
	check := func(user, token string, ids ...string) error {
		return CheckOwn(f.ctx, f.s.R(), "spc_a", user, token, true, ids)
	}
	if err := check("usr_me", "", mine); err != nil {
		t.Fatal(err)
	}
	if err := check("usr_me", "atk_1", byToken); err != nil {
		t.Fatal(err)
	}
	for _, err := range []error{check("usr_me", "", mine, agents), check("usr_me", "", byToken), check("usr_me", "atk_1", mine), check("", "", agents), check("usr_other", "", mine)} {
		if apperr.CodeOf(err) != apperr.CodeInvalid {
			t.Fatalf("got %v", err)
		}
	}
}
