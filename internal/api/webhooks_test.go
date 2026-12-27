package api

import (
	"context"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/auth"
	"github.com/aurimasniekis/go-spaceman/internal/authz"
)

// SM-EVT-025, SM-EVT-027: only an installation administrator with a recent step-up may let confidential events through,
// never through SpaceMan MCP or Telegram, whatever roles the principal holds. Each row pins one condition.
func TestConfidentialAuthority(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	az, err := authz.New(ctx, staticGrants{
		{Subject: auth.UserSubject("usr_admin"), Role: string(authz.RoleAdmin), Domain: authz.Global},
		{Subject: auth.TokenSubject("atk_admin"), Role: string(authz.RoleAdmin), Domain: authz.Global},
		{Subject: auth.TelegramSubject("tgl_admin"), Role: string(authz.RoleAdmin), Domain: authz.Global},
		{Subject: auth.UserSubject("usr_op"), Role: string(authz.RoleOperator), Domain: authz.Global},
	})
	if err != nil {
		t.Fatal(err)
	}
	d := &Deps{Authz: az, Auth: auth.New(nil, nil, nil, nil, az, auth.Options{ReauthWindow: 5 * time.Minute})}
	now := time.Now()
	stale := now.Add(-time.Hour)
	session := func(id string, at time.Time) *auth.Principal {
		return &auth.Principal{User: &auth.User{ID: id}, SessionID: "ses_1", Method: auth.MethodPassword, AuthAt: at, MFAAt: &at}
	}
	for _, tc := range []struct {
		name string
		p    *auth.Principal
		want apperr.Code
	}{
		{"a fresh session", session("usr_admin", now), ""},
		{"a stale session", session("usr_admin", stale), apperr.CodeOf(auth.ErrReauthRequired)},
		{"an API token", &auth.Principal{User: &auth.User{ID: "usr_admin"}, TokenID: "atk_admin", Method: auth.MethodToken}, ""},
		{"the MCP endpoint", &auth.Principal{User: &auth.User{ID: "usr_admin"}, TokenID: "atk_admin", Method: auth.MethodToken, MCPEndpoint: true},
			apperr.CodeForbidden},
		{"Telegram", &auth.Principal{User: &auth.User{ID: "usr_admin"}, TelegramLinkID: "tgl_admin", Method: auth.MethodTelegram, AuthAt: now},
			apperr.CodeForbidden},
		{"no installation administrator", session("usr_op", now), apperr.CodeForbidden},
		{"nobody", nil, apperr.CodeForbidden},
	} {
		c := ctx
		if tc.p != nil {
			c = context.WithValue(ctx, principalKey{}, tc.p)
		}
		err := d.confidentialAuthority(c)()
		if tc.want == "" && err != nil || tc.want != "" && apperr.CodeOf(err) != tc.want {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}
