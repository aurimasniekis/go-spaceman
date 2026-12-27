package catalog

import (
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// SM-INQ-005: no role can be created with the name of inquiry runs or renamed to it. A role that had it before keeps
// working, can be renamed away, and until then keeps inquiries off with a message that says what to do.
func TestInquiryRoleNameIsReserved(t *testing.T) {
	f := newRenameFx(t)
	free := func() error { return InquiryRoleFree(f.ctx, f.s.R(), "spc_a") }
	refused := func(what string, err error) {
		t.Helper()
		if apperr.CodeOf(err) != apperr.CodeInvalid {
			t.Fatalf("%s: %v, want invalid", what, err)
		}
	}
	_, err := f.svc.SaveSpaceRole(f.ctx, op, "spc_a", SpaceRole{Name: proto.RoleInquiry, TemplateID: "rtp_1"})
	refused("create", err)
	_, _, err = f.svc.RenameSpaceRole(f.ctx, op, "spc_a", "c", proto.RoleInquiry, 0)
	refused("rename to it", err)
	must(t, free())

	must(t, f.s.W().TxNamed(f.ctx, "seed", func(tx *store.Tx) error {
		_, err := tx.SQL.ExecContext(f.ctx, `UPDATE space_roles SET name = 'inquiry' WHERE space_id = 'spc_a' AND name = 'c'`)
		return err
	}))
	if err := free(); apperr.CodeOf(err) != apperr.CodePrecondition || !strings.Contains(err.Error(), "rename or delete") {
		t.Fatalf("a space with the role: %v", err)
	}
	must(t, InquiryRoleFree(f.ctx, f.s.R(), "spc_b"))
	if _, err := f.svc.SaveSpaceRole(f.ctx, op, "spc_a", SpaceRole{Name: proto.RoleInquiry, TemplateID: "rtp_1", Model: "m"}); err != nil {
		t.Fatalf("edit of the existing role: %v", err)
	}
	if _, _, err := f.svc.RenameSpaceRole(f.ctx, op, "spc_a", proto.RoleInquiry, "asker", 0); err != nil {
		t.Fatalf("rename away: %v", err)
	}
	must(t, free())
}
