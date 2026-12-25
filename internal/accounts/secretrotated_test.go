package accounts

import (
	"context"
	"slices"
	"testing"
)

// ADR-0111: replacing an account's secret tells OnSecretRotated after the commit, so the holds a refused credential
// placed on it end; an edit that keeps the secret, and a refused edit, don't.
func TestSecretRotatedHook(t *testing.T) {
	f := newFx(t)
	var got []string
	f.svc.OnSecretRotated = func(_ context.Context, accountID string) { got = append(got, accountID) }
	a := f.add("a", "claude_oauth_token", "ta")
	b, err := f.svc.Update(f.ctx, admin, a.ID, a.Version, Input{Name: "a", Enabled: true}) // secret kept
	must(t, err)
	if len(got) != 0 {
		t.Fatalf("an edit without a secret called the hook: %q", got)
	}
	if _, err := f.svc.Update(f.ctx, admin, a.ID, a.Version, Input{Name: "a", Enabled: true, Secret: "tb"}); err == nil {
		t.Fatal("stale edit accepted")
	}
	_, err = f.svc.Update(f.ctx, admin, a.ID, b.Version, Input{Name: "a", Enabled: true, Secret: "tc"})
	must(t, err)
	if !slices.Equal(got, []string{a.ID}) {
		t.Fatalf("hook calls %q", got)
	}
}
