package api

import (
	"context"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/auth"
	"github.com/aurimasniekis/go-spaceman/internal/authz"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// SM-INQ-015: the output of an inquiry run opens for a signed-in web session with inquiry:review in the run's space and for
// nothing else, whatever else the caller holds; the live terminal's re-check asks the same. Other runs are not affected.
func TestInquiryRunOutputIsForReviewersOnTheWeb(t *testing.T) {
	t.Parallel()
	ip := internalPrincipal()
	space, elsewhere := ids.New(ids.Space), ids.New(ids.Space)
	var grants staticGrants
	for sub, role := range map[string]authz.Role{
		auth.UserSubject("usr_owner"): authz.RoleAdmin, auth.SSOSubject("usr_owner"): authz.RoleAdmin, auth.TokenSubject("atk_1"): authz.RoleAdmin,
		auth.TokenSubject(ip.TokenID): authz.RoleAdmin, auth.TelegramSubject("tgl_1"): authz.RoleAdmin, auth.RootSubject("rtk_1"): authz.RoleAdmin,
		auth.UserSubject("usr_view"): authz.RoleViewer,
	} {
		grants = append(grants, db.RoleGrant{Subject: sub, Role: string(role), Domain: authz.Global})
	}
	grants = append(grants, db.RoleGrant{Subject: auth.UserSubject("usr_op"), Role: string(authz.RoleOperator), Domain: space})
	az, err := authz.New(context.Background(), grants)
	if err != nil {
		t.Fatal(err)
	}
	d := &Deps{Authz: az}
	owner := &auth.User{ID: "usr_owner"}
	for _, tc := range []struct {
		name           string
		p              *auth.Principal
		inquiry, other bool // may watch the terminal of an inquiry run, of a worker
	}{
		{"operator on the web", &auth.Principal{User: &auth.User{ID: "usr_op"}, SessionID: "ses_1", Method: auth.MethodPassword}, true, true},
		{"administrator on the web", &auth.Principal{User: owner, SessionID: "ses_1", Method: auth.MethodPassword}, true, true},
		{"administrator signed in with SSO", &auth.Principal{User: owner, SessionID: "ses_1", Method: auth.MethodOIDC}, true, true},
		{"viewer on the web", &auth.Principal{User: &auth.User{ID: "usr_view"}, SessionID: "ses_1", Method: auth.MethodPassword}, false, false},
		{"second factor missing", &auth.Principal{User: owner, SessionID: "ses_1", Method: auth.MethodPassword, Limited: true}, false, true},
		{"API token", &auth.Principal{User: owner, TokenID: "atk_1"}, false, true},
		{"API token with a session ID", &auth.Principal{User: owner, SessionID: "ses_1", TokenID: "atk_1"}, false, true},
		{"external MCP client", &auth.Principal{User: owner, TokenID: "atk_1", MCPEndpoint: true}, false, true},
		{"agent through SpaceMan MCP", ip, false, true},
		{"Telegram", &auth.Principal{User: owner, SessionID: "ses_1", TelegramLinkID: "tgl_1"}, false, true},
		{"root token", &auth.Principal{RootTokenID: "rtk_1"}, false, true},
		{"nobody", nil, false, false},
	} {
		if got := d.mayWatchTerminal(tc.p, space, proto.KindInquiry); got != tc.inquiry {
			t.Errorf("%s: may watch an inquiry run %v, want %v", tc.name, got, tc.inquiry)
		}
		if got := d.mayReadOutput(tc.p, space, proto.KindInquiry); got != tc.inquiry {
			t.Errorf("%s: may read an inquiry run's output %v, want %v", tc.name, got, tc.inquiry)
		}
		if got := d.mayWatchTerminal(tc.p, space, "worker"); got != tc.other {
			t.Errorf("%s: may watch a worker %v, want %v", tc.name, got, tc.other)
		}
	}
	if d.mayReadOutput(&auth.Principal{User: &auth.User{ID: "usr_op"}, SessionID: "ses_1", Method: auth.MethodPassword}, elsewhere, proto.KindInquiry) {
		t.Error("an operator of one space reads an inquiry run of another")
	}
}
