// Package proto defines the versioned node protocol `spaceman.node/v1` between central and spaceman-agent
// (SM-NODE-001…009, ADR-0006).
//
// Transport: the node dials wss://<central>/agent/v1/connect with `Authorization: Bearer <node credential>` and
// the subprotocol `spaceman.node.v1`. Every WebSocket text message is one Envelope. Central is the only authority:
// the node executes commands and reports what it observes; it never decides placement or starts work on its own.
//
// Execution authority: each space has a lease (space, node, generation, expiry). Every command and every run report
// carries the generation; anything with a stale generation is fenced (rejected and counted). Leases are renewed in
// heartbeats; a node that loses central keeps running within the lease plus the disconnect grace, then stops runs
// (and a lease-guard terminal enforces the same bound even if the daemon dies, ADR-0017).
package proto

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"
)

// Version identifiers.
const (
	Subprotocol = "spaceman.node.v1"
	// Major is the protocol major version; MinMinor..MaxMinor is the range this build accepts.
	Major    = 1
	MinMinor = 0
	// 1: agent tool calls (tool.call / tool.result); 2: memory sync, KB acceptance, dreams, usage and transcripts;
	// 3: space relocation (space.relocate.* commands, relocation reports and transfers, ADR-0037); 4: configured space
	// repositories (space.repos.sync, repository sources on launches, repos.status reports, ADR-0044); 5: memory flush
	// before a backup (memory.flush / memory.flushed, ADR-0045); 6: terminal takeover (takeover.state, takeover.input,
	// takeover.ended; SM-UI-004, ADR-0046); 7: repository SSH keys (ssh_key and known_hosts on repository sources,
	// ADR-0057); 8: Claude Code settings on launches (claude_settings, ADR-0059); 9: gateway runs (the launch's gateway
	// address and its child token in the secrets, delivered to the harness; ADR-0060); 10: run terminal sizes
	// (terminal.sizes, ADR-0075); 11: harness versions (the profile's pin on launches, the launched version on run
	// reports and node-managed harness details in capabilities, ADR-0077); 12: usage limits (the limit a node detected
	// in a run's transcript on run reports, ADR-0079); 13: account usage (a run's StopFailure class and the source of a
	// limit's reset time on run reports, account-switching plan §3.9); 14: role rename (the memory.rename command,
	// memory.renamed reports and memory.renamed.ack, ADR-0093); 15: terminal dialogs (run.dialog, ADR-0102); 16: worktree
	// removal (the space.worktree.remove command and worktree.removed reports, ADR-0107); 17: agent attachment uploads
	// (attachment.stage and attachment.stage_ack, ADR-0109); 18: acknowledged final usage reports (usage.ack, ADR-0113);
	// 19: recordings central will never store (recording.ack with gone, ADR-0114); 20: disk usage reports (disk.usage, ADR-0121);
	// 21: pruning ended instances' folders (instance.prune_check and instance.prune_verdict, ADR-0126); 22: inquiry runs
	// (their locked launch, the settings check on run reports, and inquiry.call and inquiry.reply, ADR-0130)
	MaxMinor = 23
	// ConnectPath is the WebSocket endpoint on central.
	ConnectPath = "/agent/v1/connect"
	// MaxMessage bounds one envelope (recording chunks travel in their own bounded messages).
	MaxMessage = 4 << 20
)

// Message types.
const (
	// node → central
	TypeHello            = "hello"
	TypeHeartbeat        = "heartbeat"
	TypeAck              = "ack"
	TypeRunReport        = "run.report"
	TypeRecording        = "recording.chunk"
	TypeToolCall         = "tool.call"         // minor ≥ 1: an agent's SpaceMan tool call, forwarded by the MCP bridge
	TypeMemorySync       = "memory.sync"       // minor ≥ 2: new role-memory history, as a git bundle
	TypeMemoryStatus     = "memory.status"     // minor ≥ 2: the node's view of its memory collections
	TypeKBResult         = "kb.result"         // minor ≥ 2: the outcome of a kb.accept command
	TypeUsage            = "usage.report"      // minor ≥ 2: a run's usage, from its native transcript
	TypeTranscript       = "transcript.chunk"  // minor ≥ 2: part of a run's native transcript, after the run ended
	TypeRelocationReport = "relocation.report" // minor ≥ 3: the outcome of a space.relocate.* command
	TypeRelocationUpload = "relocation.upload" // minor ≥ 3: part of an exported state file, uploaded by the source
	TypeRelocationFetch  = "relocation.fetch"  // minor ≥ 3: the destination asks for part of a relocation file
	TypeRepoStatus       = "repos.status"      // minor ≥ 4: the state of a space's configured repositories
	TypeMemoryFlushed    = "memory.flushed"    // minor ≥ 5: the outcome of a memory.flush
	TypeTakeoverEnded    = "takeover.ended"    // minor ≥ 6: the node could not hold a takeover (attach failed, terminal closed)
	TypeNodeCapabilities = "node.capabilities" // minor ≥ 11: the node's current capabilities, re-reported between hellos
	TypeMemoryRenamed    = "memory.renamed"    // minor ≥ 14: the outcome of a memory.rename command
	TypeDiskUsage        = "disk.usage"        // minor ≥ 20: the node's disk usage by space and category (diskusage.go)

	// central → node
	TypeWelcome             = "welcome"
	TypeLeaseGrant          = "lease.grant"
	TypeLeaseRevoke         = "lease.revoke"
	TypeCommand             = "command"
	TypeReconcile           = "reconcile" // central's desired state for every run assigned to the node
	TypeRecordingAck        = "recording.ack"
	TypeToolResult          = "tool.result"           // minor ≥ 1
	TypeMemoryAck           = "memory.ack"            // minor ≥ 2
	TypeTranscriptAck       = "transcript.ack"        // minor ≥ 2
	TypeRelocationUploadAck = "relocation.upload_ack" // minor ≥ 3
	TypeRelocationData      = "relocation.data"       // minor ≥ 3: the answer to a relocation.fetch
	TypeMemoryFlush         = "memory.flush"          // minor ≥ 5: checkpoint and sync spaces' role memory now (backup prep)
	TypeTakeoverState       = "takeover.state"        // minor ≥ 6: every active takeover of the node's runs (the whole set)
	TypeTakeoverInput       = "takeover.input"        // minor ≥ 6: an operator's keystrokes for a taken-over terminal
	TypeMemoryRenamedAck    = "memory.renamed.ack"    // minor ≥ 14: central recorded a memory.renamed report
	TypeError               = "error"
)

// Envelope is one protocol message.
type Envelope struct {
	V    int             `json:"v"`
	ID   string          `json:"id"`
	Type string          `json:"type"`
	TS   time.Time       `json:"ts"`
	Body json.RawMessage `json:"body,omitempty"`
}

// Encode builds an envelope around body.
func Encode(id, typ string, now time.Time, body any) ([]byte, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	return json.Marshal(Envelope{V: Major, ID: id, Type: typ, TS: now.UTC(), Body: b})
}

// Decode parses an envelope and checks the major version.
func Decode(data []byte) (Envelope, error) {
	if len(data) > MaxMessage {
		return Envelope{}, errors.New("proto: message too large")
	}
	var e Envelope
	if err := json.Unmarshal(data, &e); err != nil {
		return Envelope{}, fmt.Errorf("proto: %w", err)
	}
	if e.V != Major {
		return Envelope{}, fmt.Errorf("proto: unsupported major version %d", e.V)
	}
	if e.Type == "" || e.ID == "" {
		return Envelope{}, errors.New("proto: message without type or id")
	}
	return e, nil
}

// Body decodes an envelope body into v.
func (e Envelope) Decode(v any) error {
	if len(e.Body) == 0 {
		return errors.New("proto: empty body")
	}
	return json.Unmarshal(e.Body, v)
}

// Capabilities is the node's inventory, reported in hello (SM-NODE-002) and, from minor 11 on, re-reported in
// node.capabilities (NodeCapabilities) whenever a node-managed harness's cache or channel targets change and at least
// every 30 minutes, so central's copy stays current between connections.
type Capabilities struct {
	OS        string          `json:"os"`
	Arch      string          `json:"arch"`
	Runner    RunnerInfo      `json:"runner"`
	Harnesses []HarnessInfo   `json:"harnesses"`
	Git       *ToolInfo       `json:"git,omitempty"`
	Features  []string        `json:"features"`
	Extra     json.RawMessage `json:"extra,omitempty"`
	// Warnings are conditions on the node an operator has to act on, in the agent's words.
	Warnings []string `json:"warnings,omitempty" doc:"Conditions on the node an operator has to act on"`
}

// RunnerInfo describes the node's runner.
type RunnerInfo struct {
	Kind    string `json:"kind"` // herdr-core
	Version string `json:"version"`
	CoreID  string `json:"core_id"`
	Error   string `json:"error,omitempty"`
	// Mode says who runs herdr-core on the node (ADR-0127): "embedded" (the agent; stopping its unit or container ends the
	// node's runs) or "external" (a runner host; the agent restarts without ending them). Empty from an agent that predates it.
	Mode string `json:"mode,omitempty"`
}

// HarnessInfo describes one installed harness and its advertised capabilities (SM-HARN-003). Version and Path are what
// a new run of the harness would get at the time of the report: the detected binary on an unmanaged node, the node's
// channel target (else its newest cached version) on a managed one.
type HarnessInfo struct {
	Kind         string   `json:"kind"` // claude-code, codex
	Version      string   `json:"version,omitempty"`
	Path         string   `json:"path,omitempty"`
	Available    bool     `json:"available"`
	Error        string   `json:"error,omitempty"`
	Capabilities []string `json:"capabilities"`
	// Minor ≥ 11 (ADR-0077), node-managed harnesses only: Managed is set, Channel is the node's default (latest,
	// stable or X.Y.Z), Resolved the memoised channel targets (latest, stable) with when they were resolved, Cached
	// the verified cached versions (newest first) and CacheBytes their size on disk. Version and Path are then what a
	// new run of the node's channel would get now.
	Managed    bool                       `json:"managed,omitempty"`
	Channel    string                     `json:"channel,omitempty"`
	Resolved   map[string]HarnessResolved `json:"resolved,omitempty"`
	Cached     []string                   `json:"cached,omitempty"`
	CacheBytes int64                      `json:"cache_bytes,omitempty"`
}

// ToolInfo describes a tool binary.
type ToolInfo struct {
	Version string `json:"version"`
	Path    string `json:"path"`
}

// Hello is the node's first message.
type Hello struct {
	AgentVersion string       `json:"agent_version"`
	MinMinor     int          `json:"min_minor"`
	MaxMinor     int          `json:"max_minor"`
	Capabilities Capabilities `json:"capabilities"`
	Capacity     int          `json:"capacity"`
	// Runs is the node's journal view of every run it knows (observed state), for reconciliation.
	Runs []RunReport `json:"runs"`
	// Leases are the leases the node believes it holds.
	Leases []LeaseState `json:"leases"`
	// LastLeases are the highest lease generations the node ever had of the spaces whose folder it still has, also of those
	// that moved away. After a restore central learns from them where a space was last. Optional: older agents don't send it.
	LastLeases []LastLease `json:"last_leases,omitempty"`
}

// LastLease is the highest generation of a space's lease that a node had.
type LastLease struct {
	SpaceID    string `json:"space_id"`
	Generation int64  `json:"generation"`
}

// Welcome is central's reply to hello.
type Welcome struct {
	NodeID            string        `json:"node_id"`
	Minor             int           `json:"minor"`
	ServerTime        time.Time     `json:"server_time"`
	HeartbeatInterval time.Duration `json:"heartbeat_interval_ns"`
	LeaseTTL          time.Duration `json:"lease_ttl_ns"`
	DisconnectGrace   time.Duration `json:"disconnect_grace_ns"`
}

// LeaseState is a lease as one side knows it.
type LeaseState struct {
	SpaceID    string    `json:"space_id"`
	Generation int64     `json:"generation"`
	ExpiresAt  time.Time `json:"expires_at"`
}

// LeaseGrant grants or renews a lease. A higher generation replaces the old one; the node must stop runs of the
// old generation (they are fenced).
type LeaseGrant struct {
	LeaseState
	// Workdir is the space's managed folder name on the node (under the agent's spaces directory).
	Workdir string `json:"workdir"`
	// DisconnectPolicy is how the node stops the space's runs once the lease plus the disconnect grace has passed
	// without central: interrupt (Esc/Ctrl+C, then kill) or kill.
	DisconnectPolicy string `json:"disconnect_policy"`
	// Grace is the disconnect grace the node adds to ExpiresAt.
	Grace time.Duration `json:"grace_ns"`
}

// LeaseRevoke ends a lease: the node stops the space's runs per Mode (interrupt or kill).
type LeaseRevoke struct {
	SpaceID    string `json:"space_id"`
	Generation int64  `json:"generation"`
	Reason     string `json:"reason"`
	Mode       string `json:"mode"` // interrupt, kill
}

// Heartbeat renews leases and reports load.
type Heartbeat struct {
	Leases  []LeaseState `json:"leases"`
	Running int          `json:"running"`
	// CentralLost is how long the node was disconnected before this connection (0 on a fresh start).
	Load map[string]float64 `json:"load,omitempty"`
}

// Command kinds.
const (
	CmdLaunch       = "run.launch"
	CmdStop         = "run.stop"
	CmdInterrupt    = "run.interrupt"
	CmdInput        = "run.input"
	CmdPrepare      = "space.prepare"
	CmdKBAccept     = "kb.accept"        // minor ≥ 2: merge an accepted KB proposal into the KB's base branch
	CmdDreamDone    = "dream.commit"     // minor ≥ 2: checkpoint a dream's memory, then advance its evidence positions
	CmdReposSync    = "space.repos.sync" // minor ≥ 4: clone and fetch configured repositories, then report their state
	CmdMemoryRename = "memory.rename"    // minor ≥ 14: move a renamed role's memory folder (ADR-0093)
	// CmdWorktreeRemove (minor ≥ 16, ADR-0107) is declared in worktree.go.
	// minor ≥ 3: relocation steps (ADR-0037). They are not execution: the node accepts them without a valid lease (the
	// source's lease is revoked while it relocates; the destination has none yet). Central is the only sender.
	CmdRelocateCheck   = "space.relocate.check"   // source: flush memory and uploads, then inspect the space folder
	CmdRelocateExport  = "space.relocate.export"  // source: bundle unpushed, dirty and untracked state and upload it
	CmdRelocatePrepare = "space.relocate.prepare" // destination: materialize repositories, memory and exported state
	CmdRelocateRelease = "space.relocate.release" // source after finalizing (retain or delete); destination after a cancel
)

// IsRelocation reports whether a command kind is a relocation step.
func IsRelocation(kind string) bool {
	switch kind {
	case CmdRelocateCheck, CmdRelocateExport, CmdRelocatePrepare, CmdRelocateRelease:
		return true
	}
	return false
}

// Skill is one skill version's files (guidance only; never executed by SpaceMan).
type Skill struct {
	Name    string            `json:"name"`
	Version int64             `json:"version"`
	SHA256  string            `json:"sha256"`
	Files   map[string]string `json:"files"`
}

// Worktree is a git worktree for one writer: Repo is a repository folder relative to the space folder, Branch the
// branch to check out there (created from Base, default HEAD, when it does not exist). The node never resets,
// deletes or force-updates anything (SM-REPO-006).
type Worktree struct {
	Repo   string `json:"repo"`
	Branch string `json:"branch"`
	Base   string `json:"base,omitempty"`
}

// Command is an instruction from central (SM-NODE-003). CommandID is stable; delivering the same command twice
// is acknowledged "duplicate" and has no further effect (SM-NODE-004).
type Command struct {
	CommandID      string          `json:"command_id"`
	Kind           string          `json:"kind"`
	SpaceID        string          `json:"space_id"`
	RunID          string          `json:"run_id,omitempty"`
	Generation     int64           `json:"generation"`
	IdempotencyKey string          `json:"idempotency_key"`
	Payload        json.RawMessage `json:"payload,omitempty"`
}

// Ack results.
const (
	AckAccepted  = "accepted"
	AckDuplicate = "duplicate"
	AckRejected  = "rejected"
)

// Ack acknowledges a command (receipt, not completion: completion arrives as run reports).
type Ack struct {
	CommandID string `json:"command_id"`
	Result    string `json:"result"`
	Reason    string `json:"reason,omitempty"`
}

// Run states as observed by the node.
const (
	RunPending  = "pending"
	RunStarting = "starting"
	RunRunning  = "running"
	RunStopping = "stopping"
	RunExited   = "exited"
	RunFailed   = "failed"
	RunLost     = "lost"
)

// RunReport is the node's observation of a run (SM-NODE-005). It carries the lease generation the run belongs to.
type RunReport struct {
	RunID      string `json:"run_id"`
	SpaceID    string `json:"space_id"`
	Generation int64  `json:"generation"`
	State      string `json:"state"`
	TerminalID string `json:"terminal_id,omitempty"`
	CoreID     string `json:"core_id,omitempty"`
	Identity   string `json:"identity,omitempty"`
	PID        int    `json:"pid,omitempty"`
	ExitCode   *int   `json:"exit_code,omitempty"`
	Reason     string `json:"reason,omitempty"`
	Error      string `json:"error,omitempty"`
	Status     string `json:"status,omitempty"`      // program-reported (OSC 7501; from Claude Code's hooks when it reports none, ADR-0133): idle, working, done, blocked, error
	StatusKind string `json:"status_kind,omitempty"` // OSC 7501 kind (permission, question, auth), StatusKindBackground or StatusKindHooks
	Turn       uint64 `json:"turn,omitempty"`
	SessionID  string `json:"session_id,omitempty"` // harness conversation id when known
	Adopted    bool   `json:"adopted,omitempty"`    // an existing process was adopted instead of launching
	// Minor ≥ 11 (ADR-0077), once the node knows them (the starting report after the version is resolved, and every
	// report after it): the harness version the run launched, what was requested (the profile's pin, else the node's
	// channel) and, when another version than the request's target ran, the fallback reason.
	HarnessVersion   string `json:"harness_version,omitempty"`
	HarnessRequested string `json:"harness_requested,omitempty"`
	HarnessFallback  string `json:"harness_fallback,omitempty"`
	// Minor ≥ 12 (ADR-0079): the run's open usage limit on every report while the node knows of one, and Cleared once
	// it is over. Nil carries no limit information, so the receiver keeps what it has; always nil below minor 12
	// (ForMinor).
	Limit *RunLimit `json:"limit,omitempty"`
	// Minor ≥ 13: the latest non-limit StopFailure class of the run (one of FailureClasses), a run health signal. Empty
	// carries none, so the receiver keeps what it has; always empty below minor 13 (ForMinor).
	Failure string `json:"failure,omitempty"`
	// FailureCleared (minor ≥ 13) says the failure is over: the run started a new turn after it. The node repeats it on
	// every report until another failure arrives; it never accompanies a Failure.
	FailureCleared bool `json:"failure_cleared,omitempty"`
	// InquirySettings (minor ≥ 22, ADR-0130) is what the log of an ended inquiry run says about settings of the account's
	// organisation (InquirySettingsNone and the others); empty when no check was made. Always empty below minor 22
	// (ForMinor).
	InquirySettings string    `json:"inquiry_settings,omitempty"`
	ObservedAt      time.Time `json:"observed_at"`
}

// Reconcile is central's desired state of the node's runs, sent after hello and on demand.
type Reconcile struct {
	Runs []DesiredRun `json:"runs"`
}

// DesiredRun is what central wants for one run.
type DesiredRun struct {
	RunID      string `json:"run_id"`
	SpaceID    string `json:"space_id"`
	Generation int64  `json:"generation"`
	Desired    string `json:"desired"` // running, stopped
}

// RecordingChunk ships recording records (internal/recording.Record JSON) of one run to central. Records carry their
// node-assigned sequence numbers; central stores each sequence once, so re-shipping after a reconnect is harmless.
type RecordingChunk struct {
	RunID   string            `json:"run_id"`
	SpaceID string            `json:"space_id"`
	Records []json.RawMessage `json:"records"`
}

// RecordingAck confirms the highest stored sequence of a run's recording. Gone (minor ≥ 19, ADR-0114), when set, says
// central will never store the run's recording (RecordingRefused, RecordingDeleted): the node stops shipping it.
type RecordingAck struct {
	RunID string `json:"run_id"`
	Seq   uint64 `json:"seq"`
	Gone  string `json:"gone,omitempty"`
}

// Error is a fatal protocol error; the receiver closes the connection.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// LaunchPayload is the body of run.launch. It never contains secrets: the node fetches the run's secrets with the
// run credential through its own authenticated channel when it materializes the launch (ADR-0009).
type LaunchPayload struct {
	Harness string `json:"harness"` // claude-code, codex
	Role    string `json:"role"`
	Kind    string `json:"kind"` // control, worker, kb, dreamer, diagnostic
	// InstanceID selects the harness config overlay; SessionID resumes an existing conversation when supported.
	InstanceID string            `json:"instance_id"`
	SessionID  string            `json:"session_id,omitempty"`
	Resume     bool              `json:"resume,omitempty"`
	Prompt     string            `json:"prompt,omitempty"` // initial instruction (non-secret)
	SystemText string            `json:"system,omitempty"` // appended system prompt (non-secret)
	Model      string            `json:"model,omitempty"`
	Settings   map[string]string `json:"settings,omitempty"`
	Workspace  string            `json:"workspace,omitempty"` // relative to the space folder
	// Worktree asks the node to run in a git worktree of a repository in the space folder (SM-REPO-002).
	Worktree *Worktree `json:"worktree,omitempty"`
	// Repository is the worktree's configured repository (minor ≥ 4, ADR-0044): the node clones it first when its
	// folder is missing and its clone policy is not manual.
	Repository *RepoSource `json:"repository,omitempty"`
	// Skills are materialized into the harness's own skills folder when the harness supports it (SM-MCP-004).
	Skills []Skill `json:"skills,omitempty"`
	// ClaudeSettings are the profile's Claude Code settings.json keys (minor ≥ 8, ADR-0059), set in the run's own
	// settings.json. Central dispatches a launch that has them only to a node that negotiated minor 8.
	ClaudeSettings ClaudeSettings `json:"claude_settings,omitempty"`
	// HarnessVersion is the profile's harness version pin (minor ≥ 11, ADR-0077): latest, stable or an exact X.Y.Z;
	// empty follows the node's channel. It overrides the node's channel; an exact version is downloaded when missing
	// and never falls back to another one. Central dispatches a pinned launch only to a node that negotiated minor 11.
	HarnessVersion string `json:"harness_version,omitempty"`
	// AccountRef names the account whose secrets are attached (non-secret; recorded in the run manifest).
	AccountRef string `json:"account_ref,omitempty"`
	// Gateway is set, at dispatch only, when the run's model traffic goes through an LLM gateway (minor ≥ 9, ADR-0060):
	// the harness is pointed at its address with the child token in Secrets[SecretGatewayToken], and no other
	// credential. It is not secret.
	Gateway *GatewayLaunch `json:"gateway,omitempty"`
	// Dream asks the node to prepare a dream workspace (minor ≥ 2, ADR-0027).
	Dream *DreamSpec `json:"dream,omitempty"`
	// RecordingMaxBytes bounds the run's terminal recording on the node (the space's recording_quota_bytes limit,
	// ADR-0045). 0 (an older central) keeps the node's default of DefaultRecordingMaxBytes. Older nodes ignore it.
	RecordingMaxBytes int64 `json:"recording_max_bytes,omitempty"`
	// Secrets and RunToken are injected by central only into the message on the wire at dispatch time; they are
	// never stored with the command, logged or echoed in reports. The node writes them only to the run's 0600 secret
	// file, which the launcher shim reads and unlinks before exec (ADR-0009); they never reach the runner's env.
	Secrets  map[string]string `json:"secrets,omitempty"`
	RunToken string            `json:"run_token,omitempty"`
}

// SecretGatewayToken is the LaunchPayload.Secrets key of a gateway run's child token (Harbor Pilot, ADR-0060). Central
// sets it at dispatch, only for a node at MinorGatewayToken or later, together with LaunchPayload.Gateway; the harness
// adapters turn it into the harness's own variable (ANTHROPIC_AUTH_TOKEN, HARBOR_PILOT_TOKEN), never forwarding it
// under this name.
const SecretGatewayToken = "SPACEMAN_GATEWAY_TOKEN"

// MinorGatewayToken is the first minor version whose agent delivers SecretGatewayToken to the harness (HP-T4). An older
// agent would drop it and start the harness on whatever login the node user has, a fallback to a direct account that
// ADR-0060 forbids (Q1), so central fails a gateway launch to such a node as agent_too_old before minting.
const MinorGatewayToken = 9

// GatewayHarborPilot is the GatewayLaunch kind of a Harbor Pilot gateway.
const GatewayHarborPilot = "harbor-pilot"

// GatewayLaunch is where a gateway run's harness sends its model traffic (ADR-0060 decisions 3 and 6).
type GatewayLaunch struct {
	Kind string `json:"kind"`
	// BaseURL is the gateway origin runs reach (the connection's run_base_url, or its base_url): Anthropic's API is at
	// BaseURL, the OpenAI Responses API at BaseURL/v1.
	BaseURL string `json:"base_url"`
	// AllowInsecureHTTP lets BaseURL be plain http. Without it the node refuses anything but https, with no loopback
	// exemption: a loopback host on central is the node's own loopback here.
	AllowInsecureHTTP bool `json:"allow_insecure_http,omitempty"`
}

// DefaultRecordingMaxBytes is the recording bound a node applies when the launch names none (512 MiB).
const DefaultRecordingMaxBytes = 512 << 20

// Redacted returns a copy without secrets (for storage and logs).
func (p LaunchPayload) Redacted() LaunchPayload {
	p.Secrets, p.RunToken = nil, ""
	if p.Repository != nil {
		r := p.Repository.Redacted()
		p.Repository = &r
	}
	return p
}

// Redacted returns a copy without repository keys (for storage and logs).
func (p ReposSyncPayload) Redacted() ReposSyncPayload {
	repos := make([]RepoSource, len(p.Repositories))
	for i, r := range p.Repositories {
		repos[i] = r.Redacted()
	}
	p.Repositories = repos
	return p
}

// StopPayload is the body of run.stop.
type StopPayload struct {
	Mode   string `json:"mode"` // interrupt (polite, then kill after Grace), kill
	Grace  int    `json:"grace_seconds,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// InputPayload is the body of run.input (safe input: delivered only when the program reports idle unless Force).
type InputPayload struct {
	Text  string `json:"text"`
	Force bool   `json:"force,omitempty"`
	// Working also lets safe input be typed while a Claude Code program reports working with no kind: Claude Code
	// queues it until the turn's next boundary (ADR-0110). A node that does not know the field keeps idle gating.
	Working bool `json:"working,omitempty"`
}

var (
	reSpace = regexp.MustCompile(`^spc_[0-9a-z]{26}$`)
	reRun   = regexp.MustCompile(`^run_[0-9a-z]{26}$`)
	reCmd   = regexp.MustCompile(`^cmd_[0-9a-z]{26}$`)
)

// Validate checks a command's identifiers before any side effect.
func (c Command) Validate() error {
	switch {
	case !reCmd.MatchString(c.CommandID):
		return errors.New("invalid command_id")
	case !reSpace.MatchString(c.SpaceID):
		return errors.New("invalid space_id")
	case c.Generation <= 0:
		return errors.New("invalid generation")
	case c.IdempotencyKey == "" || len(c.IdempotencyKey) > 128:
		return errors.New("invalid idempotency_key")
	}
	switch c.Kind {
	case CmdLaunch, CmdStop, CmdInterrupt, CmdInput:
		if !reRun.MatchString(c.RunID) {
			return errors.New("invalid run_id")
		}
	case CmdPrepare, CmdKBAccept, CmdReposSync, CmdMemoryRename, CmdWorktreeRemove, CmdRelocateCheck, CmdRelocateExport, CmdRelocatePrepare, CmdRelocateRelease, CmdInquiryDiscard:
	case CmdDreamDone:
		if !reRun.MatchString(c.RunID) {
			return errors.New("invalid run_id")
		}
	default:
		return fmt.Errorf("unknown command kind %q", c.Kind)
	}
	return nil
}

// MinorTakeover is the first minor version that carries terminal takeovers (SM-UI-004).
const MinorTakeover = 6

// MaxTakeoverInput bounds the keystrokes of one takeover.input message.
const MaxTakeoverInput = 4096

// Takeover is one active terminal takeover of a run on the node.
type Takeover struct {
	TakeoverID string `json:"takeover_id"`
	SpaceID    string `json:"space_id"`
	RunID      string `json:"run_id"`
	Generation int64  `json:"generation"`
}

// TakeoverState is the complete set of active takeovers of the node's runs. Central sends it after the node connects
// and whenever a takeover starts or ends; the node attaches interactively for each one it lacks and detaches from
// each one no longer listed. While a run is taken over the node refuses run.input for it (automated input is paused).
type TakeoverState struct {
	Takeovers []Takeover `json:"takeovers"`
}

// TakeoverInput is part of an operator's typing: bytes for the program, as the browser terminal produced them
// (escape sequences included). They are never journaled or logged.
type TakeoverInput struct {
	TakeoverID string `json:"takeover_id"`
	RunID      string `json:"run_id"`
	Data       []byte `json:"data"`
}

// TakeoverEnded tells central that the node no longer holds a takeover, and why.
type TakeoverEnded struct {
	TakeoverID string `json:"takeover_id"`
	RunID      string `json:"run_id"`
	Reason     string `json:"reason"`
}

// MinorTools is the first minor version that carries agent tool calls.
const MinorTools = 1

// ToolCall is one agent tool call (ADR-0012). Central authenticates RunToken itself; the node only forwards calls whose
// token it issued to that run. ToolCatalog asks for the tools the run may use.
type ToolCall struct {
	CallID   string          `json:"call_id"`
	RunID    string          `json:"run_id"`
	RunToken string          `json:"run_token"`
	Tool     string          `json:"tool"`
	Args     json.RawMessage `json:"args,omitempty"`
}

// ToolCatalog is the reserved tool name that lists a run's tools.
const ToolCatalog = "_catalog"

// ToolAttachmentGet is central's attachment read. Its offset/length arguments read a range (at most
// AttachmentChunkBytes); the node's ToolAttachmentSave uses them to copy a whole attachment into the run's folder.
const ToolAttachmentGet = "spaceman_attachment_get"

// ToolAttachmentSave is served by the node's MCP bridge, not by central: it writes a whole attachment to a file in the
// run's own folder (ADR-0073). The node offers it when the run's catalog has ToolAttachmentGet.
const ToolAttachmentSave = "spaceman_attachment_save"

// AttachmentChunkBytes bounds one ranged attachment read: its base64 must fit one envelope (MaxMessage).
const AttachmentChunkBytes = 1 << 20

// ToolResult answers a ToolCall. Code is an apperr code when OK is false.
type ToolResult struct {
	CallID string          `json:"call_id"`
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
	Code   string          `json:"code,omitempty"`
}

// AgentTool describes one tool in a run's catalog.
type AgentTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
	ReadOnly    bool            `json:"read_only,omitempty"`
	// Upstream marks a tool served by an external MCP server through the gateway (ADR-0023): its result is an MCP
	// CallToolResult that the bridge passes through.
	Upstream bool `json:"upstream,omitempty"`
}

// Negotiate picks the minor version both sides support, or fails.
func Negotiate(nodeMin, nodeMax int) (int, error) {
	lo, hi := max(nodeMin, MinMinor), min(nodeMax, MaxMinor)
	if lo > hi {
		return 0, fmt.Errorf("incompatible protocol: node speaks %d.%d-%d.%d, central %d.%d-%d.%d", Major, nodeMin, Major, nodeMax, Major, MinMinor, Major, MaxMinor)
	}
	return hi, nil
}

// MinorMemory is the first minor version that carries role-memory sync.
const MinorMemory = 2

// MemoryMaxBundle bounds one memory bundle (base64 inside a MaxMessage envelope).
const MemoryMaxBundle = 2 << 20

// MemorySync offers central new history of one role-memory collection (ADR-0025). Parent is the head central last
// acknowledged ("" for none); the bundle holds the commits from Parent to Head.
type MemorySync struct {
	SyncID  string `json:"sync_id"`
	SpaceID string `json:"space_id"`
	Role    string `json:"role"`
	Parent  string `json:"parent,omitempty"`
	Head    string `json:"head"`
	Bundle  []byte `json:"bundle"`
}

// Memory sync results.
const (
	MemoryOK          = "ok"           // central's head is now Head
	MemoryConflict    = "conflict"     // Head does not descend from central's head; kept under refs/conflicts
	MemoryMissingBase = "missing_base" // central lacks Parent: send the full history
	MemoryError       = "error"
)

// MemoryAck answers a MemorySync. Head is central's head after the sync.
type MemoryAck struct {
	SyncID  string `json:"sync_id"`
	SpaceID string `json:"space_id"`
	Role    string `json:"role"`
	Result  string `json:"result"`
	Head    string `json:"head,omitempty"`
	Message string `json:"message,omitempty"`
}

// MemoryStatus is the node's view of its collections (SM-MEM-004).
type MemoryStatus struct {
	Collections []MemoryCollectionStatus `json:"collections"`
}

// MemoryCollectionStatus is one collection as the node sees it.
type MemoryCollectionStatus struct {
	SpaceID        string     `json:"space_id"`
	Role           string     `json:"role"`
	Head           string     `json:"head,omitempty" doc:"The node's shared history"`
	Acked          string     `json:"acked,omitempty" doc:"The head central last acknowledged"`
	Instances      int        `json:"instances"`
	Uncheckpointed int        `json:"uncheckpointed" doc:"Changed files not yet checkpointed, across instances"`
	LocalCommits   int        `json:"local_commits" doc:"Commits not yet acknowledged by central"`
	Pending        bool       `json:"pending" doc:"A sync is due or in flight"`
	LastAckAt      *time.Time `json:"last_ack_at,omitempty"`
	LastCheckpoint *time.Time `json:"last_checkpoint_at,omitempty"`
	Conflicts      int        `json:"conflicts" doc:"Conflicts preserved on the node and not yet reconciled"`
	Retries        int        `json:"retries"`
	LastError      string     `json:"last_error,omitempty"`
	// PreservedFolders are the conflicts/ folders of the most recent conflicts the node preserved, oldest first, one per
	// increment of Conflicts, so central ties each conflict it records to its folder exactly. A node that predates the
	// field sends none.
	PreservedFolders []string `json:"preserved_folders,omitempty"`
}

// KBAcceptPayload asks the node to merge a KB proposal (ADR-0026): Commit must be on Branch (the session's branch); it
// is merged into Target by fast-forward or a clean merge, the validator runs on the result, and Target moves only if it
// still points where it did (compare-and-swap). Nothing is force-updated; a conflict leaves everything as it was.
type KBAcceptPayload struct {
	ProposalID string   `json:"proposal_id"`
	Repo       string   `json:"repo"`
	Branch     string   `json:"branch"`
	Commit     string   `json:"commit"`
	Target     string   `json:"target"`
	Validator  []string `json:"validator,omitempty"`
	Timeout    int      `json:"timeout_seconds,omitempty"`
	Message    string   `json:"message"`
}

// KB acceptance results.
const (
	KBMerged   = "merged"
	KBConflict = "conflict"
	KBFailed   = "failed"
)

// KBResult reports a kb.accept outcome.
type KBResult struct {
	CommandID  string `json:"command_id"`
	ProposalID string `json:"proposal_id"`
	Result     string `json:"result"`
	Merged     string `json:"merged,omitempty"`
	Detail     string `json:"detail,omitempty"`
}

// DreamSpec describes a dream's workspace (ADR-0027): the role memories it consolidates, whose transcripts it may read
// and the evidence budget. Transcripts are read from the space's instances on the node; only what is new since the
// dream configuration's last committed position is offered.
type DreamSpec struct {
	ConfigID        string   `json:"config_id"`
	MemoryRoles     []string `json:"memory_roles"`
	TranscriptRoles []string `json:"transcript_roles"` // "*" for every role
	ExcludeRoles    []string `json:"exclude_roles,omitempty"`
	MaxFiles        int      `json:"max_files"`
	MaxBytes        int64    `json:"max_bytes"`
	// IntervalHours is the configuration's schedule (0: only by hand): the node skips no unread transcript sooner than
	// that plus a day. 0 from a central that does not say.
	IntervalHours int64 `json:"interval_hours,omitempty"`
}

// Usage sources.
const (
	UsageClaudeTranscript = "claude-transcript" // Claude Code's native session transcript (verified, spike S-7)
	UsageUnavailable      = "unavailable"       // the harness keeps no usage SpaceMan can read
	// UsageHarborPilot is usage central read back from the Harbor Pilot gateway for a gateway run (ADR-0060 decision 7):
	// gateway-observed, never reported by a node, and only where the harness reported none.
	UsageHarborPilot = "harbor-pilot"
)

// ModelUsage is one model's token counts. A nil count is unknown, never zero.
type ModelUsage struct {
	Model      string `json:"model"`
	Input      *int64 `json:"input_tokens,omitempty"`
	Output     *int64 `json:"output_tokens,omitempty"`
	CacheWrite *int64 `json:"cache_write_tokens,omitempty"`
	CacheRead  *int64 `json:"cache_read_tokens,omitempty"`
	Requests   int64  `json:"requests"`
}

// CostEstimate is a cost someone else estimated, with what it assumes.
type CostEstimate struct {
	USD           float64 `json:"usd"`
	Source        string  `json:"source"`
	Assumptions   string  `json:"assumptions"`
	UnknownModels bool    `json:"unknown_models,omitempty" doc:"Some usage had no known price"`
}

// TranscriptRef locates a run's native transcript on the node.
type TranscriptRef struct {
	Path  string `json:"path"` // relative to the space's instances folder
	Bytes int64  `json:"bytes"`
}

// UsageReport is a run's usage as far as its harness records it (SM-REC-005).
type UsageReport struct {
	RunID      string         `json:"run_id"`
	Source     string         `json:"source"`
	Models     []ModelUsage   `json:"models"`
	Estimate   *CostEstimate  `json:"estimate,omitempty"`
	Transcript *TranscriptRef `json:"transcript,omitempty"`
	Final      bool           `json:"final" doc:"The run ended; nothing more will be added"`
	Note       string         `json:"note,omitempty"`
	// Windows (minor ≥ 13) are the rate-limit windows of the run's account as the status line last showed them; central
	// validates them again and keeps the newest observation per account and kind. Empty below minor 13 (ForMinor).
	Windows []UsageWindow `json:"windows,omitempty"`
}

// Rate-limit window kinds a usage report may carry (a subset of the limit kinds).
const (
	WindowFiveHour = LimitFiveHour
	WindowSevenDay = LimitSevenDay
)

// UsageWindow is one rate-limit window of the run's account: how much of it was used (percent) when it was observed,
// and when it resets. Typed numbers only.
type UsageWindow struct {
	Kind       string     `json:"kind" enum:"five_hour,seven_day"`
	UsedPct    float64    `json:"used_pct"`
	ResetsAt   *time.Time `json:"resets_at,omitempty"`
	ObservedAt time.Time  `json:"observed_at"`
}

// ForMinor returns the report as a session negotiated at minor may carry it: below MinorAccountUsage it has no windows.
// The receiver is never changed.
func (r UsageReport) ForMinor(minor int) UsageReport {
	if minor < MinorAccountUsage {
		r.Windows = nil
	}
	return r
}

// TranscriptMax bounds a stored transcript; TranscriptChunkMax one chunk.
const (
	TranscriptMax      = 64 << 20
	TranscriptChunkMax = 1 << 20
)

// TranscriptChunk carries part of an ended run's native transcript. Offset is where Data starts; the last chunk has
// Final set and the SHA-256 of the whole file.
type TranscriptChunk struct {
	RunID     string `json:"run_id"`
	Offset    int64  `json:"offset"`
	Data      []byte `json:"data"`
	Final     bool   `json:"final"`
	Size      int64  `json:"size"`
	SHA256    string `json:"sha256,omitempty"`
	Truncated bool   `json:"truncated,omitempty" doc:"The transcript was larger than TranscriptMax; only its start is stored"`
}

// TranscriptAck tells the node how much central has stored (Next is the offset to send next; Done when complete).
type TranscriptAck struct {
	RunID string `json:"run_id"`
	Next  int64  `json:"next"`
	Done  bool   `json:"done"`
	Error string `json:"error,omitempty"`
}

// StatusKindAuth is the status kind of a program that is blocked on signing in: Claude Code reports blocked with it after
// an API call answered 401 (ADR-0128).
const StatusKindAuth = "auth"

// StatusKindBackground is the status kind the node gives a run whose program reports working although its turn has
// finished and it waits at its prompt for background tasks it started (runner.Classify, ADR-0100). Such a run takes
// idle-gated notices; for everything else it is working. Any node may send it: an older central stores it like any kind.
const StatusKindBackground = "background"

// StatusKindHooks is the status kind of a Claude Code run in the middle of a turn whose program reports no status itself:
// the node knows it from the run's hooks (ADR-0133). Nothing is typed into such a turn. An older central treats it like any
// kind it doesn't know: it types nothing.
const StatusKindHooks = "hooks"
