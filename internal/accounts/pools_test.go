package accounts

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// liveRun records a running run of the space on the account (the launch spec carries the account).
func (f *fx) liveRun(id, account string) {
	f.t.Helper()
	must(f.t, f.s.W().TxNamed(f.ctx, "run", func(tx *store.Tx) error {
		_, err := tx.SQL.ExecContext(f.ctx, `INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, desired, observed, launch_json, created_at, created_by, updated_at)
			VALUES (?, 'spc_a', 'nod_1', 1, 'worker', 'w', 'claude-code', ?, 'running', 'running', ?, 0, 't', 0)`, id, "ins_"+id, fmt.Sprintf(`{"account_ref":%q}`, account))
		return err
	}))
}

func (f *fx) resolvePolicy(role, ref string, pol Policy) (string, error) {
	var id string
	err := f.s.W().TxNamed(f.ctx, "resolve", func(tx *store.Tx) error {
		var err error
		id, err = ResolveWith(f.ctx, tx, "spc_a", "claude-code", role, ref, pol)
		return err
	})
	return id, err
}

// ADR-0090 decision 3: with failover on, the replacement for a held account is the best of the pool by priority, then
// known utilisation, then live runs, then binding order. A role's pool replaces the space pool for that role.
func TestResolvePools(t *testing.T) {
	type tc struct {
		name     string
		bind     []Binding           // by account name, in binding order
		pool     map[string][]string // role -> account names ("name=priority")
		disabled []string            // accounts disabled before resolving
		held     []string            // accounts with an open hold
		live     map[string]int      // live runs per account name
		util     map[string]float64  // known utilisation per account name
		role     string
		ref      string
		off      bool // failover off (no Avoid)
		want     string
		wantErr  apperr.Code
	}
	cases := []tc{
		{name: "nothing held keeps the default", bind: []Binding{{Name: "a"}, {Name: "b", Default: true}, {Name: "c"}}, want: "b"},
		{name: "priority beats binding order", bind: []Binding{{Name: "a", Default: true, Priority: 50}, {Name: "b", Priority: 30}, {Name: "c", Priority: 10}},
			held: []string{"a"}, want: "c"},
		{name: "equal priority: lower utilisation first", bind: []Binding{{Name: "a", Default: true}, {Name: "b"}, {Name: "c"}},
			held: []string{"a"}, util: map[string]float64{"b": 80, "c": 20}, want: "c"},
		{name: "unknown utilisation sorts last among equals", bind: []Binding{{Name: "a", Default: true}, {Name: "b"}, {Name: "c"}},
			held: []string{"a"}, util: map[string]float64{"c": 90}, want: "c"},
		{name: "priority beats utilisation", bind: []Binding{{Name: "a", Default: true}, {Name: "b", Priority: 20}, {Name: "c", Priority: 10}},
			held: []string{"a"}, util: map[string]float64{"b": 1, "c": 99}, want: "c"},
		{name: "tie on utilisation: fewest live runs", bind: []Binding{{Name: "a", Default: true}, {Name: "b"}, {Name: "c"}},
			held: []string{"a"}, util: map[string]float64{"b": 40, "c": 40}, live: map[string]int{"b": 2, "c": 1}, want: "c"},
		{name: "full tie: binding order", bind: []Binding{{Name: "a", Default: true}, {Name: "b"}, {Name: "c"}}, held: []string{"a"}, want: "b"},
		{name: "held accounts are skipped", bind: []Binding{{Name: "a", Default: true}, {Name: "b"}, {Name: "c"}}, held: []string{"a", "b"}, want: "c"},
		{name: "disabled accounts are never chosen", bind: []Binding{{Name: "a", Default: true}, {Name: "b", Priority: 1}, {Name: "c"}},
			held: []string{"a"}, disabled: []string{"b"}, want: "c"},
		{name: "everything held: the usual choice stands", bind: []Binding{{Name: "a", Default: true}, {Name: "b"}}, held: []string{"a", "b"}, want: "a"},
		{name: "named and held fails over", bind: []Binding{{Name: "a", Default: true}, {Name: "b"}, {Name: "c"}}, ref: "b", held: []string{"b"}, want: "a"},
		{name: "named account outside the pool is an error", bind: []Binding{{Name: "a", Default: true}}, ref: "zzz", held: []string{"a"}, wantErr: apperr.CodePrecondition},
		{name: "role pool replaces the space pool", bind: []Binding{{Name: "a", Default: true}, {Name: "b", Priority: 1}, {Name: "c"}, {Name: "d"}},
			pool: map[string][]string{"rev": {"c=20", "d=10"}}, role: "rev", held: []string{"c"}, want: "d"},
		{name: "role pool without a default uses its best account", bind: []Binding{{Name: "a", Default: true}, {Name: "c"}, {Name: "d"}},
			pool: map[string][]string{"rev": {"c=20", "d=10"}}, role: "rev", want: "d"},
		{name: "role pool: the best priority beats the space default", bind: []Binding{{Name: "d", Default: true}, {Name: "a"}},
			pool: map[string][]string{"rev": {"a=10", "d=90"}}, role: "rev", want: "a"},
		{name: "role pool priorities are the role's own", bind: []Binding{{Name: "a", Default: true}, {Name: "c", Priority: 1}, {Name: "d", Priority: 2}},
			pool: map[string][]string{"rev": {"c=30", "d=10"}}, role: "rev", held: []string{"a"}, ref: "a", want: "d"},
		{name: "another role uses the space pool", bind: []Binding{{Name: "a", Default: true}, {Name: "b", Priority: 1}, {Name: "c"}},
			pool: map[string][]string{"rev": {"c"}}, role: "dev", held: []string{"a"}, want: "b"},
		{name: "no role uses the space pool", bind: []Binding{{Name: "a", Default: true}, {Name: "b", Priority: 1}, {Name: "c"}},
			pool: map[string][]string{"rev": {"c"}}, held: []string{"a"}, want: "b"},
		{name: "role pool of disabled accounts never widens to the space pool", bind: []Binding{{Name: "a", Default: true}, {Name: "b"}, {Name: "c"}},
			pool: map[string][]string{"rev": {"c"}}, role: "rev", disabled: []string{"c"}, held: []string{"a"}, wantErr: apperr.CodePrecondition},
		{name: "role pool all held: usual choice stands", bind: []Binding{{Name: "a", Default: true}, {Name: "c"}},
			pool: map[string][]string{"rev": {"c"}}, role: "rev", held: []string{"c"}, want: "c"},
		{name: "failover off ignores pools and priorities", bind: []Binding{{Name: "a", Default: true, Priority: 900}, {Name: "b", Priority: 1}},
			pool: map[string][]string{"rev": {"b"}}, role: "rev", off: true, want: "a"},
		{name: "failover off without a default still refuses", bind: []Binding{{Name: "a"}, {Name: "b"}}, off: true, wantErr: apperr.CodePrecondition},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFx(t)
			ids := map[string]string{}
			var bs []Binding
			for _, b := range c.bind {
				a := f.add(b.Name, "claude_oauth_token", "tok-"+b.Name)
				ids[b.Name] = a.ID
				b.AccountID = a.ID
				bs = append(bs, b)
			}
			_, err := f.svc.SetBindings(f.ctx, admin, "spc_a", bs)
			must(t, err)
			for role, names := range c.pool {
				var es []PoolEntry
				for _, n := range names {
					name, prio, _ := strings.Cut(n, "=")
					p := 0
					if prio != "" {
						var err error
						p, err = strconv.Atoi(prio)
						must(t, err)
					}
					es = append(es, PoolEntry{AccountID: ids[name], Priority: p})
				}
				_, err := f.svc.SetRolePool(f.ctx, admin, "spc_a", role, es, 0)
				must(t, err)
			}
			for _, n := range c.disabled {
				a, err := f.svc.Get(f.ctx, ids[n])
				must(t, err)
				_, err = f.svc.Update(f.ctx, admin, a.ID, a.Version, Input{Name: a.Name, Enabled: false})
				must(t, err)
			}
			held := map[string]bool{}
			for _, n := range c.held {
				held[ids[n]] = true
			}
			i := 0
			for n, k := range c.live {
				for j := 0; j < k; j++ {
					i++
					f.liveRun(fmt.Sprintf("run_%d", i), ids[n])
				}
			}
			pol := Policy{Avoid: func(id string) (bool, error) { return held[id], nil },
				Utilisation: func(id string) (float64, bool) {
					for n, u := range c.util {
						if ids[n] == id {
							return u, true
						}
					}
					return 0, false
				}}
			if c.off {
				pol = Policy{}
			}
			ref := c.ref
			if r, ok := ids[ref]; ok {
				ref = r
			}
			got, err := f.resolvePolicy(c.role, ref, pol)
			if c.wantErr != "" {
				code(t, err, c.wantErr)
				return
			}
			must(t, err)
			if got != ids[c.want] {
				t.Fatalf("got %s, want %s (%s)", name(ids, got), c.want, ids[c.want])
			}
		})
	}
}

func name(ids map[string]string, id string) string {
	for n, v := range ids {
		if v == id {
			return n
		}
	}
	return id
}

// A role pool only holds accounts bound to the space, unbinding drops them, and writes honour If-Match.
// SM-INQ-018: the account for inquiries isn't chosen as a role's pool. A role that had the name before keeps its own.
func TestInquiryPoolIsReserved(t *testing.T) {
	f := newFx(t)
	a := f.add("a", "claude_oauth_token", "ta")
	_, err := f.svc.SetBindings(f.ctx, admin, "spc_a", []Binding{{AccountID: a.ID, Default: true}})
	must(t, err)
	if _, err := f.svc.SetRolePool(f.ctx, admin, "spc_a", "inquiry", []PoolEntry{{AccountID: a.ID}}, 0); apperr.CodeOf(err) != apperr.CodeInvalid {
		t.Fatalf("a pool named inquiry: %v", err)
	}
	_, err = f.svc.SetRolePool(f.ctx, admin, "spc_a", "inquiry", nil, 0)
	must(t, err)
	must(t, f.s.W().TxNamed(f.ctx, "seed", func(tx *store.Tx) error {
		_, err := tx.SQL.ExecContext(f.ctx, "INSERT INTO role_templates (id, slug, name, kind, created_at, created_by, updated_at) VALUES ('rtp_i', 'i', 'I', 'worker', 0, 't', 0); "+
			"INSERT INTO space_roles (space_id, name, template_id, created_at, created_by, updated_at) VALUES ('spc_a', 'inquiry', 'rtp_i', 0, 't', 0)")
		return err
	}))
	_, err = f.svc.SetRolePool(f.ctx, admin, "spc_a", "inquiry", []PoolEntry{{AccountID: a.ID}}, 0)
	must(t, err)
}

func TestRolePoolWrites(t *testing.T) {
	f := newFx(t)
	a, b, c := f.add("a", "claude_oauth_token", "ta"), f.add("b", "claude_oauth_token", "tb"), f.add("c", "claude_oauth_token", "tc")
	_, err := f.svc.SetBindings(f.ctx, admin, "spc_a", []Binding{{AccountID: a.ID, Default: true}, {AccountID: b.ID, Priority: 7}})
	must(t, err)
	_, v, err := f.svc.Pools(f.ctx, "spc_a")
	must(t, err)
	_, err = f.svc.SetRolePool(f.ctx, admin, "spc_a", "rev", []PoolEntry{{AccountID: c.ID}}, v)
	code(t, err, apperr.CodeInvalid) // not bound
	_, err = f.svc.SetRolePool(f.ctx, admin, "spc_a", "Bad Role", nil, v)
	code(t, err, apperr.CodeInvalid)
	_, err = f.svc.SetRolePool(f.ctx, admin, "spc_a", "rev", []PoolEntry{{AccountID: b.ID}, {AccountID: b.ID}}, v)
	code(t, err, apperr.CodeInvalid)
	v2, err := f.svc.SetRolePool(f.ctx, admin, "spc_a", "rev", []PoolEntry{{AccountID: b.ID}, {AccountID: a.ID, Priority: 3}}, v)
	must(t, err)
	if v2 != v+1 {
		t.Fatalf("version %d after %d", v2, v)
	}
	_, err = f.svc.SetRolePool(f.ctx, admin, "spc_a", "rev", nil, v) // stale
	code(t, err, apperr.CodePrecondition)
	_, err = f.svc.SetBindingsIf(f.ctx, admin, "spc_a", nil, v) // stale
	code(t, err, apperr.CodePrecondition)
	pools, _, err := f.svc.Pools(f.ctx, "spc_a")
	must(t, err)
	if len(pools) != 1 || pools[0].Role != "rev" || len(pools[0].Items) != 2 || pools[0].Items[0].AccountID != a.ID || pools[0].Items[0].Priority != 3 || pools[0].Items[1].Priority != DefaultPriority {
		t.Fatalf("pools %+v", pools)
	}
	// Rebinding without b drops it from the pool; its priority 7 is kept for a.
	bs, err := f.svc.SetBindingsIf(f.ctx, admin, "spc_a", []Binding{{AccountID: a.ID, Priority: 9}}, v2)
	must(t, err)
	if len(bs) != 1 || bs[0].Priority != 9 {
		t.Fatalf("bindings %+v", bs)
	}
	pools, _, _ = f.svc.Pools(f.ctx, "spc_a")
	if len(pools) != 1 || len(pools[0].Items) != 1 || pools[0].Items[0].AccountID != a.ID {
		t.Fatalf("pool after unbinding: %+v", pools)
	}
	// An empty list removes the pool.
	_, v3, _ := f.svc.Pools(f.ctx, "spc_a")
	_, err = f.svc.SetRolePool(f.ctx, admin, "spc_a", "rev", nil, v3)
	must(t, err)
	if pools, _, _ = f.svc.Pools(f.ctx, "spc_a"); len(pools) != 0 {
		t.Fatalf("pool kept: %+v", pools)
	}
	_, err = f.svc.SetRolePool(f.ctx, admin, "spc_nope", "rev", nil, 0)
	code(t, err, apperr.CodeNotFound)
}

// The audit record of a binding change carries the defaults and priorities.
func TestBindingAuditDetails(t *testing.T) {
	f := newFx(t)
	a, b := f.add("a", "claude_oauth_token", "ta"), f.add("b", "claude_oauth_token", "tb")
	_, err := f.svc.SetBindings(f.ctx, admin, "spc_a", []Binding{{AccountID: a.ID, Default: true}, {AccountID: b.ID, Priority: 10}})
	must(t, err)
	var details string
	must(t, f.s.W().TxNamed(f.ctx, "audit", func(tx *store.Tx) error {
		return tx.SQL.QueryRowContext(f.ctx, `SELECT details_json FROM audit_events WHERE action = 'space.accounts_bound'`).Scan(&details)
	}))
	for _, want := range []string{a.ID, b.ID, `"defaults"`, `"priorities"`, `:10`, `:100`} {
		if !strings.Contains(details, want) {
			t.Fatalf("details %s lacks %s", details, want)
		}
	}
}

func TestRolePoolWithoutEntryForHarnessFallsBack(t *testing.T) {
	f := newFx(t)
	a := f.add("a", "claude_oauth_token", "tok-a")
	b := f.add("b", "claude_oauth_token", "tok-b")
	x := f.add("x", "openai_api_key", "tok-x")
	_, err := f.svc.SetBindings(f.ctx, admin, "spc_a", []Binding{{AccountID: a.ID, Default: true}, {AccountID: b.ID}, {AccountID: x.ID}})
	must(t, err)
	// The role's only account is a codex one: for claude-code the role has no entry, so the space pool applies.
	_, err = f.svc.SetRolePool(f.ctx, admin, "spc_a", "rev", []PoolEntry{{AccountID: x.ID}}, 0)
	must(t, err)
	pol := Policy{Avoid: func(id string) (bool, error) { return id == a.ID, nil }}
	got, err := f.resolvePolicy("rev", "", pol)
	must(t, err)
	if got != b.ID {
		t.Fatalf("got %s, want the space pool's b", got)
	}
}

// Deleting an account bumps accounts_version of every space whose bindings or role pools it was in (their If-Match
// values change with the cascade), and of no other space.
func TestDeleteBumpsAccountsVersion(t *testing.T) {
	f := newFx(t)
	must(t, f.s.W().TxNamed(f.ctx, "space", func(tx *store.Tx) error {
		_, err := tx.SQL.ExecContext(f.ctx, `INSERT INTO spaces (id, slug, name, node_id, state, workdir, created_at, created_by, updated_at)
			VALUES ('spc_b', 'bbb', 'B', 'nod_1', 'active', 'b', 0, 't', 0)`)
		return err
	}))
	a, b := f.add("a", "claude_oauth_token", "ta"), f.add("b", "claude_oauth_token", "tb")
	_, err := f.svc.SetBindings(f.ctx, admin, "spc_a", []Binding{{AccountID: a.ID, Default: true}, {AccountID: b.ID}})
	must(t, err)
	_, err = f.svc.SetBindings(f.ctx, admin, "spc_b", []Binding{{AccountID: b.ID, Default: true}})
	must(t, err)
	_, v, err := f.svc.Pools(f.ctx, "spc_a")
	must(t, err)
	_, err = f.svc.SetRolePool(f.ctx, admin, "spc_a", "rev", []PoolEntry{{AccountID: a.ID}}, v)
	must(t, err)
	va, err := f.svc.AccountsVersion(f.ctx, "spc_a")
	must(t, err)
	vb, err := f.svc.AccountsVersion(f.ctx, "spc_b")
	must(t, err)
	must(t, f.svc.Delete(f.ctx, admin, a.ID))
	if got, _ := f.svc.AccountsVersion(f.ctx, "spc_a"); got != va+1 {
		t.Fatalf("space A accounts_version %d after deleting its account, want %d", got, va+1)
	}
	if got, _ := f.svc.AccountsVersion(f.ctx, "spc_b"); got != vb {
		t.Fatalf("space B accounts_version %d after deleting an account it doesn't use, want %d", got, vb)
	}
	if pools, _, _ := f.svc.Pools(f.ctx, "spc_a"); len(pools) != 0 {
		t.Fatalf("role pool kept the deleted account: %+v", pools)
	}
}

// A role pool with no usable account refuses a launch that names none, and the refusal says how to go on.
func TestRolePoolRefusalNamesTheWayOut(t *testing.T) {
	f := newFx(t)
	a, b := f.add("a", "claude_oauth_token", "ta"), f.add("b", "claude_oauth_token", "tb")
	_, err := f.svc.SetBindings(f.ctx, admin, "spc_a", []Binding{{AccountID: a.ID, Default: true}, {AccountID: b.ID}})
	must(t, err)
	_, err = f.svc.SetRolePool(f.ctx, admin, "spc_a", "rev", []PoolEntry{{AccountID: b.ID}}, 0)
	must(t, err)
	_, err = f.svc.Update(f.ctx, admin, b.ID, b.Version, Input{Name: b.Name, Enabled: false})
	must(t, err)
	_, err = f.resolvePolicy("rev", "", Policy{Avoid: func(string) (bool, error) { return false, nil }})
	code(t, err, apperr.CodePrecondition)
	if !strings.Contains(err.Error(), "or name an account in the launch") {
		t.Fatalf("refusal %q", err)
	}
}

// Preferred (ADR-0122): what a launch naming no account would choose with nothing avoided; homeAccount sends
// an instance SpaceMan alone carried onto another account back there.
func TestPreferred(t *testing.T) {
	for _, c := range []struct {
		name     string
		bind     []Binding
		pool     map[string][]string
		disabled []string
		role     string
		want     []string
	}{
		{name: "the space default", bind: []Binding{{Name: "a"}, {Name: "b", Default: true}}, want: []string{"b"}},
		{name: "equal priorities: still the default", bind: []Binding{{Name: "a", Default: true, Priority: 100}, {Name: "b", Priority: 100}}, want: []string{"a"}},
		{name: "the only usable account", bind: []Binding{{Name: "a"}}, want: []string{"a"}},
		{name: "several and no default: none", bind: []Binding{{Name: "a"}, {Name: "b"}}, want: nil},
		{name: "disabled default: none", bind: []Binding{{Name: "a", Default: true}, {Name: "b"}, {Name: "c"}}, disabled: []string{"a"}, want: nil},
		{name: "role pool: its best tier in binding order", bind: []Binding{{Name: "a", Default: true}, {Name: "b"}, {Name: "c"}, {Name: "d"}},
			pool: map[string][]string{"rev": {"d=10", "b=10", "c=20"}}, role: "rev", want: []string{"b", "d"}},
		{name: "role pool of disabled accounts: none", bind: []Binding{{Name: "a", Default: true}, {Name: "c"}},
			pool: map[string][]string{"rev": {"c"}}, disabled: []string{"c"}, role: "rev", want: nil},
		{name: "another role: the default", bind: []Binding{{Name: "a", Default: true}, {Name: "c"}}, pool: map[string][]string{"rev": {"c"}}, role: "dev",
			want: []string{"a"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFx(t)
			ids := map[string]string{}
			var bs []Binding
			for _, b := range c.bind {
				a := f.add(b.Name, "claude_oauth_token", "tok-"+b.Name)
				ids[b.Name] = a.ID
				b.AccountID = a.ID
				bs = append(bs, b)
			}
			_, err := f.svc.SetBindings(f.ctx, admin, "spc_a", bs)
			must(t, err)
			for role, names := range c.pool {
				var es []PoolEntry
				for _, n := range names {
					nm, prio, _ := strings.Cut(n, "=")
					p := 0
					if prio != "" {
						p, err = strconv.Atoi(prio)
						must(t, err)
					}
					es = append(es, PoolEntry{AccountID: ids[nm], Priority: p})
				}
				_, err := f.svc.SetRolePool(f.ctx, admin, "spc_a", role, es, 0)
				must(t, err)
			}
			for _, n := range c.disabled {
				a, err := f.svc.Get(f.ctx, ids[n])
				must(t, err)
				_, err = f.svc.Update(f.ctx, admin, a.ID, a.Version, Input{Name: a.Name, Enabled: false})
				must(t, err)
			}
			got, err := Preferred(f.ctx, f.s.R(), "spc_a", "claude-code", c.role)
			must(t, err)
			var names []string
			for _, id := range got {
				names = append(names, name(ids, id))
			}
			if fmt.Sprint(names) != fmt.Sprint(c.want) {
				t.Fatalf("preferred %v, want %v", names, c.want)
			}
		})
	}
}
