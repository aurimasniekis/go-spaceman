package inquiries

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/catalog"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// Confirmation is what an installation administrator confirms: that the check with the real account in the contract
// (docs/contracts/harnesses.md, K-20) passed for this account, on this node, with this version of Claude Code.
type Confirmation struct {
	AccountID      string `json:"account_id"`
	NodeID         string `json:"node_id" doc:"The node the check was made on: the space's"`
	HarnessVersion string `json:"harness_version" doc:"The version of Claude Code the check was made with"`
	// Shared accepts that the account also serves normal work, whose usage limit inquiries can then use up.
	Shared bool `json:"shared" doc:"Accepts that the account also serves normal work, whose usage limit inquiries can then use up"`
}

// AccountStatus is a space's account for inquiries.
type AccountStatus struct {
	// Confirmed is nil while nobody has confirmed one, and after a restore.
	Confirmed   *Confirmation `json:"confirmed,omitempty" doc:"Absent while nobody has confirmed an account, and after a restore"`
	ConfirmedAt *time.Time    `json:"confirmed_at,omitempty"`
	ConfirmedBy string        `json:"confirmed_by,omitempty"`
	// Problem says why inquiries can't run on it now; empty when they can.
	Problem string `json:"problem,omitempty" doc:"Why inquiries can't run now. Absent when they can"`
	// NodeID and HarnessVersion are what a confirmation would be about now.
	NodeID         string `json:"node_id" doc:"The node a confirmation would be about now"`
	HarnessVersion string `json:"harness_version" doc:"The version of Claude Code a confirmation would be about now. Empty when the node has none that can run inquiries"`
	// Blocked is why the confirmed account is blocked, empty when it isn't.
	Blocked string `json:"blocked,omitempty" doc:"Why the confirmed account is blocked for inquiries"`
}

func refuse(format string, args ...any) error {
	return apperr.New(apperr.CodePrecondition, format, args...)
}

// ConfirmAccount keeps the account an installation administrator chose for a space's inquiries and confirmed. Only one may
// call it (SM-INQ-021). The node and the version must be the present ones, so that what is confirmed is what was checked.
func (svc *Service) ConfirmAccount(ctx context.Context, actor audit.Actor, spaceID string, in Confirmation) error {
	err := svc.s.W().TxNamed(ctx, "inquiries.confirm_account", func(tx *store.Tx) error {
		if _, err := tx.Q.GetSpace(ctx, spaceID); errors.Is(err, sql.ErrNoRows) {
			return apperr.New(apperr.CodeNotFound, "space not found")
		} else if err != nil {
			return err
		}
		a, err := tx.Q.GetAccount(ctx, in.AccountID)
		if errors.Is(err, sql.ErrNoRows) {
			return apperr.New(apperr.CodeInvalid, "account %q not found", in.AccountID)
		} else if err != nil {
			return err
		}
		node, version, err := fleet.InquiryNode(ctx, tx.Q, spaceID)
		if err != nil {
			return err
		}
		if node != in.NodeID || version != in.HarnessVersion {
			return apperr.New(apperr.CodeConflict, "the space runs inquiries on node %q with Claude Code %q now: check the account there again", node, version)
		}
		if err := tx.Q.UpsertInquiryAccount(ctx, db.UpsertInquiryAccountParams{SpaceID: spaceID, AccountID: a.ID, SecretVersion: a.SecretVersion,
			NodeID: node, HarnessVersion: version, Shared: b2i(in.Shared), ConfirmedAt: tx.NowMicros(), ConfirmedBy: actor.ID}); err != nil {
			return err
		}
		// Whatever refuses it as the gate refuses it here, and nothing is kept.
		if err := ConfirmedAccount(ctx, tx, spaceID, a.ID); err != nil {
			return err
		}
		_, err = svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: "inquiry.account_confirmed", Target: audit.Target{Type: "space", ID: spaceID},
			Details: map[string]any{"account_id": a.ID, "node_id": node, "harness_version": version, "shared": in.Shared}})
		return err
	})
	if err == nil {
		svc.Kick()
	}
	return err
}

func b2i(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// ConfirmedAccount is Options.Gate: it refuses unless an administrator confirmed the space's account and everything the
// confirmation was about is still so (SM-INQ-018, SM-INQ-021). accountID, when given, must be that account.
func ConfirmedAccount(ctx context.Context, tx *store.Tx, spaceID, accountID string) error {
	return confirmed(ctx, tx.Q, spaceID, accountID)
}

func confirmed(ctx context.Context, q *db.Queries, spaceID, accountID string) error {
	if err := catalog.InquiryRoleFree(ctx, q, spaceID); err != nil {
		return err
	}
	c, err := q.GetInquiryAccount(ctx, spaceID)
	if errors.Is(err, sql.ErrNoRows) {
		return refuse("an installation administrator has not confirmed an account for this space's inquiries")
	} else if err != nil {
		return err
	}
	if accountID != "" && accountID != c.AccountID {
		return refuse("the account is not the one confirmed for this space's inquiries")
	}
	a, err := q.GetAccount(ctx, c.AccountID)
	if err != nil {
		return err // the row goes with its account
	}
	switch {
	case a.Kind != fleet.InquiryAccountKind:
		return refuse("inquiries need a Claude subscription's setup token (%s); this account is of another kind", fleet.InquiryAccountKind)
	case a.Enabled != 1:
		return refuse("the account confirmed for inquiries is disabled")
	case a.SecretVersion != c.SecretVersion:
		return refuse("the credential of the account changed: an installation administrator has to confirm it again")
	}
	if _, err := q.GetInquiryAccountBlock(ctx, a.ID); err == nil {
		return refuse("the account is blocked for inquiries until an installation administrator has looked at its organisation's settings")
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	node, version, err := fleet.InquiryNode(ctx, q, spaceID)
	if err != nil {
		return err
	}
	if node != c.NodeID || version != c.HarnessVersion {
		return refuse("the space's node or its Claude Code version changed: an installation administrator has to confirm the account again")
	}
	if c.Shared == 0 {
		if n, err := q.CountSpacesBindingAccount(ctx, a.ID); err != nil {
			return err
		} else if n > 0 {
			return refuse("the account also serves normal work, whose usage limit inquiries can use up: an installation administrator has to accept that")
		}
	}
	return nil
}

// Account returns the space's account for inquiries, for its administrators.
func (svc *Service) Account(ctx context.Context, spaceID string) (AccountStatus, error) {
	q := svc.s.R()
	var out AccountStatus
	var err error
	if out.NodeID, out.HarnessVersion, err = fleet.InquiryNode(ctx, q, spaceID); err != nil && apperr.CodeOf(err) != apperr.CodePrecondition {
		return out, err
	}
	c, err := q.GetInquiryAccount(ctx, spaceID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return out, err
	}
	if err == nil {
		out.Confirmed = &Confirmation{AccountID: c.AccountID, NodeID: c.NodeID, HarnessVersion: c.HarnessVersion, Shared: c.Shared == 1}
		at := micros(c.ConfirmedAt)
		out.ConfirmedAt, out.ConfirmedBy = &at, c.ConfirmedBy
		b, err := q.GetInquiryAccountBlock(ctx, c.AccountID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return out, err
		}
		out.Blocked = b.Reason
	}
	if err := confirmed(ctx, q, spaceID, ""); apperr.CodeOf(err) == apperr.CodePrecondition {
		out.Problem = err.Error()
	} else if err != nil {
		return out, err
	}
	return out, nil
}

// RunAccount returns the account a run may get the credential of: that of the current run of a running inquiry, or "".
func (svc *Service) RunAccount(ctx context.Context, runID string) (string, error) {
	id, err := svc.s.R().GetInquiryRunAccount(ctx, runID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}
