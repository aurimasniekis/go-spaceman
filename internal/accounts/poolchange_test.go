package accounts

import (
	"context"
	"slices"
	"strings"
	"testing"
)

// Every write that can widen a space's account pool tells OnPoolChange after it commits, with the spaces it changed:
// bindings, a role's pool, and an account enabled (each space it is bound to). A refused write, a disable and an
// edit that leaves the account enabled don't (ADR-0090 amendment, pool widening).
func TestPoolChangeHook(t *testing.T) {
	f := newFx(t)
	var got []string
	f.svc.OnPoolChange = func(_ context.Context, cause string, spaceIDs ...string) {
		got = append(got, cause+":"+strings.Join(spaceIDs, ","))
	}
	a, b := f.add("a", "claude_oauth_token", "ta"), f.add("b", "claude_oauth_token", "tb")
	_, err := f.svc.SetBindings(f.ctx, admin, "spc_a", []Binding{{AccountID: a.ID, Default: true}, {AccountID: b.ID}})
	must(t, err)
	_, v, err := f.svc.Pools(f.ctx, "spc_a")
	must(t, err)
	_, err = f.svc.SetRolePool(f.ctx, admin, "spc_a", "rev", []PoolEntry{{AccountID: b.ID}}, v)
	must(t, err)
	_, err = f.svc.SetRolePool(f.ctx, admin, "spc_a", "rev", nil, v) // stale: refused
	if err == nil {
		t.Fatal("stale pool write accepted")
	}
	off, err := f.svc.Update(f.ctx, admin, b.ID, b.Version, Input{Name: "b", Enabled: false})
	must(t, err)
	_, err = f.svc.Update(f.ctx, admin, a.ID, a.Version, Input{Name: "a2", Enabled: true}) // already enabled
	must(t, err)
	_, err = f.svc.Update(f.ctx, admin, b.ID, off.Version, Input{Name: "b", Enabled: true})
	must(t, err)
	want := []string{PoolChangeBindings + ":spc_a", PoolChangeRolePool + ":spc_a", PoolChangeAccountEnable + ":spc_a"}
	if !slices.Equal(got, want) {
		t.Fatalf("hook calls %q, want %q", got, want)
	}
	// An unbound account enabled changes no space's pool.
	c := f.add("c", "claude_oauth_token", "tc")
	cOff, err := f.svc.Update(f.ctx, admin, c.ID, c.Version, Input{Name: "c", Enabled: false})
	must(t, err)
	_, err = f.svc.Update(f.ctx, admin, c.ID, cOff.Version, Input{Name: "c", Enabled: true})
	must(t, err)
	if len(got) != len(want) {
		t.Fatalf("hook called for an unbound account: %q", got)
	}
}
