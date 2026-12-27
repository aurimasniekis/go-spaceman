package fleet

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/accounts"
	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/buildinfo"
	"github.com/aurimasniekis/go-spaceman/internal/harness"
	"github.com/aurimasniekis/go-spaceman/internal/harness/dist"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/keyring"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/obs/metrics"
	"github.com/aurimasniekis/go-spaceman/internal/outbox"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// Run is one execution attempt of an agent instance (SM-NODE-005: desired and observed state are separate).
type Run struct {
	ID         string `json:"id"`
	SpaceID    string `json:"space_id"`
	NodeID     string `json:"node_id"`
	Generation int64  `json:"generation" doc:"Lease generation the run belongs to"`
	Kind       string `json:"kind" enum:"control,worker,kb,dreamer,diagnostic,inquiry"`
	Role       string `json:"role"`
	Harness    string `json:"harness" enum:"claude-code,codex"`
	InstanceID string `json:"instance_id"`
	SessionID  string `json:"session_id,omitempty"`
	Desired    string `json:"desired" enum:"running,stopped"`
	Observed   string `json:"observed" enum:"pending,starting,running,stopping,exited,failed,lost,unknown"`
	TerminalID string `json:"terminal_id,omitempty"`
	PID        int64  `json:"pid,omitempty"`
	ExitCode   *int64 `json:"exit_code,omitempty"`
	EndReason  string `json:"end_reason,omitempty" doc:"Why the run ended: the node's reason (exited, stopped, killed, lease_expired, …), usage_limit when it ended while at a usage limit, or central's stale_not_on_node, stale_lease_lost or relocated_source_unavailable"`
	Error      string `json:"error,omitempty"`
	Status     string `json:"status,omitempty" doc:"Program-reported status (OSC 7501): idle, working, done, blocked, error"`
	StatusKind string `json:"status_kind,omitempty"`
	Turn       int64  `json:"turn"`
	// Worked is set once the program reported working: it got its prompt, so a conversation exists (migration 0085).
	Worked  bool `json:"-"`
	Adopted bool `json:"adopted"`
	// RecordingDeleted is set once central's copy of the recording was deleted; the recording is then not served.
	RecordingDeleted bool `json:"-"`
	// Limit is the run's open usage limit (ADR-0079): a live run with one is waiting for it to reset.
	Limit *RunLimit `json:"limit,omitempty" doc:"The run's open usage limit, as its node reported it (node protocol 1.12 or later); a live run with one is waiting for the limit to reset"`
	// Waits is derived on read, for a live run only (ADR-0123 §9.1); an ended run of the instance has none.
	Waits *RunWaits `json:"waits,omitempty" doc:"The open event waits of the run's agent instance: how many, the earliest timeout and what it waits for; absent without one"`
	// Failure is the latest non-limit failure class Claude Code reported for the run (node protocol 1.13 or later).
	Failure string `json:"failure,omitempty" enum:"authentication_failed,oauth_org_not_allowed,account_on_hold,verification_required,billing_error,overloaded,invalid_request,model_not_found,server_error,unknown,max_output_tokens,cloud_credential_error" doc:"The latest failure class Claude Code reported for the run (not a usage limit); a run health signal (node protocol 1.13 or later)"`
	// HarnessVersion, HarnessRequested and HarnessFallback are what the node reported launching (minor ≥ 11, ADR-0077).
	HarnessVersion   string     `json:"harness_version,omitempty" doc:"The harness version the run launched, as its node reported it (node protocol 1.11 or later)"`
	HarnessRequested string     `json:"harness_requested,omitempty" doc:"What the run asked for: the profile's pin, else the node's channel (latest, stable or X.Y.Z)"`
	HarnessFallback  string     `json:"harness_fallback,omitempty" doc:"Why another version than the request's target ran (a node-managed channel whose target was not cached yet or unavailable); absent when the target ran"`
	Launch           LaunchSpec `json:"launch"`
	// RestartNeeded is filled for live runs by the API's run reads (AttachRestartNeeded, ADR-0127). It only informs.
	RestartNeeded []string  `json:"restart_needed,omitempty" enum:"harness_version,model,settings,prompt,skills,mcp,account" doc:"What a restart of this live run would change, compared with its launch (ADR-0127). It only informs: SpaceMan never restarts a run for it. Set on run reads"`
	Version       int64     `json:"version"`
	CreatedAt     time.Time `json:"created_at"`
	CreatedBy     string    `json:"created_by" doc:"Who launched it: user:<id>, agent:<run id>, root or system:<component>"`
	// Manifest is the non-secret resolved configuration the run started with (SM-PROMPT-004): prompt versions and
	// content, profile, template and space-role revisions, effective values with their origins, account reference,
	// dependency and policy versions.
	Manifest   json.RawMessage `json:"manifest,omitempty" doc:"Omitted from run lists unless include=manifest"`
	StartedAt  *time.Time      `json:"started_at,omitempty"`
	EndedAt    *time.Time      `json:"ended_at,omitempty"`
	ObservedAt *time.Time      `json:"observed_at,omitempty" doc:"When the node last reported a change to the run (a report that changes nothing, such as a reconnect re-reporting it, doesn't move it)"`
	// Takeover is the terminal takeover in force (SM-UI-004); set by GetRun.
	Takeover *Takeover `json:"takeover,omitempty" doc:"The terminal takeover in force: an operator types into the terminal and automated input is paused"`
	// TerminalSize is the size the run's terminal is held at (ADR-0075); nil is the node's default size.
	TerminalSize *TerminalSize `json:"terminal_size,omitempty" doc:"The size the run's terminal is held at; absent: the node's default size"`
	// TerminalSizing is set by GetRun: whether the run's node can hold a terminal size now.
	TerminalSizing bool `json:"terminal_sizing,omitempty" doc:"Whether the run's node is connected at node protocol 1.10 or later, so its terminal can be resized (set on a single run)"`
}

// LaunchSpec is the non-secret launch description stored with the run.
type LaunchSpec struct {
	Prompt     string            `json:"prompt,omitempty" doc:"Omitted from run lists unless include=prompt"`
	SystemText string            `json:"system,omitempty" doc:"Omitted from run lists unless include=prompt"`
	Model      string            `json:"model,omitempty"`
	Settings   map[string]string `json:"settings,omitempty"`
	Workspace  string            `json:"workspace,omitempty"`
	Worktree   *proto.Worktree   `json:"worktree,omitempty"`
	AccountRef string            `json:"account_ref,omitempty"`
	// Gateway is set when the run's model traffic goes through an LLM gateway instead of an account (ADR-0060).
	Gateway *GatewaySpec `json:"gateway,omitempty"`
	// ModelOverride and SettingsOverride are what the launch itself chose over the role and profile; Model and Settings
	// are what they resolved to. SpaceMan's own restarts and resumes carry only the overrides, so everything else follows
	// the role and profile as they are then (ADR-0125). Runs launched by an earlier version have neither.
	ModelOverride    string            `json:"model_override,omitempty" doc:"The model the launch chose over the role and profile; absent when they decided it"`
	SettingsOverride map[string]string `json:"settings_override,omitempty" doc:"The harness settings the launch chose over the role and profile; absent when they decided them"`
}

func runFromRow(r db.Run) *Run {
	out := &Run{ID: r.ID, SpaceID: r.SpaceID, NodeID: r.NodeID, Generation: r.Generation, Kind: r.Kind, Role: r.Role, Harness: r.Harness,
		InstanceID: r.InstanceID, SessionID: r.SessionID, Desired: r.Desired, Observed: r.Observed, TerminalID: r.TerminalID, PID: r.Pid,
		EndReason: r.EndReason, Error: r.Error, Status: r.Status, StatusKind: r.StatusKind, Turn: r.Turn, Worked: r.Worked != 0, Adopted: r.Adopted == 1, RecordingDeleted: r.RecordingDeletedAt.Valid, Version: r.Version,
		HarnessVersion: r.HarnessVersion, HarnessRequested: r.HarnessRequested, HarnessFallback: r.HarnessFallback,
		CreatedAt: time.UnixMicro(r.CreatedAt).UTC(), CreatedBy: r.CreatedBy, Manifest: json.RawMessage(r.ManifestJson), StartedAt: microsPtr(r.StartedAt), EndedAt: microsPtr(r.EndedAt), ObservedAt: microsPtr(r.ObservedAt)}
	if r.ExitCode.Valid {
		v := r.ExitCode.Int64
		out.ExitCode = &v
	}
	_ = json.Unmarshal([]byte(r.LaunchJson), &out.Launch)
	out.TerminalSize = terminalSizeOf(r.TerminalCols, r.TerminalRows)
	out.Limit = runLimitOf(r)
	out.Failure = r.Failure
	return out
}

// ResumedSession is the session the run was launched to resume (its manifest's session entry), or "" for a run started
// fresh and for one launched before central recorded it.
func (r *Run) ResumedSession() string {
	var m struct {
		Session struct {
			Requested string `json:"requested"`
			Resumed   bool   `json:"resumed"`
		} `json:"session"`
	}
	if json.Unmarshal(r.Manifest, &m) != nil || !m.Session.Resumed {
		return ""
	}
	return m.Session.Requested
}

// Interrupted reports whether a run ended for a reason that says nothing about its program or conversation: the program
// was lost or stopped from outside, or never started. Failed is taken as the latter: a node sets it only while no program
// runs yet, central for a launch it could not send. (Rarely the program runs all the same: the launch was sent, its
// acknowledgement was lost and the account became unusable before it was sent again.) A program that exited or was ended by a signal is not interrupted: the
// reason doesn't tell more.
func (r *Run) Interrupted() bool {
	if r.Observed == proto.RunLost || r.Observed == proto.RunFailed {
		return true
	}
	switch r.EndReason {
	case "holder_lost", "server_stop", "host_shutdown", "killed", "stopped", EndLeaseExpired, EndStoppedByRestart, nodeStoppedBeforeStart,
		EndUsageLimit, EndPlannedRestart, EndStaleNotOnNode, EndStaleLeaseLost, relocatedSourceUnavailable:
		return true
	}
	return false
}

var (
	errRunNotFound = apperr.New(apperr.CodeNotFound, "run not found")
	reRole         = regexp.MustCompile(`^[a-z][a-z0-9-]{0,47}$`)
	reBranch       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,199}$`)
)

// LaunchInput starts a run.
type LaunchInput struct {
	Kind       string            `json:"kind,omitempty" enum:"control,worker,kb,dreamer,diagnostic" doc:"Required unless role names a configured space role"`
	Role       string            `json:"role" doc:"A configured space role (its template, profile and prompt apply), or a free role name"`
	Harness    string            `json:"harness,omitempty" enum:"claude-code,codex" doc:"Required unless the role's profile sets it"`
	InstanceID string            `json:"instance_id,omitempty" doc:"Reuse an instance's harness config and memory checkout; empty creates one"`
	SessionID  string            `json:"session_id,omitempty" doc:"Resume this conversation when the harness supports it"`
	Prompt     string            `json:"prompt,omitempty" maxLength:"100000"`
	SystemText string            `json:"system,omitempty" maxLength:"100000"`
	Model      string            `json:"model,omitempty" maxLength:"128"`
	Settings   map[string]string `json:"settings,omitempty"`
	Workspace  string            `json:"workspace,omitempty" maxLength:"256"`
	Worktree   *proto.Worktree   `json:"worktree,omitempty" doc:"Run in a git worktree of a repository inside the space folder"`
	// Skills are filled by resolution from the space role (not part of the API).
	Skills []proto.Skill `json:"-"`
	// ClaudeSettings are the role profile's Claude Code settings, filled by resolution (not part of the API, ADR-0059).
	ClaudeSettings proto.ClaudeSettings `json:"-"`
	// HarnessVersion is the role profile's harness version pin, filled by resolution (not part of the API, ADR-0077).
	HarnessVersion string `json:"-"`
	// Dream prepares a dream workspace (set by the dream scheduler, not part of the API).
	Dream      *proto.DreamSpec `json:"-"`
	AccountRef string           `json:"account_ref,omitempty"`
	// RequirePoolMember is set by SpaceMan's own resume, switch and restart launches (not part of the API): the launch
	// transaction then checks that a named AccountRef is still in the role's pool, so a pool change between the decision
	// and the launch can't widen the pool (ADR-0090). A ref that left a scoped pool is dropped and the pool picks.
	// Operator- and API-launched runs that name an account leave it unset and keep the named account.
	RequirePoolMember bool `json:"-"`
	// FreshRetryOf is the session a control could not be resumed in, when this launch starts it again in a new one (not
	// part of the API). The manifest records it, and CountRunsCreatedBy leaves such a run out.
	FreshRetryOf string `json:"-"`
	// ReturnHome is set by SpaceMan's own restarts and resumes of an instance (not part of the API, ADR-0118): with
	// failover and switching back on, a named AccountRef that stands in for the instance's home account (homeAccount) is
	// replaced by the home account when that one can take the launch (not held, through the headroom gate). When it
	// can't, the stand-in stays and the launch records it as failover from the home account, so the evidence carries on.
	ReturnHome bool `json:"-"`
	// RecordingMaxBytes is the space's recording quota, filled by launch resolution (not part of the API).
	RecordingMaxBytes int64 `json:"-"`
	// TerminalSize is the size the run's terminal is held at from the start: the space's terminal_cols and
	// terminal_rows limits, filled by launch resolution (not part of the API, ADR-0075). nil: the node's default.
	TerminalSize *TerminalSize `json:"-"`
	// inTx runs inside the launch transaction once the run is inserted (a resume marks its wait and re-points its task
	// there); an error rolls the launch back. manifest adds to the run's manifest. Neither is part of the API.
	inTx     func(ctx context.Context, tx *store.Tx, runID string) error
	manifest map[string]any
	// waitID is the limit wait a resume launches for (Admission.LimitWaitID).
	waitID string
	// AuthorizeKind checks the caller may launch the resolved kind (the API: diagnostics need run:diagnose,
	// SM-CTRL-004). It runs after the space role decided the kind and before anything is written.
	AuthorizeKind func(kind string) error `json:"-"`
}

// LaunchRun creates a run pinned to the space's node and current lease generation and queues the launch command.
// New work is refused while the space is paused, archived or relocating, while its node is drained (ADR-0127), or when
// the node holds no valid lease (it is disconnected): disconnected nodes start no new work (SM-NODE-007), and placement never changes (SM-INV-003).
// It never starts an inquiry run, whoever asks: only LaunchInquiry does (SM-INQ-005). Nor does it continue one's instance or
// conversation as a run of another kind.
func (svc *Service) LaunchRun(ctx context.Context, actor audit.Actor, spaceID string, in LaunchInput) (*Run, error) {
	if in.Kind == proto.KindInquiry { // before anything is looked up; the kind is checked again once it is resolved
		return nil, errInquiryLaunch
	}
	// Resolution replaces Model and Settings with the effective values: keep what the caller chose.
	modelOverride, settingsOverride := in.Model, in.Settings
	var resolved map[string]any
	if svc.opts.ResolveLaunch != nil {
		var err error
		if resolved, err = svc.opts.ResolveLaunch(ctx, spaceID, &in); err != nil {
			return nil, err
		}
	}
	if in.Kind == proto.KindInquiry { // resolution decides the kind of a configured role
		return nil, errInquiryLaunch
	}
	v := &apperr.Validation{}
	switch in.Kind {
	case "control", "worker", "kb", "dreamer", "diagnostic":
	default:
		v.Add("kind", "must be control, worker, kb, dreamer or diagnostic")
	}
	if !reRole.MatchString(in.Role) {
		v.Add("role", "must be a lowercase role name")
	}
	if in.Harness != "claude-code" && in.Harness != "codex" {
		v.Add("harness", "must be claude-code or codex")
	}
	if in.InstanceID != "" && !ids.Valid(ids.Instance, in.InstanceID) {
		v.Add("instance_id", "must be an instance ID")
	}
	if strings.Contains(in.Workspace, "..") || strings.HasPrefix(in.Workspace, "/") {
		v.Add("workspace", "must be a relative path inside the space")
	}
	if w := in.Worktree; w != nil {
		if w.Repo == "" || strings.Contains(w.Repo, "..") || strings.HasPrefix(w.Repo, "/") {
			v.Add("worktree.repo", "must be a relative path inside the space")
		}
		if !reBranch.MatchString(w.Branch) || strings.Contains(w.Branch, "..") || strings.HasSuffix(w.Branch, ".lock") {
			v.Add("worktree.branch", "must be a plain branch name (letters, digits, / . _ -)")
		}
		if w.Base != "" && (!reBranch.MatchString(w.Base) || strings.Contains(w.Base, "..")) {
			v.Add("worktree.base", "must be a branch, tag or commit name")
		}
		if in.Workspace != "" {
			v.Add("workspace", "a worktree launch runs in its worktree; leave workspace empty")
		}
	}
	if err := v.Err(); err != nil {
		return nil, err
	}
	if in.AuthorizeKind != nil {
		if err := in.AuthorizeKind(in.Kind); err != nil {
			return nil, err
		}
	}
	// The gateway's network checks (connection, budget) run before the transaction (ADR-0060 decision 4).
	if svc.opts.Gateway != nil {
		if err := svc.opts.Gateway.PreLaunch(ctx, spaceID, in.Harness); err != nil {
			return nil, err
		}
	}
	if in.InstanceID == "" {
		in.InstanceID = ids.New(ids.Instance)
	}
	requestedAccount := in.AccountRef
	runID := ids.New(ids.Run)
	var nodeID string
	var refused *keptRefusal
	err := svc.s.W().TxNamed(ctx, "fleet.launch_run", func(tx *store.Tx) error {
		refused = nil
		sp, err := launchSpaceTx(ctx, tx, spaceID)
		if err != nil {
			return err
		}
		if in.Role == proto.RoleInquiry {
			// The name is reserved (ADR-0130). A space that had a role of this name before keeps using it.
			if _, err := tx.Q.GetSpaceRole(ctx, db.GetSpaceRoleParams{SpaceID: spaceID, Name: in.Role}); errors.Is(err, sql.ErrNoRows) {
				return errInquiryLaunch
			} else if err != nil {
				return err
			}
		}
		if err := refuseInquiryResumeTx(ctx, tx, in.InstanceID, in.SessionID); err != nil {
			return err
		}
		if err := renameHold(ctx, tx.Q, spaceID, in); err != nil {
			return err
		}
		lease, err := launchLeaseTx(ctx, tx, sp)
		if err != nil {
			return err
		}
		nodeID = sp.NodeID
		if svc.opts.Admit != nil {
			// Nothing is written before this: a refusal that commits keeps only what Admit recorded.
			err := svc.opts.Admit(ctx, tx, Admission{SpaceID: spaceID, NodeID: sp.NodeID, Kind: in.Kind, Role: in.Role, Actor: actor, LimitWaitID: in.waitID})
			if errors.As(err, &refused) {
				return nil
			} else if err != nil {
				return err
			}
		}
		if in.SessionID != "" {
			// Native sessions are node-local (SM-SPACE-008): a session that only ever ran on another node (before a
			// relocation) cannot be resumed here, so the run starts a fresh session with the project's continuity.
			c, err := tx.Q.CountRunsWithSession(ctx, db.CountRunsWithSessionParams{NodeID: sp.NodeID, SpaceID: spaceID, SessionID: in.SessionID})
			if err != nil {
				return err
			}
			if c.Total > 0 && c.OnNode == 0 {
				if resolved == nil {
					resolved = map[string]any{}
				}
				resolved["session"] = map[string]any{"requested": in.SessionID, "resumed": false,
					"reason": "the native session is on another node (the space was relocated); fresh session, project continuity only"}
				in.SessionID = ""
			}
		}
		if in.SessionID != "" || in.FreshRetryOf != "" {
			if resolved == nil {
				resolved = map[string]any{}
			}
			if in.SessionID != "" {
				resolved["session"] = map[string]any{"requested": in.SessionID, "resumed": true}
			} else {
				resolved["session"] = map[string]any{"requested": in.FreshRetryOf, "resumed": false, "fresh_retry": true,
					"reason": "resuming the session failed; fresh session"}
			}
		}
		ul := UsageLimitSettings{KeepAliveMax: DefaultLimitKeepAliveMax}
		if svc.opts.UsageLimitSettings != nil {
			ul = svc.opts.UsageLimitSettings(ctx, tx.Q, spaceID)
		}
		// A harness the space routes through an LLM gateway uses no account, never as a fallback either (ADR-0060 Q1).
		var gw *GatewaySpec
		if svc.opts.Gateway != nil {
			if gw, err = svc.opts.Gateway.Route(ctx, tx, spaceID, in.Harness, in.AccountRef, in.Model); err != nil {
				return err
			}
		}
		// The harness session the launch starts. A fresh Claude Code gateway run gets its session ID from central, chosen
		// after the relocation check above, so the run's token can be bound to it (ADR-0060 decision 5); the run row
		// learns it from the node's report, as for any run, so a run that never started has none.
		session, resume := in.SessionID, in.SessionID != ""
		if gw != nil {
			if resolved == nil {
				resolved = map[string]any{}
			}
			resolved["gateway"] = map[string]any{"kind": gw.Kind, "project_id": gw.ProjectID}
			if session == "" && in.Harness == harness.KindClaude {
				session = harness.NewUUID()
			}
		} else if svc.opts.ResolveAccount != nil {
			// With failover on (a space setting, off by default: ADR-0079 decision 8, Q1), an account with an open hold
			// gives way to another bound account of the harness without one. A gateway run never gets here: it never
			// falls back to a direct account.
			var avoid func(string) (bool, error)
			if ul.Failover {
				avoid = func(id string) (bool, error) { return accountHeld(ctx, tx.Q, id, tx.NowMicros()) }
			}
			// The launch-time headroom gate (a space setting, off by default) only removes accounts from what Resolve may
			// choose: with it on, the pool's order applies even without failover, and no pool account passing refuses
			// the launch. Running agents are never moved for it.
			gated := svc.withHeadroom(ctx, tx.Q, ul, avoid)
			ref := in.AccountRef
			// A restart or resume of an instance on a stand-in account goes home when the home account can take it
			// (ADR-0118); otherwise it stays on the stand-in, recorded as failover from home below.
			home, homeAvoided := "", false
			if in.ReturnHome && ref != "" && gated != nil && ul.Failover && ul.SwitchBack {
				if home, err = homeAccount(ctx, tx.Q, spaceID, in.InstanceID, ref); err != nil {
					return err
				}
				if home != "" {
					if homeAvoided, err = gated(home); err != nil {
						return err
					}
					// Home must also be what a switch would pick with it preferred: bound, enabled and in the role's pool, so
					// ResolveAccount accepts it. Otherwise the restart stays on the stand-in.
					if !homeAvoided {
						target, err := svc.switchTargetTx(ctx, tx, spaceID, in.Harness, in.Role, ref, home)
						if err != nil {
							return err
						}
						homeAvoided = target != home
					}
					if !homeAvoided {
						if resolved == nil {
							resolved = map[string]any{}
						}
						resolved["account_home"] = map[string]any{"from": ref, "to": home}
						ref = home
					}
				}
			}
			// Role pools apply only while failover or the headroom gate is on (ADR-0090 decisions 3 and 4): with both off the
			// resolver ignores them, so a run launched on the space default outside the pool keeps its account. With the
			// gate on the pool governs, and a ref outside it is dropped so the gate picks within the pool.
			rolePoolsApply := gated != nil
			if in.RequirePoolMember && ref != "" && rolePoolsApply {
				if ref, err = poolMemberRef(ctx, tx, spaceID, in.Harness, in.Role, ref); err != nil {
					return err
				}
			}
			if in.AccountRef, err = svc.opts.ResolveAccount(ctx, tx, spaceID, in.Harness, in.Role, ref, gated); err != nil {
				return err
			}
			if svc.headroomOn(ul) {
				if err := svc.checkHeadroom(ctx, tx, ul, spaceID, in.Harness, in.Role, in.AccountRef); err != nil {
					return err
				}
			}
			avoid = gated
			if avoid != nil {
				base, err := svc.opts.ResolveAccount(ctx, tx, spaceID, in.Harness, in.Role, ref, func(string) (bool, error) { return false, nil })
				if homeAvoided {
					// The home account couldn't take the restart: the stand-in is failover from home (ADR-0118).
					base, err = home, nil
				}
				if err == nil && base != in.AccountRef {
					if resolved == nil {
						resolved = map[string]any{}
					}
					reason := "usage_limit"
					if below, _, err := svc.belowHeadroom(ctx, tx.Q, ul, base); err == nil && below {
						reason = "headroom"
					}
					resolved["account_failover"] = map[string]any{"from": base, "to": in.AccountRef, "reason": reason}
				}
			}
		}
		// A held account (or gateway reference) refuses the launch, writing nothing, unless this launch is the hold's
		// probe (ADR-0079 decision 7).
		probe, err := svc.holdCheckTx(ctx, tx, holdTarget(in.AccountRef, gw), ul.KeepAliveMax)
		if err != nil {
			return err
		}
		if probe {
			if resolved == nil {
				resolved = map[string]any{}
			}
			resolved["usage_limit_probe"] = true
		}
		// A worktree of a configured repository (named by its folder or its name) carries the repository, so the node can
		// clone it at its first use (ADR-0044). Folders that are not configured still work as they are.
		var source *proto.RepoSource
		if in.Worktree != nil {
			r, err := tx.Q.GetSpaceRepositoryByPath(ctx, db.GetSpaceRepositoryByPathParams{SpaceID: spaceID, Path: in.Worktree.Repo})
			if errors.Is(err, sql.ErrNoRows) {
				r, err = tx.Q.GetSpaceRepositoryByName(ctx, db.GetSpaceRepositoryByNameParams{SpaceID: spaceID, Name: in.Worktree.Repo})
			}
			switch {
			case err == nil:
				wt := *in.Worktree
				wt.Repo = r.Path
				in.Worktree = &wt
				source = &proto.RepoSource{ID: r.ID, Name: r.Name, Path: r.Path, URL: r.Url, DefaultBranch: r.DefaultBranch, ClonePolicy: r.ClonePolicy,
					KnownHosts: r.KnownHosts}
				if resolved == nil {
					resolved = map[string]any{}
				}
				resolved["repository"] = map[string]any{"id": r.ID, "name": r.Name, "path": r.Path, "url": r.Url, "default_branch": r.DefaultBranch}
			case !errors.Is(err, sql.ErrNoRows):
				return err
			}
		}
		spec := LaunchSpec{Prompt: in.Prompt, SystemText: in.SystemText, Model: in.Model, Settings: in.Settings, Workspace: in.Workspace, Worktree: in.Worktree,
			AccountRef: in.AccountRef, Gateway: gw, ModelOverride: modelOverride, SettingsOverride: settingsOverride}
		specJSON, _ := json.Marshal(spec)
		m := map[string]any{"harness": in.Harness, "role": in.Role, "kind": in.Kind, "lease_generation": lease.Generation,
			"account_ref": in.AccountRef, "model": in.Model, "settings": in.Settings, "dependencies": dependencyVersions(ctx, tx, sp.NodeID, in.Harness, in.HarnessVersion)}
		for k, v := range resolved {
			m[k] = v
		}
		for k, v := range in.manifest {
			m[k] = v
		}
		manifest, _ := json.Marshal(m)
		var termCols, termRows sql.NullInt64
		// A node known to predate minor 10 cannot hold a size: storing one would show a size the run doesn't have.
		if minor, ok := svc.hub.minor(sp.NodeID); ok && minor < proto.MinorTerminalSize {
			in.TerminalSize = nil
		}
		if ts := in.TerminalSize; ts != nil && proto.CheckTerminalSize(ts.Cols, ts.Rows) == nil {
			termCols, termRows = sql.NullInt64{Int64: int64(ts.Cols), Valid: true}, sql.NullInt64{Int64: int64(ts.Rows), Valid: true}
			tx.AfterCommit(func() { svc.hub.pushTerminalSizes(context.WithoutCancel(ctx), sp.NodeID) })
		}
		if err := tx.Q.InsertRun(ctx, db.InsertRunParams{ID: runID, SpaceID: spaceID, NodeID: sp.NodeID, Generation: lease.Generation, Kind: in.Kind,
			Role: in.Role, Harness: in.Harness, InstanceID: in.InstanceID, SessionID: in.SessionID, LaunchJson: string(specJSON), ManifestJson: string(manifest),
			CreatedAt: tx.NowMicros(), CreatedBy: actorRef(actor), UpdatedAt: tx.NowMicros(), TerminalCols: termCols, TerminalRows: termRows}); err != nil {
			if store.IsConstraint(err) && in.Kind == "control" {
				return apperr.New(apperr.CodeConflict, "the space already has an authoritative control run")
			}
			return err
		}
		payload := proto.LaunchPayload{Harness: in.Harness, Role: in.Role, Kind: in.Kind, InstanceID: in.InstanceID, SessionID: session,
			Resume: resume, Prompt: in.Prompt, SystemText: in.SystemText, Model: in.Model, Settings: in.Settings, Workspace: in.Workspace,
			Worktree: in.Worktree, Repository: source, Skills: in.Skills, ClaudeSettings: in.ClaudeSettings, HarnessVersion: in.HarnessVersion, AccountRef: in.AccountRef, Dream: in.Dream,
			RecordingMaxBytes: in.RecordingMaxBytes}
		if err := svc.queueCommand(ctx, tx, sp.NodeID, spaceID, runID, lease.Generation, proto.CmdLaunch, "launch:"+runID, payload); err != nil {
			return err
		}
		if in.inTx != nil {
			if err := in.inTx(ctx, tx, runID); err != nil {
				return err
			}
		}
		return svc.launchedTx(ctx, tx, actor, outbox.Run{SpaceID: spaceID, RunID: runID, NodeID: sp.NodeID, Kind: in.Kind, Role: in.Role,
			Harness: in.Harness, InstanceID: in.InstanceID, Generation: lease.Generation})
	})
	if err != nil {
		return nil, err
	}
	if refused != nil {
		return nil, refused.err
	}
	svc.hub.Kick(nodeID)
	svc.logLaunchAccount(spaceID, runID, actor, requestedAccount, in.AccountRef, resolved)
	if svc.opts.OnRunLaunched != nil {
		svc.opts.OnRunLaunched(runID)
	}
	return svc.GetRun(ctx, runID)
}

// launchSpaceTx returns the space of a launch, or why it takes no new work now.
func launchSpaceTx(ctx context.Context, tx *store.Tx, spaceID string) (db.Space, error) {
	sp, err := tx.Q.GetSpace(ctx, spaceID)
	if errors.Is(err, sql.ErrNoRows) {
		return sp, errSpaceNotFound
	} else if err != nil {
		return sp, err
	}
	switch {
	case sp.State == "archived":
		return sp, apperr.New(apperr.CodePrecondition, "the space is archived")
	case sp.State == "paused":
		return sp, apperr.New(apperr.CodePrecondition, "the space is paused (%s); resume it to start work", sp.PauseMode)
	case sp.DesiredNodeID.Valid:
		return sp, apperr.New(apperr.CodePrecondition, "the space is relocating; launches are blocked until it finishes")
	}
	refused, err := nodeDraining(ctx, tx.Q, sp.NodeID)
	if err != nil {
		return sp, err
	}
	return sp, refused
}

// launchLeaseTx returns the valid lease a launch in the space runs under.
func launchLeaseTx(ctx context.Context, tx *store.Tx, sp db.Space) (db.ExecutionLease, error) {
	lease, err := tx.Q.GetLease(ctx, sp.ID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (lease.State != "active" || !tx.Now.Before(time.UnixMicro(lease.ExpiresAt)) || lease.NodeID != sp.NodeID)) {
		return lease, nodeNotConnectedError{apperr.New(apperr.CodeUnavailable, "the space's node is not connected (no valid execution lease); no new work starts until it reconnects")}
	}
	return lease, err
}

// launchedTx records an inserted run: change feed, audit and the outbound event.
func (svc *Service) launchedTx(ctx context.Context, tx *store.Tx, actor audit.Actor, r outbox.Run) error {
	if err := svc.record(ctx, tx, r.SpaceID, "run", r.RunID, "created", 1); err != nil {
		return err
	}
	if _, err := svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: "run.launched", Target: audit.Target{Type: "run", ID: r.RunID},
		Details: map[string]any{"space_id": r.SpaceID, "kind": r.Kind, "role": r.Role, "harness": r.Harness, "generation": r.Generation}}); err != nil {
		return err
	}
	_, err := svc.opts.Outbox.Enqueue(ctx, tx, outbox.Event{Payload: outbox.RunLaunched{Run: r}, Correlation: r.RunID})
	return err
}

// logLaunchAccount logs the account a launch resolved to, what it named, and why they differ (going home, failover), so
// an account choice can be traced from central's log. Account IDs only: no secret, no prompt.
func (svc *Service) logLaunchAccount(spaceID, runID string, actor audit.Actor, requested, chosen string, resolved map[string]any) {
	if chosen == "" {
		return
	}
	attrs := []any{slog.String(obs.FieldSpaceID, spaceID), slog.String(obs.FieldRunID, runID), slog.String("launch.actor", actorRef(actor)),
		slog.String("account.id", chosen), slog.String("account.requested", requested)}
	if h, ok := resolved["account_home"].(map[string]any); ok {
		attrs = append(attrs, slog.Any("account.home_from", h["from"]))
	}
	if f, ok := resolved["account_failover"].(map[string]any); ok {
		attrs = append(attrs, slog.Any("account.failover_from", f["from"]), slog.Any("account.failover_reason", f["reason"]))
	}
	svc.opts.Log.Info("run account chosen", attrs...)
}

// ReasonRoleRenamePending names a launch held by a role rename whose memory move the node has not reported done yet
// (the rename is pending or failed).
const ReasonRoleRenamePending = "role_rename_pending"

// RenamePendingError is the cause of a launch held by a pending role rename (ADR-0093): the role was renamed and the
// space's node has not moved the role's memory directory yet, so a launch of the new name (or a dream, which reads
// every role's memory) would start without that memory. The hold lifts when the node reports the move.
type RenamePendingError struct {
	RenameID, From, To, NodeID string
	Dream                      bool
	// Failed: the node reported that it could not move the directory (node_state failed); the hold stays until it
	// reports the move done.
	Failed bool
}

func (e *RenamePendingError) Error() string { return ReasonRoleRenamePending + ": " + e.RenameID }

// renameHold refuses a launch while a rename in the space waits for its node move: a launch of the rename's new name,
// of its old name (a new role of that name would start in the directory still to move), or any dream launch in the
// space.
func renameHold(ctx context.Context, q *db.Queries, spaceID string, in LaunchInput) error {
	dream := in.Dream != nil || in.Kind == "dreamer"
	r, err := q.OpenRoleRenameHold(ctx, db.OpenRoleRenameHoldParams{SpaceID: spaceID, Role: in.Role, Dream: b2i(dream)})
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	} else if err != nil {
		return err
	}
	cause := &RenamePendingError{RenameID: r.ID, From: r.FromName, To: r.ToName, NodeID: r.NodeID, Dream: dream && in.Role != r.ToName, Failed: r.NodeState == "failed"}
	state := "has not moved its memory yet"
	if cause.Failed {
		state = "could not move its memory (" + r.NodeMessage + "); it retries when its agent starts again"
	}
	if cause.Dream {
		return apperr.Wrap(apperr.CodePrecondition, cause, "the role %s was renamed to %s and node %s %s (%s); dreams in this space start once it reports the move",
			r.FromName, r.ToName, r.NodeID, state, ReasonRoleRenamePending)
	}
	return apperr.Wrap(apperr.CodePrecondition, cause, "the role %s was renamed to %s and node %s %s (%s); %s launches once the node reports the move",
		r.FromName, r.ToName, r.NodeID, state, ReasonRoleRenamePending, in.Role)
}

func (svc *Service) queueCommand(ctx context.Context, tx *store.Tx, nodeID, spaceID, runID string, gen int64, kind, key string, payload any) error {
	_, err := svc.queueCommandID(ctx, tx, nodeID, spaceID, runID, gen, kind, key, payload)
	return err
}

func (svc *Service) queueCommandID(ctx context.Context, tx *store.Tx, nodeID, spaceID, runID string, gen int64, kind, key string, payload any) (string, error) {
	b, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	id := ids.New(ids.Command)
	return id, tx.Q.InsertNodeCommand(ctx, db.InsertNodeCommandParams{ID: id, NodeID: nodeID, SpaceID: spaceID,
		RunID: sql.NullString{String: runID, Valid: runID != ""}, Generation: gen, Kind: kind, IdempotencyKey: key, PayloadJson: string(b),
		CreatedAt: tx.NowMicros()})
}

// ErrLimitWaiting refuses idle-gated input to a run waiting for its usage limit to reset (ADR-0079 decision 3): typing
// into it would start a turn that fails at once. The input waits for the clear; an operator's own input still goes.
var ErrLimitWaiting = apperr.New(apperr.CodePrecondition, "the run is waiting for its usage limit to reset; notices wait until it clears")

// QueueNotice queues safe (idle-gated) input for a running run inside the caller's transaction and returns the
// command ID; the node refuses it while the program is busy (SM-COMM-003). Call KickRun after the commit.
func (svc *Service) QueueNotice(ctx context.Context, tx *store.Tx, runID, text string, working bool) (string, error) {
	return svc.queueNotice(ctx, tx, runID, text, "notice:"+ids.New(ids.Message), working)
}

// queueNotice is QueueNotice with the command's idempotency key, which tells the kinds of notices apart.
func (svc *Service) queueNotice(ctx context.Context, tx *store.Tx, runID, text, key string, working bool) (string, error) {
	r, err := tx.Q.GetRun(ctx, runID)
	if err != nil {
		return "", err
	}
	if r.Desired != "running" || ended(r.Observed) {
		return "", apperr.New(apperr.CodePrecondition, "the run is not running")
	}
	if r.Kind == proto.KindInquiry {
		return "", errInquiryInput
	}
	if r.LimitKind != "" {
		return "", ErrLimitWaiting
	}
	// Notices are automated input: none while an operator has taken over the terminal (SM-UI-004).
	if err := refuseIfTakenOver(ctx, tx, r.ID); err != nil {
		return "", err
	}
	return svc.queueCommandID(ctx, tx, r.NodeID, r.SpaceID, r.ID, r.Generation, proto.CmdInput, key,
		// working: the node may also type it into a Claude Code turn, which queues it (ADR-0110); only Claude Code is verified.
		proto.InputPayload{Text: text, Working: working && r.Harness == "claude-code"})
}

// NudgeRun types an idle-gated notice into a running run's terminal and audits it as action, in one transaction, then
// wakes the run's node (the control watchdog, ADR-0099). It is refused like every notice: the run is not running, is
// waiting for its usage limit to reset (ErrLimitWaiting) or an operator has taken over its terminal (ErrTakenOver).
func (svc *Service) NudgeRun(ctx context.Context, actor audit.Actor, runID, text string, working bool, action string, details map[string]any) error {
	var nodeID string
	err := svc.s.W().TxNamed(ctx, "fleet.nudge_run", func(tx *store.Tx) error {
		r, err := tx.Q.GetRun(ctx, runID)
		if errors.Is(err, sql.ErrNoRows) {
			return errRunNotFound
		} else if err != nil {
			return err
		}
		nodeID = r.NodeID
		if _, err := svc.QueueNotice(ctx, tx, runID, text, working); err != nil {
			return err
		}
		_, err = svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: action, Target: audit.Target{Type: "run", ID: runID},
			Details: details})
		return err
	})
	if err != nil {
		return err
	}
	svc.hub.Kick(nodeID)
	return nil
}

// MarkEndedRunStopped sets an ended run's desired state to stopped, so it no longer holds the space's single control
// slot (SM-INV-006) and is not treated as wanted.
func (svc *Service) MarkEndedRunStopped(ctx context.Context, runID string) error {
	return svc.s.W().TxNamed(ctx, "fleet.run_settle", func(tx *store.Tx) error {
		r, err := tx.Q.GetRun(ctx, runID)
		if err != nil {
			return err
		}
		if !ended(r.Observed) || r.Desired == "stopped" {
			return nil
		}
		if _, err := tx.Q.SetRunDesired(ctx, db.SetRunDesiredParams{Desired: "stopped", UpdatedAt: tx.NowMicros(), ID: runID}); err != nil {
			return err
		}
		return svc.record(ctx, tx, r.SpaceID, "run", r.ID, "updated", r.Version+1)
	})
}

// CountRunsCreatedBy counts a space's runs of a kind created by an actor since a time (bounded recovery), without the
// fresh retries of failed resumes (LaunchInput.FreshRetryOf).
func (svc *Service) CountRunsCreatedBy(ctx context.Context, spaceID, kind string, actor audit.Actor, since time.Time) (int64, error) {
	return svc.s.R().CountRunsCreatedBy(ctx, db.CountRunsCreatedByParams{SpaceID: spaceID, Kind: kind, CreatedBy: actorRef(actor), CreatedAt: since.UnixMicro()})
}

// SessionPrompt returns the prompt of the run that began an instance's session, or "" when none is known.
func (svc *Service) SessionPrompt(ctx context.Context, spaceID, instanceID, sessionID string) (string, error) {
	b, err := svc.s.R().GetFirstLaunchOfSession(ctx, db.GetFirstLaunchOfSessionParams{SpaceID: spaceID, InstanceID: instanceID, SessionID: sessionID})
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	var spec LaunchSpec
	err = json.Unmarshal([]byte(b), &spec)
	return spec.Prompt, err
}

// ResumesSinceTurn counts the control runs that resumed an instance's session since it last finished a turn, whoever
// started them. One whose program never ran isn't counted, nor one cut off from outside (cutOffOutside).
func (svc *Service) ResumesSinceTurn(ctx context.Context, spaceID, instanceID, sessionID string) (int, error) {
	runs, err := svc.s.R().ListResumesSinceTurn(ctx, db.ListResumesSinceTurnParams{SpaceID: spaceID, InstanceID: instanceID, SessionID: sessionID})
	n := 0
	for _, r := range runs {
		if controlRan(r) && !cutOffOutside(r) {
			n++
		}
	}
	return n, err
}

// cutOffOutside reports whether the run ended with its node or the node's agent: lost, stopped by an agent restart or a planned
// restart, or ended by the lease guard. Nothing suggests the conversation caused it, however often it happens, and the
// restart budgets still bound the restarts. A kill is not one: a session that hangs is ended that way.
func cutOffOutside(r db.Run) bool {
	switch r.EndReason {
	case EndStoppedByRestart, EndPlannedRestart, EndLeaseExpired:
		return true
	}
	return r.Observed == proto.RunLost
}

// LatestControlRun returns the space's newest control run, in any state (control auto-start resumes it, ADR-0056).
func (svc *Service) LatestControlRun(ctx context.Context, spaceID string) (*Run, error) {
	r, err := svc.s.R().GetLatestControlRun(ctx, spaceID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errRunNotFound
	} else if err != nil {
		return nil, err
	}
	return runFromRow(r), nil
}

// IdleControlRuns lists the running control runs whose program reports idle or done (control idle stop, ADR-0056).
func (svc *Service) IdleControlRuns(ctx context.Context) ([]string, error) {
	return svc.s.R().ListIdleControlRuns(ctx)
}

// KickRun wakes the dispatch loop of the run's node.
func (svc *Service) KickRun(ctx context.Context, runID string) {
	if r, err := svc.s.R().GetRun(ctx, runID); err == nil {
		svc.hub.Kick(r.NodeID)
	}
}

// dependencyVersions records what the run depends on, as the node last reported it (SM-PROMPT-004). For Claude Code on a
// node at minor 11 on that manages it (ADR-0077), the harness entry is {requested, node_default}: the profile's pin
// (else the node's channel) and the version the node last reported a new run would get. What the run actually launched
// is on the run row. Every other harness entry (older nodes, unmanaged Claude Code, other harnesses) is the plain
// version string.
func dependencyVersions(ctx context.Context, tx *store.Tx, nodeID, kind, pin string) map[string]any {
	out := map[string]any{"central": buildinfo.Get().Version, "node_protocol": proto.Major}
	n, err := tx.Q.GetNode(ctx, nodeID)
	if err != nil {
		return out
	}
	out["spaceman_agent"] = n.AgentVersion
	var caps proto.Capabilities
	if json.Unmarshal([]byte(n.CapabilitiesJson), &caps) == nil {
		out["runner"] = caps.Runner.Kind + " " + caps.Runner.Version
		for _, h := range caps.Harnesses {
			if h.Kind != kind {
				continue
			}
			if n.ProtocolMinor < proto.MinorHarnessVersion || kind != harness.KindClaude || !h.Managed {
				out[kind] = h.Version
				continue
			}
			requested := pin
			if requested == "" {
				requested = h.Channel
			}
			out[kind] = map[string]any{"requested": requested, "node_default": h.Version}
		}
	}
	return out
}

// failUndispatched ends a run whose launch could not be sent (its account became unusable after the launch was
// accepted): the launch command is cancelled and the run is failed with the reason, so it does not wait forever. Like a
// report that ends a run, it counts the end, publishes run_ended, calls OnRunEnded and advances the space's relocation,
// once: a run that has already ended only has its commands cancelled.
func (svc *Service) failUndispatched(ctx context.Context, runID, endReason, reason string) error {
	var justEnded bool
	var spaceID string
	err := svc.s.W().TxNamed(ctx, "fleet.run_undispatched", func(tx *store.Tx) error {
		r, err := tx.Q.GetRun(ctx, runID)
		if err != nil {
			return err
		}
		if _, err := tx.Q.CancelRunCommands(ctx, db.CancelRunCommandsParams{Reason: reason, RunID: sql.NullString{String: runID, Valid: true}}); err != nil {
			return err
		}
		spaceID, justEnded = r.SpaceID, !ended(r.Observed)
		if !justEnded {
			return nil
		}
		svc.opts.Metrics.RunEnded(metrics.Harness(r.Harness), metrics.RunLaunchFailed)
		// SessionID "" keeps the stored one (a nil would write NULL and fail the NOT NULL constraint).
		if _, err := tx.Q.UpdateRunObserved(ctx, db.UpdateRunObservedParams{Observed: proto.RunFailed, EndReason: endReason, Error: reason, SessionID: "",
			MarkStarted: 0, Now: sql.NullInt64{Int64: tx.NowMicros(), Valid: true}, MarkEnded: 1, ID: r.ID, Generation: r.Generation}); err != nil {
			return err
		}
		if _, err := tx.Q.RevokeRunCredentials(ctx, db.RevokeRunCredentialsParams{RevokedAt: sql.NullInt64{Int64: tx.NowMicros(), Valid: true}, RunID: r.ID}); err != nil {
			return err
		}
		if _, err := svc.queueGatewayRevocation(ctx, tx, r.ID, RevokeLaunchFail); err != nil {
			return err
		}
		if err := svc.record(ctx, tx, r.SpaceID, "run", r.ID, "updated", r.Version+1); err != nil {
			return err
		}
		if err := svc.runEvent(ctx, tx, r, outbox.RunEnded{Run: outboxRun(r), State: proto.RunFailed, EndReason: endReason}); err != nil {
			return err
		}
		_, err = svc.audit.Append(ctx, tx, audit.Event{Actor: audit.System, Action: "run.launch_failed", Target: audit.Target{Type: "run", ID: r.ID},
			Details: map[string]any{"space_id": r.SpaceID, "reason": reason}})
		return err
	})
	if err == nil && justEnded && svc.opts.OnRunEnded != nil {
		svc.opts.OnRunEnded(runID)
	}
	if err == nil && justEnded {
		svc.kickSpaceRelocation(ctx, spaceID)
	}
	return err
}

// StopRun sets a run's desired state to stopped and queues a stop command (interrupt politely, then kill after the
// grace; or kill at once). Stopping a run that has already exited or failed is a no-op, idempotent with success: a node
// without the run (pruned, or wiped) answers a stop with "exited, stopped before start", which would overwrite the
// real end (its reason, exit code, a failure). A lost run is still stopped: its program may live on the node. This is
// the one place that decides it (every caller selects live runs, or wants this idempotence); applyRunReport is left as
// it is, since a node's report of an end is also how a run's first end is recorded.
func (svc *Service) StopRun(ctx context.Context, actor audit.Actor, runID, mode, reason string) (*Run, error) {
	if mode == "" {
		mode = "interrupt"
	}
	if mode != "interrupt" && mode != "kill" {
		return nil, apperr.New(apperr.CodeInvalid, "mode must be interrupt or kill")
	}
	var nodeID string
	var noop bool
	err := svc.s.W().TxNamed(ctx, "fleet.stop_run", func(tx *store.Tx) error {
		r, err := tx.Q.GetRun(ctx, runID)
		if errors.Is(err, sql.ErrNoRows) {
			return errRunNotFound
		} else if err != nil {
			return err
		}
		nodeID = r.NodeID
		// A run parked at its usage limit that somebody stops is not carried on: the stop gives up its wait, so neither
		// the account switch nor the reset resumes it. A wait already resuming (claimed, its launch not yet committed) is
		// settled too: the launch transaction then finds it changed and rolls back, so the stop isn't lost. (Central's own
		// parking stop goes through stopRunTx, not here.)
		if w, err := tx.Q.GetLimitWaitByRun(ctx, runID); err == nil && (w.State == WaitWaiting || w.State == WaitResuming) {
			if err := svc.settleWaitTx(ctx, tx, w, WaitCancelled, WaitRunStopped, actor); err != nil {
				return err
			}
		} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if r.Observed == proto.RunExited || r.Observed == proto.RunFailed {
			noop = true
			return nil
		}
		if err := svc.stopRunTx(ctx, tx, r, mode, reason); err != nil {
			return err
		}
		_, err = svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: "run.stop_requested", Target: audit.Target{Type: "run", ID: runID},
			Details: map[string]any{"mode": mode, "reason": reason}})
		return err
	})
	if err != nil {
		return nil, err
	}
	if !noop {
		svc.hub.Kick(nodeID)
	}
	return svc.GetRun(ctx, runID)
}

// Each stop request carries its own idempotency key: a fixed key per run and mode made a repeat stop (a second
// interrupt after the first was delivered and acted on) a silent no-op, so the run was never stopped again.
func (svc *Service) stopRunTx(ctx context.Context, tx *store.Tx, r db.Run, mode, reason string) error {
	if _, err := tx.Q.SetRunDesired(ctx, db.SetRunDesiredParams{Desired: "stopped", UpdatedAt: tx.NowMicros(), ID: r.ID}); err != nil {
		return err
	}
	// A launch not yet delivered is cancelled instead of being started and stopped.
	if _, err := tx.Q.CancelRunCommands(ctx, db.CancelRunCommandsParams{Reason: "stop requested before delivery", RunID: sql.NullString{String: r.ID, Valid: true}}); err != nil {
		return err
	}
	// An undelivered stop of the same mode is already queued and still carries this request: a second one would only be
	// a second stop for the node, so a burst of retries queues one.
	modes, err := undeliveredStopModes(ctx, tx, r.ID)
	if err != nil {
		return err
	}
	if !slices.Contains(modes, mode) {
		if err := svc.queueCommand(ctx, tx, r.NodeID, r.SpaceID, r.ID, r.Generation, proto.CmdStop, "stop:"+r.ID+":"+mode+":"+ids.New(ids.Command),
			proto.StopPayload{Mode: mode, Grace: 15, Reason: reason}); err != nil {
			return err
		}
	}
	if _, err := tx.Q.RevokeRunCredentials(ctx, db.RevokeRunCredentialsParams{RevokedAt: sql.NullInt64{Int64: tx.NowMicros(), Valid: true}, RunID: r.ID}); err != nil {
		return err
	}
	if _, err := svc.queueGatewayRevocation(ctx, tx, r.ID, RevokeRunStopped); err != nil {
		return err
	}
	return svc.record(ctx, tx, r.SpaceID, "run", r.ID, "updated", r.Version+1)
}

// undeliveredStopModes lists the mode of each stop command of a run that the node has not acknowledged (pending or sent):
// the stops still on their way to it.
func undeliveredStopModes(ctx context.Context, tx *store.Tx, runID string) ([]string, error) {
	cmds, err := tx.Q.ListCommandsByRun(ctx, sql.NullString{String: runID, Valid: true})
	if err != nil {
		return nil, err
	}
	var modes []string
	for _, c := range cmds {
		if c.Kind != proto.CmdStop || (c.State != "pending" && c.State != "sent") {
			continue
		}
		var p proto.StopPayload
		if err := json.Unmarshal([]byte(c.PayloadJson), &p); err != nil {
			return nil, err
		}
		modes = append(modes, p.Mode)
	}
	return modes, nil
}

// queueReconcileStop queues the stop a live run that central wants stopped needs, when a report of it arrives. Each
// attempt has its own key: a fixed key fired once per run, so a run that survived its first stop never got another. It
// queues nothing while an undelivered stop is pending for the run, so the reports that keep arriving while that stop is
// on its way do not pile up stops.
func (svc *Service) queueReconcileStop(ctx context.Context, tx *store.Tx, r db.Run) error {
	modes, err := undeliveredStopModes(ctx, tx, r.ID)
	if err != nil {
		return err
	}
	if len(modes) > 0 {
		return nil
	}
	return svc.queueCommand(ctx, tx, r.NodeID, r.SpaceID, r.ID, r.Generation, proto.CmdStop, "stop:"+r.ID+":reconcile:"+ids.New(ids.Command),
		proto.StopPayload{Mode: "interrupt", Grace: 15, Reason: "central wants this run stopped"})
}

// SendInput queues safe input for a run (delivered only when the program reports idle, unless forced).
func (svc *Service) SendInput(ctx context.Context, actor audit.Actor, runID, text string, force bool) error {
	if text == "" || len(text) > 64<<10 {
		return apperr.New(apperr.CodeInvalid, "text must be 1-65536 bytes")
	}
	text = strings.ReplaceAll(text, "\r\n", "\n")
	if strings.IndexFunc(text, isRefusedControl) >= 0 {
		return apperr.New(apperr.CodeInvalid, "text must not contain control characters (only tab and newline are allowed)")
	}
	var nodeID string
	err := svc.s.W().TxNamed(ctx, "fleet.send_input", func(tx *store.Tx) error {
		r, err := tx.Q.GetRun(ctx, runID)
		if errors.Is(err, sql.ErrNoRows) {
			return errRunNotFound
		} else if err != nil {
			return err
		}
		if r.Desired != "running" {
			return apperr.New(apperr.CodePrecondition, "the run is stopping or stopped")
		}
		if r.Kind == proto.KindInquiry {
			return errInquiryInput
		}
		// While the terminal is taken over, only its holder types, through the takeover (SM-UI-004).
		if err := refuseIfTakenOver(ctx, tx, r.ID); err != nil {
			return err
		}
		nodeID = r.NodeID
		if err := svc.queueCommand(ctx, tx, r.NodeID, r.SpaceID, r.ID, r.Generation, proto.CmdInput, "input:"+ids.New(ids.Message),
			proto.InputPayload{Text: text, Force: force}); err != nil {
			return err
		}
		_, err = svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: "run.input", Target: audit.Target{Type: "run", ID: runID},
			Details: map[string]any{"bytes": len(text), "force": force}})
		return err
	})
	if err == nil {
		svc.hub.Kick(nodeID)
	}
	return err
}

// inputRejected tells the operator that the node refused the input they sent (a blocked program, a takeover, a run that
// ended): the run's audit trail gets the reason and the change feed a "run_input_rejected" entry the run page turns into a toast.
// Notices queued for the run are not the operator's input and are left alone.
func (svc *Service) inputRejected(ctx context.Context, tx *store.Tx, cmd db.NodeCommand, a proto.Ack) error {
	if cmd.Kind != proto.CmdInput || a.Result != proto.AckRejected || !cmd.RunID.Valid || !strings.HasPrefix(cmd.IdempotencyKey, "input:") {
		return nil
	}
	if _, err := svc.audit.Append(ctx, tx, audit.Event{Actor: audit.System, Action: "run.input_rejected", Target: audit.Target{Type: "run", ID: cmd.RunID.String},
		Details: map[string]any{"reason": truncate(a.Reason, 300)}}); err != nil {
		return err
	}
	return svc.record(ctx, tx, cmd.SpaceID, "run_input_rejected", cmd.RunID.String, "created", 0)
}

// GetRun returns a run.
func (svc *Service) GetRun(ctx context.Context, id string) (*Run, error) {
	r, err := svc.s.R().GetRun(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errRunNotFound
	} else if err != nil {
		return nil, err
	}
	out := runFromRow(r)
	if out.Takeover, err = svc.ActiveTakeover(ctx, id); err != nil {
		return nil, err
	}
	out.TerminalSizing = svc.TerminalSizing(r.NodeID)
	if err := svc.attachWaits(ctx, out); err != nil {
		return nil, err
	}
	return out, nil
}

// RunCursor is where a walk of a space's runs stands: after the row (CreatedAt, ID) in the list's order (newest first
// by creation time, then ID). Shown are the live runs older than that row which the first page already returned on top,
// so that the later pages leave them out.
type RunCursor struct {
	CreatedAt int64
	ID        string
	Shown     []string
}

// ListRuns returns a space's runs, newest first. The limit bounds the history: every live run (observed pending,
// starting, running, stopping or unknown; see Live) is always included however old it is, so a long-lived control run
// is never pushed out of the list by newer ended worker runs.
func (svc *Service) ListRuns(ctx context.Context, spaceID string, limit int) ([]*Run, error) {
	out, _, err := svc.ListRunsPage(ctx, spaceID, limit, nil)
	return out, err
}

// WorktreeOwner is the latest run of a worktree (repository and folder): what the worktree list shows of it. It is not
// the whole run, whose launch data can be large.
type WorktreeOwner struct {
	RunID, Role, Observed          string
	Repo, Branch                   string // as the run was launched with them
	CreatedAt                      time.Time
	StartedAt, ObservedAt, EndedAt *time.Time
}

// WorktreeOwners returns, newest first, the latest run of each worktree (repository and folder) of the space whose
// folder is one of folders, however old the run: the owners of the worktrees a node reports.
func (svc *Service) WorktreeOwners(ctx context.Context, spaceID string, folders []string) ([]WorktreeOwner, error) {
	if len(folders) == 0 {
		return nil, nil
	}
	list, err := json.Marshal(folders)
	if err != nil {
		return nil, err
	}
	rows, err := svc.s.R().ListWorktreeOwnerRuns(ctx, db.ListWorktreeOwnerRunsParams{SpaceID: spaceID, Folders: string(list)})
	if err != nil {
		return nil, err
	}
	out := make([]WorktreeOwner, 0, len(rows))
	for _, r := range rows {
		out = append(out, WorktreeOwner{RunID: r.ID, Role: r.Role, Observed: r.Observed, Repo: r.WorktreeRepo, Branch: r.WorktreeBranch,
			CreatedAt: time.UnixMicro(r.CreatedAt).UTC(), StartedAt: microsPtr(r.StartedAt), ObservedAt: microsPtr(r.ObservedAt), EndedAt: microsPtr(r.EndedAt)})
	}
	return out, nil
}

// ListRunsPage returns one page of a space's runs, newest first, and the cursor of the older ones (nil on the last
// page). The first page (no cursor) holds the newest limit runs and every older live run on top; a later page holds at
// most limit of the runs after the cursor that the first page did not return. A walk so returns every run once, also
// one that ended or was launched while it went on (a newer run is not part of the walk).
func (svc *Service) ListRunsPage(ctx context.Context, spaceID string, limit int, after *RunCursor) ([]*Run, *RunCursor, error) {
	var (
		rows []db.Run
		next *RunCursor
		err  error
	)
	if after == nil {
		rows, next, err = svc.firstRunsPage(ctx, spaceID, limit)
	} else {
		rows, next, err = svc.laterRunsPage(ctx, spaceID, limit, after)
	}
	if err != nil {
		return nil, nil, err
	}
	out := make([]*Run, 0, len(rows))
	for _, r := range rows {
		out = append(out, runFromRow(r))
	}
	if err := svc.attachWaitsOfSpace(ctx, spaceID, out); err != nil {
		return nil, nil, err
	}
	return out, next, nil
}

func (svc *Service) firstRunsPage(ctx context.Context, spaceID string, limit int) ([]db.Run, *RunCursor, error) {
	// One row more than the page tells whether there are older runs.
	rows, err := svc.s.R().ListRunsBySpace(ctx, db.ListRunsBySpaceParams{SpaceID: spaceID, Limit: int64(limit) + 1})
	if err != nil {
		return nil, nil, err
	}
	var next *RunCursor
	if len(rows) > limit && limit > 0 {
		rows = rows[:limit]
		next = &RunCursor{CreatedAt: rows[limit-1].CreatedAt, ID: rows[limit-1].ID}
	}
	live, err := svc.s.R().ListActiveRunsBySpace(ctx, spaceID)
	if err != nil {
		return nil, nil, err
	}
	seen := make(map[string]bool, len(rows))
	for _, r := range rows {
		seen[r.ID] = true
	}
	for _, r := range live {
		if seen[r.ID] {
			continue
		}
		rows = append(rows, r)
		if next != nil && (r.CreatedAt < next.CreatedAt || r.CreatedAt == next.CreatedAt && r.ID < next.ID) {
			next.Shown = append(next.Shown, r.ID)
		}
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].CreatedAt != rows[j].CreatedAt {
			return rows[i].CreatedAt > rows[j].CreatedAt
		}
		return rows[i].ID > rows[j].ID
	})
	return rows, next, nil
}

func (svc *Service) laterRunsPage(ctx context.Context, spaceID string, limit int, after *RunCursor) ([]db.Run, *RunCursor, error) {
	shown := make(map[string]bool, len(after.Shown))
	for _, id := range after.Shown {
		shown[id] = true
	}
	// Enough rows to fill the page after leaving out what was shown, and one more to tell whether there are older runs.
	all, err := svc.s.R().ListRunsBySpaceBefore(ctx, db.ListRunsBySpaceBeforeParams{SpaceID: spaceID,
		CreatedAt: after.CreatedAt, ID: after.ID, RowLimit: int64(limit + len(shown) + 1)})
	if err != nil {
		return nil, nil, err
	}
	rows := make([]db.Run, 0, limit)
	for _, r := range all {
		if len(rows) == limit {
			if shown[r.ID] {
				continue
			}
			last := rows[len(rows)-1]
			next := &RunCursor{CreatedAt: last.CreatedAt, ID: last.ID}
			// What the walk has passed leaves the cursor.
			for _, id := range after.Shown {
				if shown[id] {
					next.Shown = append(next.Shown, id)
				}
			}
			return rows, next, nil
		}
		if shown[r.ID] {
			delete(shown, r.ID)
			continue
		}
		rows = append(rows, r)
	}
	return rows, nil, nil
}

// applyReport records a node's observation of a run. Reports for another node or an older lease generation are
// fenced (SM-NODE-006); a run central wants stopped but the node reports running gets a new stop command.
func (svc *Service) applyReport(ctx context.Context, nodeID string, rep proto.RunReport) (fenced bool, err error) {
	return svc.applyRunReport(ctx, nodeID, rep, nil)
}

// applyRunReport is applyReport; with sweep set, the report is central's own reconciliation of a stale run (ADR-0074):
// it applies only while the sweep's signal still holds (stillStale), it also cancels the run's unacknowledged commands
// and sets its desired state to stopped, and the run's end is audited and counted as a sweep. A sweep that no longer
// applies is skipped, not fenced.
func (svc *Service) applyRunReport(ctx context.Context, nodeID string, rep proto.RunReport, sweep *staleRun) (fenced bool, err error) {
	if svc.onReport != nil {
		svc.onReport(rep)
	}
	becameIdle, justEnded, skipped := false, false, false
	takesNotice := false
	switch rep.State {
	case proto.RunPending, proto.RunStarting, proto.RunRunning, proto.RunStopping, proto.RunExited, proto.RunFailed, proto.RunLost:
	default:
		return false, apperr.New(apperr.CodeInvalid, "unknown run state %q", rep.State)
	}
	err = svc.s.W().TxNamed(ctx, "fleet.run_report", func(tx *store.Tx) error {
		r, err := tx.Q.GetRun(ctx, rep.RunID)
		if errors.Is(err, sql.ErrNoRows) {
			fenced = true
			return nil
		} else if err != nil {
			return err
		}
		if sweep != nil {
			if ok, err := svc.stillStale(ctx, tx, r, sweep); err != nil || !ok {
				skipped = true // a report, a reconnect or another sweep got there first
				return err
			}
		}
		if r.NodeID != nodeID || r.SpaceID != rep.SpaceID || r.Generation != rep.Generation {
			fenced = true
			return nil
		}
		// After a relocation the space belongs to another node: whatever the old node still reports for it is fenced,
		// and a run it still has is stopped (SM-NODE-006, ADR-0037).
		if sp, err := tx.Q.GetSpace(ctx, r.SpaceID); err == nil && sp.NodeID != nodeID {
			fenced = true
			return nil
		}
		// An ended run stays ended. A report that it is still pending, starting, running or stopping arrived late (the
		// node sends reports concurrently, and both it and central treat exited, failed and lost as final), so it must not
		// reopen the run: that would end it a second time and publish a second run_ended event.
		if ended(r.Observed) && !ended(rep.State) {
			fenced = true
			return nil
		}
		// Within one run row the node's state only moves forward (pending, starting, running, stopping, then ended), and a
		// row's generation never changes. A live report behind what central already has, or one without the terminal
		// central already recorded, was read before the newer one and delivered after it (the duplicate-launch path
		// reports from the session goroutine, outside the launch's ordering): applying it would lose the newer state and
		// clear terminal_id (ADR-0086). It is ignored, not fenced: fencing would stop a live run. A run central wants
		// stopped still gets its stop command.
		if staleReport(r, rep) {
			// Logged after commit: the write transaction does no I/O (AGENTS.md). Only ids and states are logged.
			tx.AfterCommit(func() {
				obs.Component(svc.opts.Log, "fleet").Debug("run report ignored: behind the recorded state",
					slog.String(obs.FieldRunID, r.ID), slog.String("run.recorded_state", r.Observed), slog.String("run.reported_state", rep.State))
			})
			if r.Desired == "stopped" {
				return svc.queueReconcileStop(ctx, tx, r)
			}
			return nil
		}
		// A run the stale-run sweeper ended stays exactly as it ended it (ADR-0074): a node that reconnects later and
		// reports a final state from its journal would otherwise end the run a second time or replace the sweep's reason.
		if (r.EndReason == EndStaleNotOnNode || r.EndReason == EndStaleLeaseLost) && ended(r.Observed) {
			fenced = true
			return nil
		}
		// The run's usage limit (minor ≥ 12, ADR-0079): a report without one keeps what is stored. A run that ends while
		// at a limit, without central having asked it to stop, ended because of it.
		curLimit := storedLimit(r)
		nextLimit, hasLimit := reportedLimit(curLimit, rep, tx.Now)
		limitChanged := hasLimit && nextLimit != curLimit
		if !hasLimit {
			nextLimit = curLimit
		}
		// An end recorded as usage_limit stays so when a later report clears the limit.
		nodeReason := rep.Reason
		// The override applies to the report that ends the run; an end already recorded keeps its reason (only an end
		// recorded as usage_limit is restored when a later report repeats the node's own reason).
		// A run central stopped to park it at its limit (it has a limit wait) ended because of the limit too (UL-7).
		// One central stopped for a planned restart says so (ADR-0127).
		parked, restarted := false, false
		if sweep == nil && ended(rep.State) && !ended(r.Observed) && r.Desired == "stopped" {
			if w, err := tx.Q.GetLimitWaitByRun(ctx, r.ID); err == nil {
				parked = w.Cause != WaitCausePlannedRestart
				restarted = !parked && w.State != WaitCancelled && !restartArmed(w)
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		if sweep == nil && ended(rep.State) && (!ended(r.Observed) && (nextLimit.kind != "" && r.Desired != "stopped" || parked) || ended(r.Observed) && r.EndReason == EndUsageLimit) {
			rep.Reason = EndUsageLimit
		} else if sweep == nil && ended(rep.State) && (restarted || ended(r.Observed) && r.EndReason == EndPlannedRestart) {
			rep.Reason = EndPlannedRestart
		}
		// A report that changes nothing (every hello re-reports the node's whole journal, ended runs included) writes
		// nothing: no version, no change-feed entry, so a reconnect doesn't make every open UI refetch its runs.
		// The failure class (minor ≥ 13): a report without one keeps what is stored; an unlisted value counts as none.
		failure := proto.FailureClass(rep.Failure)
		failureChanged := failure != "" && failure != r.Failure || failure == "" && rep.FailureCleared && r.Failure != ""
		// The settings check of an ended inquiry run (minor ≥ 22, ADR-0130). The first one stays.
		checked := r.Kind == proto.KindInquiry && r.InquirySettings == "" && ended(rep.State) && rep.InquirySettings != ""
		if sweep == nil && !limitChanged && !failureChanged && !checked && reportUnchanged(r, rep) {
			return nil
		}
		var exit sql.NullInt64
		if rep.ExitCode != nil {
			exit = sql.NullInt64{Int64: int64(*rep.ExitCode), Valid: true}
		}
		if _, err := tx.Q.UpdateRunObserved(ctx, db.UpdateRunObservedParams{Observed: rep.State, TerminalID: rep.TerminalID, CoreID: rep.CoreID,
			Identity: rep.Identity, Pid: int64(rep.PID), ExitCode: exit, EndReason: rep.Reason, Error: truncate(rep.Error, 2000), Status: rep.Status,
			StatusKind: rep.StatusKind, Turn: int64(min(rep.Turn, math.MaxInt64)), //nolint:gosec // saturated above
			Adopted: b2i(rep.Adopted), SessionID: rep.SessionID, Now: sql.NullInt64{Int64: tx.NowMicros(), Valid: true},
			MarkStarted: b2i(rep.State == proto.RunRunning || rep.State == proto.RunExited || rep.State == proto.RunFailed), MarkEnded: b2i(ended(rep.State)),
			ID: r.ID, Generation: r.Generation}); err != nil {
			return err
		}
		version := r.Version + 1
		// An inquiry run's usage limit and failure are stored on the run and nothing else follows from them: no hold on its
		// account (nor the end of one), no wait, switch, retry or resume, no notice to control (SM-INQ-019).
		inquiry := r.Kind == proto.KindInquiry
		// The harness version the run launched (minor ≥ 11, ADR-0077): a report without one keeps what was recorded.
		// What was requested and why another version ran are stored only when they are a valid request and a known
		// fallback reason; anything else is dropped (review S2).
		if proto.IsHarnessVersion(rep.HarnessVersion) {
			requested, fallback := reportHarness(rep)
			n, err := tx.Q.SetRunHarness(ctx, db.SetRunHarnessParams{HarnessVersion: rep.HarnessVersion,
				HarnessRequested: requested, HarnessFallback: fallback, Now: tx.NowMicros(), ID: r.ID, Generation: r.Generation})
			if err != nil {
				return err
			}
			version += n
		}
		if failureChanged {
			n, err := tx.Q.SetRunFailure(ctx, db.SetRunFailureParams{Failure: failure, Now: tx.NowMicros(), ID: r.ID, Generation: r.Generation})
			if err != nil {
				return err
			}
			version += n
		}
		if checked {
			n, err := tx.Q.SetRunInquirySettings(ctx, db.SetRunInquirySettingsParams{InquirySettings: proto.InquirySettings(rep.InquirySettings),
				Now: tx.NowMicros(), ID: r.ID, Generation: r.Generation})
			if err != nil {
				return err
			}
			version += n
		}
		if limitChanged && inquiry {
			n, err := tx.Q.SetRunLimit(ctx, db.SetRunLimitParams{LimitKind: nextLimit.kind, LimitResetsAt: nextLimit.resets, LimitSince: nextLimit.since,
				Now: tx.NowMicros(), ID: r.ID, Generation: r.Generation})
			if err != nil {
				return err
			}
			version += n
		} else if limitChanged {
			n, err := svc.applyLimitTx(ctx, tx, r, curLimit, nextLimit)
			if err != nil {
				return err
			}
			version += n
			// An account switch is decided before control hears of the limit (ADR-0090): control isn't told to leave a run
			// alive that is about to move.
			sr := r
			if rep.SessionID != "" {
				sr.SessionID = rep.SessionID
			}
			sr.Turn = max(sr.Turn, int64(min(rep.Turn, math.MaxInt64))) //nolint:gosec // saturated
			if err := svc.switchOnLimitTx(ctx, tx, sr, curLimit, nextLimit, !ended(rep.State)); err != nil {
				return err
			}
			if err := svc.limitWindowTx(ctx, tx, r.ID, curLimit, nextLimit); err != nil {
				return err
			}
			// When the run is parked depends on its limit (the limit-wait job's next due time).
			tx.AfterCommit(svc.wakeDeadlines)
		}
		var refused *AccountFailureEvent // told once the run is parked, if this report parks it
		if failureChanged && !inquiry {
			// An account-level class holds the account and moves the run; one that ended cancels its move (ADR-0111).
			fr := r
			if rep.SessionID != "" {
				fr.SessionID = rep.SessionID
			}
			fr.Turn = max(fr.Turn, int64(min(rep.Turn, math.MaxInt64))) //nolint:gosec // saturated
			ev, err := svc.accountFailureTx(ctx, tx, fr, r.Failure, failure, !ended(rep.State))
			if err != nil {
				return err
			}
			refused = ev
			if err := svc.runFailureTx(ctx, tx, r, failure); err != nil {
				return err
			}
		}
		if sweep != nil {
			// Nothing for the run may reach the node any more, and the node is no longer told to keep it (sendReconcile).
			if _, err := tx.Q.CancelAllRunCommands(ctx, db.CancelAllRunCommandsParams{Reason: "run ended by the stale-run sweeper", RunID: sql.NullString{String: r.ID, Valid: true}}); err != nil {
				return err
			}
			if r.Desired != "stopped" {
				if _, err := tx.Q.SetRunDesired(ctx, db.SetRunDesiredParams{Desired: "stopped", UpdatedAt: tx.NowMicros(), ID: r.ID}); err != nil {
					return err
				}
				version++
			}
		}
		if r.Observed != rep.State {
			svc.opts.Metrics.RunStarted(metrics.Harness(r.Harness), startResult(rep))
			if ended(rep.State) {
				svc.opts.Metrics.RunEnded(metrics.Harness(r.Harness), metrics.RunEndReason(endReason(rep)))
				if _, err := tx.Q.RevokeRunCredentials(ctx, db.RevokeRunCredentialsParams{RevokedAt: sql.NullInt64{Int64: tx.NowMicros(), Valid: true}, RunID: r.ID}); err != nil {
					return err
				}
				if _, err := svc.queueGatewayRevocation(ctx, tx, r.ID, RevokeRunEnded); err != nil {
					return err
				}
			}
		}
		if r.Desired == "stopped" && !ended(rep.State) {
			if err := svc.queueReconcileStop(ctx, tx, r); err != nil {
				return err
			}
		}
		// The first finished turn of a run an account switch started verifies the switch (ADR-0090 §3.4 step 5).
		if err := svc.switchTurnTx(ctx, tx, r, int64(min(rep.Turn, math.MaxInt64)), nextLimit); err != nil { //nolint:gosec // saturated
			return err
		}
		// A program that reports working got its prompt, so a --resume it was started with took, however the run ends later
		// (resumeFailedTx, switchEndedTx). Only the latest status is stored, and the turn count moves only when a turn ends.
		if r.Worked == 0 && (r.Status == "working" || rep.Status == "working") {
			if err := tx.Q.SetRunWorked(ctx, r.ID); err != nil {
				return err
			}
			r.Worked = 1
		}
		// A report that advances the turn counter is when the turn ended: the evidence below is ordered after it.
		// So is a report that the run stopped at an error, whose turn count may follow in a later report (ADR-0128).
		turnEnded := int64(min(rep.Turn, math.MaxInt64)) > r.Turn //nolint:gosec // saturated
		stopped := !ended(rep.State) && rep.Status == "error" && (r.Status != rep.Status || r.Observed != rep.State || turnEnded)
		// A run blocked at its sign-in prompt stopped as well: the time it got there is stored too, also when the report
		// that says so carries no new turn.
		signIn := !ended(rep.State) && stoppedAtSignIn(rep.Status, rep.StatusKind)
		atSignIn := signIn && (r.Status != rep.Status || r.StatusKind != rep.StatusKind)
		if turnEnded || atSignIn || stopped && r.Status != rep.Status {
			if err := tx.Q.SetRunTurnEnded(ctx, db.SetRunTurnEndedParams{Now: sql.NullInt64{Int64: tx.NowMicros(), Valid: true}, ID: r.ID}); err != nil {
				return err
			}
		}
		// The previous turn finished without a failure (ADR-0111): never decided at that turn's own idle report, whose
		// StopFailure class may still be on its way, only when the next turn starts a settle time later with no class.
		if sweep == nil && !inquiry && cleanTurnEvidence(r, rep, failure, tx.Now) {
			// It ends an episode of transient failures: its retries start again.
			if r.FailureRetries != 0 || r.FailureSince.Valid {
				n, err := tx.Q.ResetRunFailureEpisode(ctx, db.ResetRunFailureEpisodeParams{Now: tx.NowMicros(), ID: r.ID})
				if err != nil {
					return err
				}
				version += n
			}
			// And the run's account works, so its account-failure holds end (never on a run its account refused).
			if err := svc.accountWorksTx(ctx, tx, r); err != nil {
				return err
			}
		}
		// A limit that clears while the program is idle counts as turning idle: the notices held for it go out and
		// control's idle stop is armed again (ADR-0079 decision 3).
		limitCleared := limitChanged && curLimit.kind != "" && nextLimit.kind == ""
		becameIdle = !ended(rep.State) && (rep.Status == "idle" || rep.Status == "done") && (r.Status != rep.Status || r.Observed != rep.State || limitCleared)
		takesNotice = !ended(rep.State) && rep.Status == "working" && rep.StatusKind == proto.StatusKindBackground &&
			(r.Status != rep.Status || r.StatusKind != rep.StatusKind || r.Observed != rep.State || limitCleared)
		// A run stopped at an error is at its prompt too: messages may be noticed, its retry prompt falls due, and if
		// nothing continues it control is told (ADR-0128).
		if stopped || !ended(rep.State) && rep.Status == "error" && limitCleared {
			takesNotice = true
			tx.AfterCommit(svc.wakeDeadlines)
		}
		if atSignIn || signIn && (limitCleared || r.Observed != rep.State) {
			tx.AfterCommit(svc.wakeDeadlines) // nothing is noticed there: only whether it is told that it stays
		}
		justEnded = ended(rep.State) && !ended(r.Observed)
		// A run that turns idle at a transient API error is due for its retry prompt after a while (ADR-0111).
		if stored := r.Failure; becameIdle && (TransientFailureClass(stored) && !failureChanged || failureChanged && TransientFailureClass(failure)) {
			tx.AfterCommit(svc.wakeDeadlines)
		}
		if !r.StartedAt.Valid && (rep.State == proto.RunRunning || (justEnded && rep.State == proto.RunExited)) {
			if err := svc.runEvent(ctx, tx, r, outbox.RunStarted{Run: outboxRun(r), Adopted: rep.Adopted}); err != nil {
				return err
			}
		}
		// A control the node reports running for the first time replaces a parked one (ADR-0079).
		if r.Kind == "control" && !controlRan(r) {
			cur, err := tx.Q.GetRun(ctx, r.ID)
			if err != nil {
				return err
			}
			if controlRan(cur) {
				if err := svc.supersedeControlWaitsTx(ctx, tx, audit.System, cur); err != nil {
					return err
				}
			}
		}
		if justEnded {
			if err := svc.endRunTakeoverTx(ctx, tx, r); err != nil {
				return err
			}
			if err := svc.clearRunDialogsTx(ctx, tx, r); err != nil {
				return err
			}
			// A planned restart brings the run back however it ended (ADR-0127); no other wait is written then.
			er := r
			if rep.SessionID != "" {
				er.SessionID = rep.SessionID
			}
			er.Turn = max(er.Turn, int64(min(rep.Turn, math.MaxInt64))) //nolint:gosec // saturated
			restarting, err := svc.restartEndTx(ctx, tx, er)
			if err != nil {
				return err
			}
			// A run that ends, or is lost or swept, while at its limit is parked: it comes back at the reset (ADR-0079
			// decision 4). One somebody asked to stop is not.
			switch {
			case restarting || inquiry: // an inquiry run's kind never parks and it has no wait, so the cases below would do nothing either
			case nextLimit.kind != "" && r.Desired != "stopped":
				pr := r
				if rep.SessionID != "" {
					pr.SessionID = rep.SessionID
				}
				pr.Turn = max(pr.Turn, int64(min(rep.Turn, math.MaxInt64))) //nolint:gosec // saturated
				why := rep.State
				if sweep != nil {
					why = sweep.Reason
				}
				if err := svc.parkEndedTx(ctx, tx, pr, nextLimit, why); err != nil {
					return err
				}
			case sweep == nil && r.Desired == "running" && nodeReason == EndStoppedByRestart && rep.State == proto.RunExited:
				// An agent restart stopped a run that was still wanted: resume it, or give it up after the cap (ADR-0098).
				sid := r.SessionID
				if rep.SessionID != "" {
					sid = rep.SessionID
				}
				if err := svc.restartEndedTx(ctx, tx, r, sid, max(r.Turn, int64(min(rep.Turn, math.MaxInt64)))); err != nil { //nolint:gosec // saturated
					return err
				}
			case sweep == nil && r.Desired != "stopped" && r.Turn == 0 && rep.Turn == 0 && r.Worked == 0 &&
				(rep.State == proto.RunFailed || rep.State == proto.RunExited):
				// A resumed run that ended before it started working: its --resume may have failed (review S4). One that
				// worked and ends later, also in its first turn, is an ordinary end.
				if err := svc.resumeFailedTx(ctx, tx, r); err != nil {
					return err
				}
			}
			if err := svc.switchEndedTx(ctx, tx, r, max(r.Turn, int64(min(rep.Turn, math.MaxInt64)))); err != nil { //nolint:gosec // saturated
				return err
			}
			ev := outbox.RunEnded{Run: outboxRun(r), State: rep.State, EndReason: outbox.CleanID(rep.Reason)}
			if nodeReason != rep.Reason {
				ev.NodeReason = outbox.CleanID(nodeReason)
			}
			if rep.ExitCode != nil {
				c := int64(*rep.ExitCode)
				ev.ExitCode = &c
			}
			if err := svc.runEvent(ctx, tx, r, ev); err != nil {
				return err
			}
			if sweep != nil {
				if err := svc.auditStaleRun(ctx, tx, r, sweep); err != nil {
					return err
				}
			}
		}
		if err := svc.record(ctx, tx, r.SpaceID, "run", r.ID, "updated", version); err != nil {
			return err
		}
		// An armed account switch parks the run at its idle point (ADR-0090 §3.4 step 2); a run a usage limit moved goes
		// back to its original account at one once that account has reset (ADR-0105).
		if sweep == nil && !ended(rep.State) {
			if err := svc.restartAtIdleTx(ctx, tx, r.ID, rep.Status); err != nil { // a planned restart goes first
				return err
			}
			if err := svc.drainAtIdleTx(ctx, tx, r.ID, rep.Status, rep.StatusKind); err != nil { // its node is being drained
				return err
			}
			if err := svc.switchAtIdleTx(ctx, tx, r.ID, rep.Status, rep.StatusKind); err != nil {
				return err
			}
			if err := svc.switchBackAtIdleTx(ctx, tx, r.ID, rep.Status); err != nil {
				return err
			}
		}
		if refused != nil {
			return svc.tellAccountFailureTx(ctx, tx, *refused)
		}
		return nil
	})
	if err == nil && becameIdle && svc.opts.OnRunIdle != nil {
		svc.opts.OnRunIdle(rep.RunID)
	}
	if err == nil && takesNotice && svc.opts.OnRunTakesNotice != nil {
		svc.opts.OnRunTakesNotice(rep.RunID)
	}
	if err == nil && justEnded && svc.opts.OnRunEnded != nil {
		svc.opts.OnRunEnded(rep.RunID)
	}
	if err == nil && justEnded {
		svc.kickSpaceRelocation(ctx, rep.SpaceID)
	}
	if err == nil && justEnded && sweep != nil {
		svc.opts.Metrics.RunReconciledStale(metrics.StaleReason(sweep.Reason))
	}
	if fenced && sweep == nil {
		svc.opts.Metrics.LeaseFenced()
	}
	if skipped || (fenced && sweep != nil) {
		return true, err
	}
	return fenced, err
}

// reportHarness is what a report's harness request and fallback are stored as: a valid request and a known fallback
// reason, anything else dropped (review S2).
func reportHarness(rep proto.RunReport) (requested, fallback string) {
	requested, fallback = rep.HarnessRequested, rep.HarnessFallback
	if proto.CheckHarnessVersion(requested) != nil {
		requested = ""
	}
	if !dist.IsFallback(fallback) {
		fallback = ""
	}
	return requested, fallback
}

// reportUnchanged reports whether applying rep to r would change nothing applyRunReport stores (it would only move
// observed_at): the same observed state and fields, no start or end to mark, the same harness version, and no stop to
// queue again.
func reportUnchanged(r db.Run, rep proto.RunReport) bool {
	exitSame := (rep.ExitCode == nil && !r.ExitCode.Valid) || (rep.ExitCode != nil && r.ExitCode.Valid && int64(*rep.ExitCode) == r.ExitCode.Int64)
	markStarted := rep.State == proto.RunRunning || rep.State == proto.RunExited || rep.State == proto.RunFailed
	if r.Observed != rep.State || r.TerminalID != rep.TerminalID || r.CoreID != rep.CoreID || r.Identity != rep.Identity ||
		r.Pid != int64(rep.PID) || !exitSame || r.EndReason != rep.Reason || r.Error != truncate(rep.Error, 2000) || r.Status != rep.Status ||
		r.StatusKind != rep.StatusKind || r.Turn != int64(min(rep.Turn, math.MaxInt64)) || //nolint:gosec // saturated above
		r.Adopted != b2i(rep.Adopted) || (rep.SessionID != "" && rep.SessionID != r.SessionID) ||
		(markStarted && !r.StartedAt.Valid) || ended(rep.State) != r.EndedAt.Valid {
		return false
	}
	if proto.IsHarnessVersion(rep.HarnessVersion) {
		requested, fallback := reportHarness(rep)
		if r.HarnessVersion != rep.HarnessVersion || r.HarnessRequested != requested || r.HarnessFallback != fallback {
			return false
		}
	}
	return r.Desired != "stopped" || ended(rep.State)
}

// liveRank orders the live states a node reports for one run. Central's own RunUnknown ranks below them all (-1), so
// a reconnecting node's re-reported journal replaces it.
func liveRank(state string) int {
	switch state {
	case proto.RunPending:
		return 0
	case proto.RunStarting:
		return 1
	case proto.RunRunning:
		return 2
	case proto.RunStopping:
		return 3
	}
	return -1
}

// staleReport reports whether a live report is older than the run's recorded live state: an earlier state, or the same
// one without the terminal central already has (no node path clears a run's terminal while it is live). Ended runs and
// ended reports are handled by applyRunReport's other guards.
func staleReport(r db.Run, rep proto.RunReport) bool {
	if ended(rep.State) || ended(r.Observed) {
		return false
	}
	if rep.TerminalID == "" && r.TerminalID != "" {
		return true
	}
	return liveRank(rep.State) < liveRank(r.Observed)
}

func outboxRun(r db.Run) outbox.Run {
	return outbox.Run{SpaceID: r.SpaceID, RunID: r.ID, NodeID: r.NodeID, Kind: r.Kind, Role: r.Role, Harness: r.Harness, InstanceID: r.InstanceID,
		Generation: r.Generation}
}

// runEvent records a run lifecycle event in the run's transaction; the run is the correlation.
func (svc *Service) runEvent(ctx context.Context, tx *store.Tx, r db.Run, p outbox.Payload) error {
	_, err := svc.opts.Outbox.Enqueue(ctx, tx, outbox.Event{Payload: p, Correlation: r.ID})
	return err
}

func ended(s string) bool { return s == proto.RunExited || s == proto.RunFailed || s == proto.RunLost }

// EndLeaseExpired is the node's end reason for a run its space's lease guard ended (SM-NODE-007): the node had not
// renewed the lease. Its error says why the guard did.
const EndLeaseExpired = "lease_expired"

// nodeStoppedBeforeStart is the node's end reason for a run stopped before its program started: it exits without ever
// having run.
const nodeStoppedBeforeStart = "stopped before start"

// RunUnknown is the observed state central records for the runs of a node that disconnected (SM-NODE-005); nodes
// never report it.
const RunUnknown = "unknown"

// Live reports whether a run in this observed state is live: not yet exited, failed or lost. It is the one definition
// of an active run that spaceman_runs_list shows and the space and node concurrency limits count (the SQL of
// ListLiveWorkRunsInSpace and ListLiveWorkRunsOnNode spells out the same states). desired is not part of it: a run
// that ended on its own keeps desired = "running".
func Live(observed string) bool {
	switch observed {
	case proto.RunPending, proto.RunStarting, proto.RunRunning, proto.RunStopping, RunUnknown:
		return true
	}
	return false
}

func startResult(rep proto.RunReport) metrics.RunStartResult {
	switch {
	case rep.State == proto.RunFailed && rep.Error != "":
		return metrics.RunFailed
	case rep.Adopted:
		return metrics.RunAdopted
	}
	return metrics.RunLaunched
}

func endReason(rep proto.RunReport) string {
	switch rep.Reason {
	case "exited", "killed", EndLeaseExpired, "stopped", EndUsageLimit:
		return rep.Reason
	case "holder_lost", "server_stop", "host_shutdown":
		return "lost"
	}
	if rep.State == proto.RunLost {
		return "lost"
	}
	return "exited"
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

func b2i(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// RunPrincipal is the identity behind a run credential (agents; never a Casbin subject, ADR-0012).
type RunPrincipal struct {
	RunID      string
	SpaceID    string
	Kind       string
	Role       string
	InstanceID string
	Generation int64
}

// runToken returns the run's credential, creating it on first use. A run keeps one token for its lifetime: the launch
// may be re-sent until the node acknowledges it, and every copy must carry the token the harness already holds. The
// token is stored as a MAC (for authentication) and sealed (for re-delivery); revocation ends it (run ended).
func (svc *Service) runToken(ctx context.Context, runID string) (string, error) {
	if enc, err := svc.s.R().GetActiveRunToken(ctx, runID); err == nil {
		b, err := svc.kr.Open(keyring.PurposeCredential, runTokenAAD(runID), enc)
		if err != nil {
			return "", err
		}
		return string(b), nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	tok, err := randToken(RunTokenPrefix)
	if err != nil {
		return "", err
	}
	m, err := svc.mac(tok)
	if err != nil {
		return "", err
	}
	sealed, err := svc.kr.Seal(keyring.PurposeCredential, runTokenAAD(runID), []byte(tok))
	if err != nil {
		return "", err
	}
	err = svc.s.W().TxNamed(ctx, "fleet.issue_run_token", func(tx *store.Tx) error {
		// Another dispatch may have created it meanwhile: reuse that one.
		if enc, err := tx.Q.GetActiveRunToken(ctx, runID); err == nil {
			b, err := svc.kr.Open(keyring.PurposeCredential, runTokenAAD(runID), enc)
			tok = string(b)
			return err
		}
		return tx.Q.InsertRunCredential(ctx, db.InsertRunCredentialParams{Mac: m, RunID: runID, CreatedAt: tx.NowMicros(), TokenEnc: sealed})
	})
	return tok, err
}

func runTokenAAD(runID string) []byte { return []byte("run_token:" + runID) }

// AuthenticateRun resolves a run credential while the run is active and its credential unrevoked.
func (svc *Service) AuthenticateRun(ctx context.Context, tok string) (*RunPrincipal, error) {
	if !strings.HasPrefix(tok, RunTokenPrefix) || len(tok) != len(RunTokenPrefix)+43 {
		return nil, errBadCredential
	}
	macs, err := svc.macs(tok)
	if err != nil {
		return nil, err
	}
	for _, m := range macs {
		c, err := svc.s.R().GetRunCredential(ctx, m)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		} else if err != nil {
			return nil, err
		}
		if c.RevokedAt.Valid || c.Desired != "running" || ended(c.Observed) {
			return nil, errBadCredential
		}
		return &RunPrincipal{RunID: c.RunID, SpaceID: c.SpaceID, Kind: c.Kind, Role: c.Role, InstanceID: c.InstanceID, Generation: c.Generation}, nil
	}
	return nil, errBadCredential
}

// QueueSpaceCommand queues a space-level command (no run) for the space's node at its current lease generation,
// inside the caller's transaction, and returns the command ID; call KickSpace after the commit. It fails while the
// node holds no valid lease: work in a space only happens on its current node.
func (svc *Service) QueueSpaceCommand(ctx context.Context, tx *store.Tx, spaceID, kind, key string, payload any) (string, error) {
	return svc.QueueSpaceCommandForRun(ctx, tx, spaceID, "", kind, key, payload)
}

// QueueSpaceCommandForRun is QueueSpaceCommand for a command about one run (dream.commit).
func (svc *Service) QueueSpaceCommandForRun(ctx context.Context, tx *store.Tx, spaceID, runID, kind, key string, payload any) (string, error) {
	sp, err := tx.Q.GetSpace(ctx, spaceID)
	if err != nil {
		return "", errSpaceNotFound
	}
	lease, err := tx.Q.GetLease(ctx, spaceID)
	if err != nil || lease.State != "active" || !tx.Now.Before(time.UnixMicro(lease.ExpiresAt)) || lease.NodeID != sp.NodeID {
		return "", apperr.New(apperr.CodeUnavailable, "the space's node is not connected (no valid execution lease)")
	}
	return svc.queueCommandID(ctx, tx, sp.NodeID, spaceID, runID, lease.Generation, kind, key, payload)
}

// KickSpace wakes the delivery of commands to the space's node.
func (svc *Service) KickSpace(ctx context.Context, spaceID string) {
	if sp, err := svc.s.R().GetSpace(ctx, spaceID); err == nil {
		svc.hub.Kick(sp.NodeID)
	}
}

// poolMemberRef keeps a named account ref only while it is still in the role's pool. A role with a pool of its own never
// widens (ADR-0090), so a ref that left it is dropped to "" and the resolver's scoped path picks from the pool (priority,
// holds) or refuses when nothing is usable. A role without a pool of its own keeps the ref. Callers run it only when role
// pools apply at all (failover on); see the call site.
func poolMemberRef(ctx context.Context, tx *store.Tx, spaceID, harness, role, ref string) (string, error) {
	scoped, err := accounts.RoleScoped(ctx, tx, spaceID, harness, role)
	if err != nil || !scoped {
		return ref, err
	}
	pool, err := accounts.PoolAccounts(ctx, tx, spaceID, harness, role)
	if err != nil {
		return "", err
	}
	// Stored refs (a run's launch spec, a wait's account) are resolved account IDs, and PoolAccounts returns IDs, so
	// comparing IDs is enough.
	if slices.Contains(pool, ref) {
		return ref, nil
	}
	return "", nil
}

// isRefusedControl reports a C0 control, DEL or C1 control (U+0080-U+009F) other than tab and newline: an escape
// sequence or a carriage return typed into the terminal would act on the program instead of being read as the message,
// and U+009B (CSI) is one in terminals that read C1 (it ends a bracketed paste). Other non-ASCII text is accepted.
func isRefusedControl(r rune) bool {
	return (r < 0x20 && r != '\t' && r != '\n') || (r >= 0x7f && r <= 0x9f)
}
