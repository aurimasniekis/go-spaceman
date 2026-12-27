package fleet

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/harness"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/outbox"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// Inquiry runs (ADR-0130) are closed by default: LaunchInquiry is the only way to start one, and nothing but its own six
// tools reaches it afterwards. Everything here and at the checks of proto.KindInquiry in this package refuses, so a path
// added later has to be opened on purpose.

var (
	errInquiryLaunch = apperr.New(apperr.CodeForbidden, "inquiry runs are started by the inquiry service only, and the role name %q is reserved for them", proto.RoleInquiry)
	errInquiryInput  = apperr.New(apperr.CodeForbidden, "an inquiry run takes no messages, input or takeover")
	errInquiryResume = apperr.New(apperr.CodeForbidden, "this instance or conversation belongs to an inquiry run, which nothing resumes or takes over")
	// ErrInquiryAccount refuses an inquiry whose account can't be used now: it is gone, disabled, not a Claude
	// subscription's setup token or on hold. No other account is tried.
	ErrInquiryAccount = apperr.New(apperr.CodeUnavailable, "the account chosen for inquiries can't be used now")
)

// InquiryActor starts every inquiry run. Who asked is on the inquiry, never on the run.
var InquiryActor = audit.Actor{Type: audit.ActorSystem, ID: "inquiries"}

// InquiryLaunch is all that is chosen for an inquiry run. It has no role, harness, instance, session, settings, skills,
// workspace or worktree on purpose: those are fixed, or the run has none.
type InquiryLaunch struct {
	// RunID is the run's ID, which the inquiry service chooses and stores before the launch. No other launch takes one, and
	// an ID that a run already has is refused.
	RunID string
	// SystemText and Prompt are the run's whole instructions, both SpaceMan's own fixed text. The question is never part of
	// them (the run reads it with inquiry_get): Claude Code expands @path in a prompt.
	SystemText, Prompt string
	Model              string
	// AccountRef is the account the inquiry runs on. It is required, and the run never moves to another one.
	AccountRef string
	// RecordingMaxBytes bounds the run's recording (0: the default).
	RecordingMaxBytes int64
}

// LaunchInquiry starts an inquiry run in a new instance with a new conversation. Only the inquiry service calls it
// (SM-INQ-005; TestOnlyInquiriesLaunchInquiries).
//
// It does not go through launch resolution: the run gets no goals, standing instructions, role prompt, skills, profile
// settings, MCP grants or memory note, and no LLM gateway. It goes through no failover, headroom gate or pool either, and
// never claims the probe of an account's hold, which belongs to normal work.
func (svc *Service) LaunchInquiry(ctx context.Context, spaceID string, in InquiryLaunch) (*Run, error) {
	v := &apperr.Validation{}
	for field, s := range map[string]string{"system": in.SystemText, "prompt": in.Prompt, "model": in.Model, "account_ref": in.AccountRef} {
		if s == "" {
			v.Add(field, "is required")
		}
	}
	if !ids.Valid(ids.Run, in.RunID) {
		v.Add("run_id", "must be a run ID")
	}
	if err := v.Err(); err != nil {
		return nil, err
	}
	const kind = proto.KindInquiry
	runID, instanceID := in.RunID, ids.New(ids.Instance)
	var nodeID string
	err := svc.s.W().TxNamed(ctx, "fleet.launch_inquiry", func(tx *store.Tx) error {
		if _, err := tx.Q.GetRun(ctx, runID); err == nil {
			return apperr.New(apperr.CodeConflict, "run %s exists already", runID)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		sp, err := launchSpaceTx(ctx, tx, spaceID)
		if err != nil {
			return err
		}
		lease, err := launchLeaseTx(ctx, tx, sp)
		if err != nil {
			return err
		}
		nodeID = sp.NodeID
		if svc.opts.Admit != nil {
			if err := svc.opts.Admit(ctx, tx, Admission{SpaceID: spaceID, NodeID: sp.NodeID, Kind: kind, Role: proto.RoleInquiry, Actor: InquiryActor}); err != nil {
				return err
			}
		}
		if err := inquiryAccountTx(ctx, tx, in.AccountRef); err != nil {
			return err
		}
		spec, err := json.Marshal(LaunchSpec{Prompt: in.Prompt, SystemText: in.SystemText, Model: in.Model, AccountRef: in.AccountRef})
		if err != nil {
			return err
		}
		manifest, err := json.Marshal(map[string]any{"harness": harness.KindClaude, "role": proto.RoleInquiry, "kind": kind, "lease_generation": lease.Generation,
			"account_ref": in.AccountRef, "model": in.Model, "dependencies": dependencyVersions(ctx, tx, sp.NodeID, harness.KindClaude, "")})
		if err != nil {
			return err
		}
		if err := tx.Q.InsertRun(ctx, db.InsertRunParams{ID: runID, SpaceID: spaceID, NodeID: sp.NodeID, Generation: lease.Generation, Kind: kind,
			Role: proto.RoleInquiry, Harness: harness.KindClaude, InstanceID: instanceID, LaunchJson: string(spec), ManifestJson: string(manifest),
			CreatedAt: tx.NowMicros(), CreatedBy: actorRef(InquiryActor), UpdatedAt: tx.NowMicros()}); err != nil {
			return err
		}
		if err := svc.queueCommand(ctx, tx, sp.NodeID, spaceID, runID, lease.Generation, proto.CmdLaunch, "launch:"+runID, proto.LaunchPayload{
			Harness: harness.KindClaude, Role: proto.RoleInquiry, Kind: kind, InstanceID: instanceID, Prompt: in.Prompt, SystemText: in.SystemText,
			Model: in.Model, AccountRef: in.AccountRef, RecordingMaxBytes: in.RecordingMaxBytes}); err != nil {
			return err
		}
		return svc.launchedTx(ctx, tx, InquiryActor, outbox.Run{SpaceID: spaceID, RunID: runID, NodeID: sp.NodeID, Kind: kind, Role: proto.RoleInquiry,
			Harness: harness.KindClaude, InstanceID: instanceID, Generation: lease.Generation})
	})
	if err != nil {
		return nil, err
	}
	svc.hub.Kick(nodeID)
	return svc.GetRun(ctx, runID)
}

// refuseInquiryResumeTx refuses a launch into the instance or the conversation of an inquiry run, of whatever space: the run
// would hold the asker's text with its own kind's tools, and its output would open to everyone (SM-INQ-019). Every launch
// but LaunchInquiry's goes through it, the resumes, restarts and account switches SpaceMan starts itself included.
func refuseInquiryResumeTx(ctx context.Context, tx *store.Tx, instanceID, sessionID string) error {
	found, err := tx.Q.InquiryRunHas(ctx, db.InquiryRunHasParams{InstanceID: instanceID, SessionID: sessionID})
	if err != nil {
		return err
	}
	if found != 0 {
		return errInquiryResume
	}
	return nil
}

// InquiryAccountKind is the only kind of account that serves inquiries: a subscription's setup token.
const InquiryAccountKind = "claude_oauth_token"

// InquiryNode returns the space's node and the version of Claude Code an inquiry would run with there: a node that manages
// Claude Code takes the newest confirmed one whatever its channel is, any other has what is installed. It refuses with
// CodePrecondition while the node can't run inquiries.
func InquiryNode(ctx context.Context, q *db.Queries, spaceID string) (nodeID, version string, err error) {
	sp, err := q.GetSpace(ctx, spaceID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", errSpaceNotFound
	} else if err != nil {
		return "", "", err
	}
	n, err := q.GetNode(ctx, sp.NodeID)
	if err != nil {
		return "", "", err
	}
	if n.ProtocolMinor < proto.MinorInquiry {
		return n.ID, "", apperr.New(apperr.CodePrecondition, "the space's node is too old for inquiries: upgrade its agent")
	}
	var caps proto.Capabilities
	if err := json.Unmarshal([]byte(n.CapabilitiesJson), &caps); err != nil {
		return n.ID, "", err
	}
	for _, h := range caps.Harnesses {
		if h.Kind != harness.KindClaude {
			continue
		}
		if h.Managed {
			return n.ID, harness.ClaudeInquiryVersion(), nil
		}
		if h.Available && harness.ClaudeInquiryVersionOK(h.Version) {
			return n.ID, h.Version, nil
		}
	}
	return n.ID, "", apperr.New(apperr.CodePrecondition, "the space's node has no version of Claude Code that inquiries may run on")
}

// InquiryReadyTx says whether an inquiry could be launched in the space on the account now, by the checks of LaunchInquiry
// and of the node, which the launch would only fail on later.
func InquiryReadyTx(ctx context.Context, tx *store.Tx, spaceID, accountID string) error {
	sp, err := launchSpaceTx(ctx, tx, spaceID)
	if err != nil {
		return err
	}
	if _, err := launchLeaseTx(ctx, tx, sp); err != nil {
		return err
	}
	if _, _, err := InquiryNode(ctx, tx.Q, spaceID); err != nil {
		return err
	}
	return inquiryAccountTx(ctx, tx, accountID)
}

// inquiryAccountTx checks that the account can take an inquiry now. A hold refuses it, also one whose probe is due.
func inquiryAccountTx(ctx context.Context, tx *store.Tx, id string) error {
	a, err := tx.Q.GetAccount(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrInquiryAccount
	} else if err != nil {
		return err
	}
	// A subscription's setup token is the one credential the locked launch takes (docs/contracts/harnesses.md).
	if a.Enabled != 1 || a.Kind != InquiryAccountKind {
		return ErrInquiryAccount
	}
	held, err := tx.Q.ListOpenUsageLimitsByAccount(ctx, id)
	if err != nil {
		return err
	}
	if len(held) > 0 {
		return ErrInquiryAccount
	}
	return nil
}
