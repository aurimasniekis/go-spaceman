package api

import (
	"context"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/auth"
)

// ReadScopeFrom fails closed: no scope, and an own scope without a user or without a token, are refused.
func TestReadScopeFromFailsClosed(t *testing.T) {
	t.Parallel()
	with := func(s ReadScope) context.Context { return context.WithValue(context.Background(), readScopeKey{}, s) }
	if _, err := ReadScopeFrom(context.Background()); err == nil {
		t.Error("a request without a scope was read in full")
	}
	for name, s := range map[string]ReadScope{
		"zero scope":    {},
		"no user":       {TokenID: "atk_1"},
		"no token":      {UserID: "usr_1"},
		"no user, full": {},
	} {
		if _, err := ReadScopeFrom(with(s)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if sc, err := ReadScopeFrom(with(ReadScope{Full: true})); err != nil || !sc.Full {
		t.Errorf("full scope: %+v %v", sc, err)
	}
	if sc, err := ReadScopeFrom(with(ReadScope{UserID: "usr_1", TokenID: "atk_1"})); err != nil || sc.Full || sc.UserID != "usr_1" || sc.TokenID != "atk_1" {
		t.Errorf("own scope: %+v %v", sc, err)
	}
}

// Idempotency keys are per user and per API token: two tokens of one user never share a key.
func TestPrincipalKeyOfSeparatesTokens(t *testing.T) {
	t.Parallel()
	u := &auth.User{ID: "usr_1"}
	keys := map[string]bool{}
	for _, p := range []*auth.Principal{nil, {User: u}, {User: u, TokenID: "atk_a"}, {User: u, TokenID: "atk_b"}, {User: &auth.User{ID: "usr_2"}, TokenID: "atk_a"}, {RootTokenID: "rtk_1"}} {
		k := principalKeyOf(p)
		if keys[k] && p != nil {
			t.Errorf("principal key %q repeats", k)
		}
		keys[k] = true
	}
}
