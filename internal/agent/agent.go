// Package agent is the node daemon `spaceman-agent` (SM-ARCH-002, SM-NODE-*): an authenticated outbound connection to
// central, a durable local execution journal, run supervision through the runner (herdr-core), harness
// materialization, and enforcement of execution authority.
//
// The agent is not a controller: it starts nothing on its own. It executes central's commands, reports what it
// observes, and — when central is gone — stops starting work at once and stops running work once the lease plus the
// disconnect grace has passed. A per-space lease-guard terminal enforces the same bound if the daemon itself dies
// (ADR-0017).
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/aurimasniekis/go-spaceman/internal/buildinfo"
	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/harness"
	"github.com/aurimasniekis/go-spaceman/internal/harness/dist"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/recording"
	"github.com/aurimasniekis/go-spaceman/internal/runner"
	"github.com/aurimasniekis/go-spaceman/internal/wsalive"
)

// Options configure the agent.
type Options struct {
	DataDir    string
	CentralURL string
	Credential string
	HTTPClient *http.Client
	// Runner supervises programs (herdr-core in production).
	Runner runner.Runner
	// RunnerInfo describes the runner for the capability inventory. A runner.Versioned runner's current version replaces
	// its Version.
	RunnerInfo proto.RunnerInfo
	// Harnesses maps harness kind to its binary path.
	HarnessBinaries map[string]string
	// AgentBinary is the spaceman-agent executable used for the launcher shim, lease guard and MCP bridge.
	AgentBinary string
	// Helper, when set, names that executable instead, anew for every launch and every new lease guard: with an external
	// runner host it is the root-owned helper entry of this binary (ADR-0127). Its error refuses the launch.
	Helper func() (string, error)
	// BridgeSocket is the local socket the MCP bridge connects to.
	BridgeSocket string
	Capacity     int
	ReconnectMax time.Duration
	// CentralSilenceLimit is how long a connection that brings nothing from central is kept (watchCentral); 0 is the
	// default, one minute.
	CentralSilenceLimit time.Duration
	Clock               clock.Clock
	Log                 *slog.Logger
	// Wrap overrides how a harness launch becomes a runner argv (tests); nil uses the launcher shim.
	Wrap func(runDir string, l harness.Launch) []string
	// RecordingCreate creates recording segment files; nil uses the filesystem (fault tests inject a full disk).
	RecordingCreate func(path string) (recording.File, error)
	// RecordingRetryAfter is the first wait before a recording whose disk failed is tried again; 0 is
	// recording.DefaultRetryAfter (fault tests shorten it).
	RecordingRetryAfter time.Duration
	// MemoryStatusInterval is the shortest time between two role-memory status reports; 0 is 30 s (end-to-end tests
	// shorten it).
	MemoryStatusInterval time.Duration
	// EnvPassthrough names environment variables copied from the agent's own environment into harness processes
	// (harness.env_passthrough; validated by the configuration). The agent's own values win over them.
	EnvPassthrough []string
	// Claude configures node-managed Claude Code (ADR-0077); the zero value keeps runs on HarnessBinaries.
	Claude ClaudeOptions
	// JournalRetention is how long the journal keeps an ended run (prune.go); 0 and anything below the Claude Code pin window
	// (30 days) mean that window.
	JournalRetention time.Duration
	// DefaultCols and DefaultRows are the size the runner starts programs at (runner.terminal_size); a takeover open
	// when a run's held size is cleared is resized back to it (ADR-0075). 0: left as it is.
	DefaultCols, DefaultRows int
	// NoMemoryFastForward turns ADR-0094's fast-forward of idle memory checkouts off (memory.fast_forward: false); run
	// start then refreshes a checkout as before.
	NoMemoryFastForward bool
	// DiskUsage configures the disk usage measurement (ADR-0121, diskusage.go); nil leaves it out entirely (no scan, no
	// report), which is what tests that do not exercise it get.
	DiskUsage *DiskUsageOptions
	// DreamUnreadRetention is how long a transcript no dream has read stays evidence; older ones are skipped and hold no
	// instance folder. 0 keeps them for as long as the journal keeps their runs.
	DreamUnreadRetention time.Duration
	// InstancePrune configures the deletion of ended instances' folders (ADR-0126, instanceprune.go); nil or a zero
	// retention deletes nothing.
	InstancePrune *InstancePruneOptions
}

// Agent is a running node agent.
type Agent struct {
	// kbAfterMerge runs between the fast-forward of a KB acceptance and its final check (tests only).
	kbAfterMerge func()
	o            Options
	wtStatus     wtStatusCache // worktree status counts reused by repository reports (repostatus.go)
	j            *Journal
	log          *slog.Logger
	// fetchChunk reads one range of an attachment from central for a save (forwardTool; tests replace it).
	fetchChunk func(context.Context, bridgeRequest) bridgeResponse
	// stagePart sends one part of an upload to central and recordUpload forwards the upload's tool call (sendStagePart
	// and forwardTool; tests replace them).
	stagePart    func(context.Context, proto.AttachmentStage) proto.AttachmentStageAck
	recordUpload func(context.Context, bridgeRequest) bridgeResponse
	// askInquiry asks central about an inquiry run (sendInquiryCall; tests replace it). inquiryReads are the read tools at
	// work, and inquiryReplies the calls waiting for an answer, guarded by mu.
	askInquiry     func(context.Context, proto.InquiryCall) proto.InquiryReply
	inquiryReads   chan struct{}
	inquiryReplies map[string]chan proto.InquiryReply

	mu        sync.Mutex
	loginMu   sync.Mutex // shared harness logins (login.go)
	conn      *websocket.Conn
	connected bool
	leases    map[string]leaseRow
	heartbeat time.Duration
	// recorders are the live recordings by run ID. recordersStopped is set at shutdown (stopRecorders): no recorder
	// starts after it, so a launch still finishing during drain leaves none running past Run.
	recorders        map[string]*recorder
	recordersStopped bool
	recWG            sync.WaitGroup // every recorder goroutine, so stopRecorders can wait for the flushes it asked for
	// welcomed is set at central's first welcome, bridgeSince when the bridge socket started to listen (starting).
	welcomed    bool
	bridgeSince time.Time
	// lostAt is when central was last lost (zero while connected).
	lostAt time.Time
	wake   chan struct{}
	// caps caches the capability inventory (harness detection runs binaries; never between dial and hello), capsAt is
	// when it was taken and capsGen counts the takes (capsLoop re-reports what a connection's hello missed).
	// capsStarts numbers the detections as they start and capsTaken is the number of the one cached, so a slower
	// detection that started earlier never replaces a newer one.
	caps       proto.Capabilities
	capsAt     time.Time
	capsGen    uint64
	capsStarts uint64
	capsTaken  uint64
	// unmatched is set while the latest look at the runner found a live program that holds back the prune, and capsKick
	// then asks capsLoop to report that (noteUnmatched); one is buffered.
	unmatched atomic.Bool
	capsKick  chan struct{}
	// capsSent is the newest generation sent to central (a hello counts), so an older one is never sent after it;
	// capsSendMu makes reportCapabilities' check and send one step.
	capsSent   uint64
	capsSendMu sync.Mutex
	// connSeq counts the connections to central, ackedOn is the one each run's latest recording answer came on (mu).
	connSeq uint64
	ackedOn map[string]uint64
	// acked is central's highest stored recording sequence per run; unshipped marks runs needing catch-up.
	acked     map[string]uint64
	unshipped map[string]bool
	// restored marks runs whose acked value was read from their run directory after a restart (restoreAck) and not yet
	// compared with the local recording by a catch-up.
	restored map[string]bool
	// ackFileMu serialises writing a run's acknowledgement file with removing the run directory (prune).
	ackFileMu sync.Mutex
	// seqKnown marks runs whose recording sequence at central this process knows: it launched the run with an empty
	// recording, or central acknowledged a recording message of it. Until then the run's recorder numbers nothing
	// (seqGate): a process that ran before may have shipped records its failing disk never stored (ADR-0097).
	// seqFloor is, for a run whose first acknowledgement in this process was below its restored one, that restored
	// value: new records are still numbered above it. lowers counts such lowerings per run, so a catch-up that began
	// from the restored value starts again from the lowered one (catchUpRun).
	seqKnown map[string]bool
	seqFloor map[string]uint64
	lowers   map[string]uint64
	// recordingGone marks runs central said it will never store a recording of (recording.ack with gone, ADR-0114):
	// nothing of them is shipped or probed any more, and their local recording is not pending for the prune. Memory
	// only, and only for the connection (withdrawRefusalsLocked): the run's next probe gets the same answer.
	recordingGone map[string]bool
	// recordingRefused are those of them central refused (no row for the run here): their final state needs no
	// reconcile to be acknowledged (pruneRuns). Kept as long as recordingGone.
	recordingRefused map[string]bool
	// goneUnlogged counts the runs marked in recordingGone that no summary line has told of yet; goneSummary is the
	// timer of that line (countGoneRecording).
	goneUnlogged int
	goneSummary  *time.Timer
	// Recording shipping (record.go). sentSeq is the last sequence a send of each run went out for (above acked: on
	// its way, or lost with a connection). held are records a live shipment kept back while it waited for a catch-up.
	// catching is set while the catch-up pass runs, on catchUpConn with catchUpCtx (the newest connection's);
	// catchUpAgain asks it for another sweep; caughtUp are the runs it has caught up. connCtx is the current
	// connection's context.
	sentSeq map[string]uint64
	// closeNumbered are the runs whose close record this process numbered (and so sent or will send): a later recorder
	// for the run must not end it again, whatever the local disk kept (record.go). It is in memory only and does not
	// survive an agent restart; closing that case needs central to report its last record.
	closeNumbered  map[string]bool
	held           map[string]*heldRecords
	catching       bool
	catchUpSkipped bool // a sweep skipped a run central did not answer for (catchUpRun)
	catchUpAgain   bool
	catchUpWake    chan struct{} // wakes the pass's backoff sleep (wakeCatchUpLocked); created on first use
	catchUpGen     uint64        // counts requests: a sweep marks runs caught up only for the request it serves
	catchUpConn    *websocket.Conn
	catchUpCtx     context.Context
	caughtUp       map[string]bool
	// finalSent and finalAcked are, per ended run, the journal update time of the final state this process sent to central
	// and the one central acknowledged (prune.go); memory only.
	finalSent, finalAcked map[string]int64
	// followSnap is, per run, the journal update time of the final state in this connection's follow-up snapshot
	// (helloRuns): the follow-up reports it, so the connection's reconcile does not report it inline (finalAck).
	followSnap map[string]int64
	connCtx    context.Context
	// usageResend is the one timer that resends unacknowledged final usage reports while connected (usagefinal.go),
	// guarded by usageResendMu.
	usageResendMu sync.Mutex
	usageResend   *time.Timer
	// minor is the negotiated protocol minor version of the current connection.
	minor int
	// toolCalls are the agent tool calls waiting for central's result, by call ID.
	toolCalls map[string]chan proto.ToolResult
	// stageAcks are the upload parts waiting for central's answer, by stage ID (one part per stage at a time).
	stageAcks map[string]chan proto.AttachmentStageAck
	// mem keeps role memory (ADR-0025).
	mem *memManager
	// bg tracks background work (memory checkpoints, usage, transcript uploads, KB acceptance, dream commits) that Run
	// waits for when it stops; stopping refuses new work.
	bgMu     sync.Mutex
	bg       sync.WaitGroup
	stopping bool
	// renameMu serializes the moves and acknowledgements of role renames (rolerename.go, ADR-0093).
	renameMu sync.Mutex
	// discarding holds the inquiry.discard commands at work, so that a re-send does not start a second one.
	discarding sync.Map
	// reloc tracks relocation steps and transfers (ADR-0037).
	reloc relocState
	// dialogList stands in for the journal's list of live runs in dialogRestore (tests).
	dialogList func(context.Context, bool) ([]runRow, error)
	// guardEnds are the lease guard ends already logged (noteGuardEnd), guarded by mu.
	guardEnds map[string]bool
	// guardLocks serialize each space's lease guard between launches and retirement (ADR-0043), by space ID.
	guardLocks map[string]*sync.Mutex
	// repoLocks serialize each space's repository syncs and clones (ADR-0044), by space ID.
	repoLocks map[string]*sync.Mutex
	// holders name what holds a space lock (setHolder), for the launch wait log, by lock key; guarded by mu.
	holders map[string]string
	// cloning counts the clones in progress by repository folder (markCloning), guarded by mu.
	cloning map[string]int
	// takeovers are the runs whose terminal an operator has taken over (SM-UI-004), by run ID.
	takeovers map[string]*takeover
	// dlg is the terminal dialog watch (ADR-0102).
	dlg dialogs
	// sizeWant is central's set of run terminal sizes and holds the attaches that keep them (ADR-0075), by run ID;
	// holdsStopped is set at shutdown.
	sizeWant     map[string]proto.TerminalSize
	holds        map[string]*sizeHold
	holdsStopped bool
	// runLocks serialize a run's launch (its last check and start) with its stop, by run ID (runLock).
	runLocks map[string]*refMutex
	// removing holds the real paths of the worktrees a removal has claimed (claimWorktree), guarded by mu.
	removing map[string]bool
	// rmRemotes is the remote check removals of one repository share (removalRemoteFor), guarded by mu; rmStamp
	// orders the starts of its calls.
	rmRemotes map[string]*removalRemote
	rmStamp   atomic.Uint64
	// launching counts the launches in flight by run ID, from before the run is journaled until its process is started and
	// observed. The runner reconcile leaves those runs alone (reconcileRunner).
	launching map[string]int
	// orphans are the stopped programs of runs the journal does not know, until central's reconcile lists the run, and
	// desired is that list for the current connection, both by run ID (orphans.go), guarded by mu.
	orphans map[string]runner.Process
	desired map[string]proto.DesiredRun
	// endPending holds runs whose row was ended while their adopted program was still live: the monitor's finished
	// event for the program runs their end-of-run work (observe), as the row's end already passed.
	endPending sync.Map
	// preStart holds runs that are starting while their launch here still waits before the start (a managed Claude Code
	// version), so no program exists yet and stop can end them at once. Changed under the run's lock, or after the
	// launch gave up.
	preStart sync.Map
	// claudeStage, when set, runs at a managed Claude Code launch's stages ("acquired": the version is held;
	// "recorded": the journal holds it and the hold is still taken; "released": the hold is released). Tests race GC
	// and stops there.
	claudeStage func(stage string, res dist.Resolution)
	// beforeStartingWrite, when set, runs in a managed launch between the abandoned check and the starting write (tests).
	beforeStartingWrite func()
	// beforeFailWrite and beforeAdoptObserve, when set, run in a launch between its abandoned check and the lock
	// that guards the write (a failure) or the observe (an adoption) (tests).
	beforeFailWrite, beforeAdoptObserve func()
	// atStep, when set (tests), runs at a launch's steps before its program is started, so a test can stop it there.
	atStep func(step string)
	// beforeEnsureGuard runs in a launch before it takes the guard lock; onRunEndHooks runs at the start of runEndHooks.
	// Test hooks.
	beforeEnsureGuard func()
	// beforeLastCheck runs once everything for a launch is written, before its last checks and the start.
	beforeLastCheck func()
	// afterRecordWorkdir runs in a launch after it recorded its work folder and released the worktree lock.
	afterRecordWorkdir func(work string)
	onRunEndHooks      func(runID string)
	// beforeLimitPass runs at the start of each limit scan pass, under the scan lock (tests).
	beforeLimitPass func(runID string, final, send bool)
	// beforeRecordAttach, when set, runs before each of a recorder's attachments (tests).
	beforeRecordAttach func(runID string)
	// claudePins are the exact Claude Code versions profiles pinned on the launches this process started, with when it
	// last started one (claudePinned).
	claudePins map[string]time.Time
	// limitMu serializes transcript limit scans, limitSend a limit's journal write and report with every other run
	// report; limitTimers are the pending (debounced) scans and limitFiles the
	// transcript each run was last scanned in (a replaced file is scanned from the start), by run ID.
	limitMu   sync.Mutex
	endWait   endWaitBudget // the runner monitor's wait for run-end limit scans
	limitSend sync.Mutex
	// heldReports are the runs whose report came between the hello and the welcome (guarded by mu): the minor is not
	// negotiated yet, so the report would go out stripped of what the central's minor decides. They are re-sent after the welcome.
	heldReports map[string]struct{}
	// preConn is set (under mu) from before the hello snapshot (helloRuns) until the connection is set: a report in that
	// window cannot go out (no connection) and is not in the snapshot, so it is held like one between the hello and the
	// welcome (sendReport). a.conn is not set earlier: another sender would then write before the hello.
	// Lock order: limitSend, then mu (sendReport); session takes only mu here and never limitSend, so no cycle.
	preConn bool
	// helloStage, when set, runs after the hello snapshot and before the connection is set. Tests race a report there.
	helloStage func()
	// handling, when set (tests only), runs before each message from central is handled.
	handling func(envType string)
	// reportStage, when set, runs after sendReport has decided to send and on which connection, before it sends. Tests
	// let a connection be set up there.
	reportStage func()
	// snapshotReconciled, when set, runs after the monitor has handled a runner "snapshot" event. Tests wait on it so a late
	// reconcile cannot send a report into a later step.
	snapshotReconciled func()
	// eventHandled, when set, runs after the monitor has handled any runner event; it must not block the monitor. It is atomic
	// because tests set it while the monitor already runs. Tests wait on it to know an event's observe has finished.
	eventHandled atomic.Pointer[func(runner.Event)]
	limitTimers  map[string]*time.Timer
	limitFiles   map[string]os.FileInfo
	// statusSnaps are the latest status-line snapshots and failureClasses the latest non-limit StopFailure class of
	// each run, by run ID (hooks.go); both are dropped when the run ends.
	statusSnaps    map[string]StatusObservation
	failureClasses map[string]string
	stopScans      map[string]time.Time
	// turnTimers look again at runs whose status comes from their turn hooks (turnstatus.go).
	turnTimers map[string]*time.Timer
	// managedSettings are the paths that must not exist when an inquiry run starts (inquiry.go); tests replace them.
	managedSettings []string
	// pinSources fetches the repositories an inquiry run may read and pins their commits, before its program starts. An error
	// ends the run with proto.InquiryNoSource. It is pinInquirySources; tests replace it.
	pinSources func(ctx context.Context, runID, token string) error
	// disk is the disk usage measurement (diskusage.go).
	disk diskState
	// pruneAsks are the instance.prune_check messages waiting for central's verdict, by check ID (instanceprune.go),
	// guarded by mu. beforeStage, when set (tests), runs before an instance's folder is checked and set aside.
	pruneAsks map[string]chan proto.InstancePruneVerdict
	// pruneFirst is the space the last pass over the instance folders started with; only a pass uses it.
	pruneFirst string
	// pruneKick asks the prune loop to look at the scratch folders before its next pass; one is buffered.
	pruneKick   chan struct{}
	beforeStage func(instanceID string)
	// dreamHeld are the instance folders that hold only transcripts a dream has not read, as the prune last left them; only
	// its pass uses it. reduceMoved, when set (tests), runs after a reduction moved its nth entry.
	dreamHeld map[string]dreamHold
	// dreamLimitSince is when the age limit of unread transcripts was first applied, in microseconds; 0 while there is no
	// limit, or it is not known (noteDreamLimit).
	dreamLimitSince atomic.Int64
	// dreamLimitSeen is when the journal last noted that the agent runs with that limit (noteDreamLimit).
	dreamLimitSeen atomic.Int64
	// dreamWaits are the folders a pass found held only by a dream and left whole because the reductions' share was used
	// up; only the prune's pass uses it.
	dreamWaits map[string]dreamHold
	// scratchFirst is the space the last pass over the scratch folders started with; only a pass uses it.
	scratchFirst string
	reduceMoved  func(n int)
}

// agentMaxMinor is the newest protocol minor this agent implements, advertised in the hello. It is a literal on purpose:
// advertising proto.MaxMinor would claim every minor central adds later, before this agent speaks it (ADR-0093). Raise it
// together with the code that handles the new minor. 16 is proto.MinorWorktreeRemove (space.worktree.remove, handled in
// worktree_cmd.go); below it central refuses every worktree removal for this node. 17 is proto.MinorAttachmentUpload
// (attachment.stage parts of spaceman_attachment_upload, upload.go). 18 is proto.MinorUsageAck (final usage reports
// journaled and sent again until usage.ack, usagefinal.go). 19 is proto.MinorRecordingGone (a recording.ack with gone
// ends the run's shipping, recordingGoneLocked in record.go). 20 is proto.MinorDiskUsage (disk.usage reports of the
// node's disk usage scan, diskusage.go). 21 is proto.MinorInstancePrune (the node asks central before it deletes an ended
// instance's folder, instanceprune.go). 22 is proto.MinorInquiry (the locked launch of inquiry runs and their settings
// check, inquiry.go). 23 is proto.MinorScratchPrune (the node asks central before it removes the scratch folders of ended
// runs, scratchprune.go).
const agentMaxMinor = 23

// helloMaxMinor is the minor the hello advertises; a variable only so a test can tell it apart from proto.MaxMinor.
var helloMaxMinor = agentMaxMinor

// track runs f as background work Run waits for at shutdown. After shutdown began it does nothing.
func (a *Agent) track(f func()) {
	a.bgMu.Lock()
	if a.stopping {
		a.bgMu.Unlock()
		return
	}
	a.bg.Add(1)
	a.bgMu.Unlock()
	defer a.bg.Done()
	f()
}

// draining reports that the agent stops: it takes no new background work and waits for what is running.
func (a *Agent) draining() bool {
	a.bgMu.Lock()
	defer a.bgMu.Unlock()
	return a.stopping
}

// goTrack is track on its own goroutine. It reports whether f was started: false once the agent is draining.
func (a *Agent) goTrack(f func()) bool {
	a.bgMu.Lock()
	if a.stopping {
		a.bgMu.Unlock()
		return false
	}
	a.bg.Add(1)
	a.bgMu.Unlock()
	go func() {
		defer a.bg.Done()
		f()
	}()
	return true
}

// drain stops new background work and waits (bounded) for what is running.
func (a *Agent) drain(limit time.Duration) {
	a.bgMu.Lock()
	a.stopping = true
	a.bgMu.Unlock()
	done := make(chan struct{})
	go func() { a.bg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(limit):
		a.log.Warn("background work still running at shutdown")
	}
}

// New prepares an agent; Run starts it.
func New(j *Journal, o Options) *Agent {
	if o.Clock == nil {
		o.Clock = clock.System{}
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.ReconnectMax <= 0 {
		o.ReconnectMax = 30 * time.Second
	}
	if o.CentralSilenceLimit <= 0 {
		o.CentralSilenceLimit = centralSilenceLimit
	}
	if o.HTTPClient == nil {
		o.HTTPClient = http.DefaultClient
	}
	a := &Agent{o: o, j: j, log: obs.Component(o.Log, "agent"), leases: map[string]leaseRow{}, heartbeat: 10 * time.Second,
		recorders: map[string]*recorder{}, wake: make(chan struct{}, 1), guardLocks: map[string]*sync.Mutex{}, guardEnds: map[string]bool{}, runLocks: map[string]*refMutex{}, removing: map[string]bool{}, launching: map[string]int{}, takeovers: map[string]*takeover{},
		managedSettings: managedSettingsPaths(),
		inquiryReads:    make(chan struct{}, maxInquiryReads), pruneKick: make(chan struct{}, 1), capsKick: make(chan struct{}, 1)}
	a.mem, a.pinSources = newMemManager(a), a.pinInquirySources
	return a
}

func (a *Agent) now() time.Time { return a.o.Clock.Now().UTC() }

// Paths.
func (a *Agent) spaceDir(workdir string) string { return filepath.Join(a.o.DataDir, "spaces", workdir) }
func (a *Agent) runDir(runID string) string     { return filepath.Join(a.o.DataDir, "runs", runID) }
func (a *Agent) leaseFile(spaceID string) string {
	return filepath.Join(a.o.DataDir, "leases", spaceID+".json")
}

// GuardName and RunName are the herdr-core terminal names (unique among live terminals; the launch idempotency key).
func GuardName(spaceID string) string { return "g-" + strings.TrimPrefix(spaceID, "spc_") }
func RunName(runID string) string     { return "r-" + strings.TrimPrefix(runID, "run_") }

// Run connects to central and serves until ctx ends. It first reconciles the journal with the runner, so a restarted
// agent adopts its programs instead of starting duplicates (SM-NODE-009).
func (a *Agent) Run(ctx context.Context) error {
	a.mem.base = context.WithoutCancel(ctx)
	defer a.shutdown(30 * time.Second)
	for _, d := range []string{"spaces", "runs", "leases"} {
		if err := os.MkdirAll(filepath.Join(a.o.DataDir, d), 0o700); err != nil {
			return err
		}
	}
	if err := a.loadLeases(ctx); err != nil {
		return err
	}
	a.noteDreamLimit(ctx)
	if err := a.reconcileRunner(ctx); err != nil {
		a.log.Warn("initial runner reconcile", obs.Err(err))
	}
	// Before central is connected: a program that outlived the agent may wait at a dialog (ADR-0102).
	a.dialogRestore(ctx)
	a.sweepKBChecks(ctx)
	// Files of relocation steps that a stop interrupted: no step runs yet, and one that is sent again starts over.
	if err := os.RemoveAll(filepath.Join(a.o.DataDir, "relocations")); err != nil {
		a.log.Warn("remove files of interrupted relocation steps", obs.Err(err))
	}
	// Role renames the journal holds open (deferred, failed, or interrupted by a stop) are tried again now that the
	// journal knows which runs are still alive (ADR-0093).
	a.goTrack(func() { a.retryRoleRenames(context.WithoutCancel(ctx), "") })
	a.goTrack(func() {
		a.sweepInquirySources(context.WithoutCancel(ctx))
		a.sweepInquiries(context.WithoutCancel(ctx))
	})
	// Managed Claude Code: after the reconcile, so the journal's live and adoptable runs keep their versions.
	var claudeWG sync.WaitGroup
	defer claudeWG.Wait()
	a.startClaude(ctx, &claudeWG)
	// Run returns after the monitor does (bounded): it reacts to runner events with the agent's state, and a Run that
	// had returned must not leave it still reading what the caller restores or tears down next.
	monitorDone := make(chan struct{})
	defer func() {
		select {
		case <-monitorDone:
		case <-time.After(10 * time.Second):
			a.log.Warn("the runner monitor did not stop")
		}
	}()
	go func() { defer close(monitorDone); a.monitor(ctx) }()
	go a.enforce(ctx)
	a.goTrack(func() { a.capsLoop(ctx) })
	a.goTrack(func() { a.diskLoop(ctx) })
	go a.pruneLoop(ctx)
	a.goTrack(func() { a.instancePruneLoop(ctx) })
	go func() {
		if err := a.ServeBridge(ctx); err != nil {
			a.log.Warn("mcp bridge socket", obs.Err(err))
		}
	}()
	// The first retry waits a second, or less when ReconnectMax is shorter: the cap applies to every attempt.
	first := min(time.Second, a.o.ReconnectMax)
	backoff := first
	for {
		start := a.now()
		err := a.session(ctx)
		if ctx.Err() != nil {
			return nil //nolint:nilerr // shutdown: the session error is the cancellation itself
		}
		a.log.Warn("central connection lost", obs.Err(err))
		if a.now().Sub(start) > time.Minute {
			backoff = first
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, a.o.ReconnectMax)
	}
}

// shutdown is Run's stop sequence: holds, takeovers and recordings end first, then background work drains (bounded
// by limit). Recorders outlive the commands that start them, not the agent: a stopped agent must not keep a second
// recorder attached when the next one adopts the run, so none starts once they stopped, not even from a launch that
// finishes during the drain.
func (a *Agent) shutdown(limit time.Duration) {
	a.stopDiskTimer()
	a.stopHolds()
	a.stopTakeovers()
	a.stopRecorders()
	a.drain(limit)
}

// stopRecorders ends every live recording (each flushes and closes its writer) and refuses new ones. It waits, bounded,
// for the flushes: a recorder writing its last records into the data directory after this returns raced the removal
// of that directory (a TempDir cleanup failed with "directory not empty").
func (a *Agent) stopRecorders() {
	a.mu.Lock()
	a.recordersStopped = true
	for _, r := range a.recorders {
		r.cancel()
	}
	a.mu.Unlock()
	done := make(chan struct{})
	go func() { a.recWG.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		a.log.Warn("recorders still flushing at shutdown")
	}
}

func (a *Agent) loadLeases(ctx context.Context) error {
	ls, err := a.j.leases(ctx)
	if err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, l := range ls {
		a.leases[l.SpaceID] = l
	}
	return nil
}

func wsURL(central string) (string, error) {
	u, err := url.Parse(central)
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	default:
		return "", fmt.Errorf("central url must be http(s), got %q", u.Scheme)
	}
	u.Path = strings.TrimSuffix(u.Path, "/") + proto.ConnectPath
	return u.String(), nil
}

// capabilities is the node inventory sent in hello (SM-NODE-002).
func (a *Agent) capabilities(ctx context.Context) proto.Capabilities {
	info := a.o.RunnerInfo
	if v, ok := a.o.Runner.(runner.Versioned); ok {
		info.Version = v.Version()
	}
	if p, ok := a.o.Runner.(runner.Placed); ok && info.Error == "" {
		info.Error = p.Problem(ctx)
	}
	c := proto.Capabilities{OS: runtime.GOOS, Arch: runtime.GOARCH, Runner: info, Features: []string{"lease-guard", "launch-shim", "recording.zstd"}}
	for _, kind := range []string{harness.KindClaude, harness.KindCodex} {
		if kind == harness.KindClaude && a.managedClaude() {
			c.Harnesses = append(c.Harnesses, a.claudeInfo(ctx))
			continue
		}
		h, _ := harness.Get(kind)
		bin := a.o.HarnessBinaries[kind]
		if bin == "" {
			c.Harnesses = append(c.Harnesses, proto.HarnessInfo{Kind: kind, Error: "not configured", Capabilities: []string{}})
			continue
		}
		c.Harnesses = append(c.Harnesses, h.Detect(ctx, bin))
	}
	if a.unmatched.Load() {
		c.Warnings = []string{unmatchedWarning}
	}
	return c
}

// session runs one connection.
func (a *Agent) session(ctx context.Context) error {
	u, err := wsURL(a.o.CentralURL)
	if err != nil {
		return err
	}
	a.mu.Lock()
	stale := a.capsAt.IsZero() || a.now().Sub(a.capsAt) > 5*time.Minute
	a.mu.Unlock()
	if stale {
		a.takeCapabilities(ctx)
	}
	dctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	alive := &wsalive.Activity{}
	conn, resp, err := websocket.Dial(dctx, u, &websocket.DialOptions{HTTPClient: a.o.HTTPClient, Subprotocols: []string{proto.Subprotocol},
		HTTPHeader:     http.Header{"Authorization": {"Bearer " + a.o.Credential}},
		OnPongReceived: func(context.Context, []byte) { alive.Heard() }})
	cancel()
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		return err
	}
	conn.SetReadLimit(proto.MaxMessage)
	defer func() { _ = conn.CloseNow() }()
	// Watched from the start: a welcome that never arrives ends the connection too.
	watchCtx, watchCancel := context.WithCancel(ctx)
	defer watchCancel()
	go a.watchCentral(watchCtx, conn, alive)
	a.mu.Lock()
	a.preConn = true
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.preConn = false
		a.mu.Unlock()
	}()
	runs, follow, err := a.helloRuns(ctx)
	if err != nil {
		return err
	}
	hello := proto.Hello{AgentVersion: buildinfo.Get().Version, MinMinor: proto.MinMinor, MaxMinor: helloMaxMinor,
		Capacity: a.o.Capacity, Runs: []proto.RunReport{}, Leases: a.leaseStates(), LastLeases: a.lastLeases(ctx)}
	a.mu.Lock()
	hello.Capabilities = a.caps
	helloCaps := a.capsGen
	a.capsSent = max(a.capsSent, helloCaps)
	a.mu.Unlock()
	for _, r := range runs {
		// The hello carries no hook data (failure class, status-line reset): the minor is not negotiated yet, and a central
		// below 13 would store a filled reset as the transcript's. reportAllHookData sends it after a minor-13 welcome.
		hello.Runs = append(hello.Runs, a.withDialog(r).report(a.now()))
	}
	if a.helloStage != nil {
		a.helloStage()
	}
	a.mu.Lock()
	a.conn, a.preConn = conn, false
	a.connSeq++
	a.withdrawRefusalsLocked()
	a.mu.Unlock()
	if err := a.send(ctx, proto.TypeHello, hello); err != nil {
		return err
	}
	a.noteSent(runs)
	defer func() {
		a.mu.Lock()
		a.conn, a.connected, a.lostAt, a.heldReports, a.desired = nil, false, a.now(), nil, nil
		a.mu.Unlock()
		a.stopUsageResend()
		a.poke()
	}()
	hbCtx, hbCancel := context.WithCancel(ctx)
	defer hbCancel()
	for {
		typ, data, err := alive.ReadMessage(ctx, conn)
		if err != nil {
			return err
		}
		if typ != websocket.MessageText {
			return errors.New("unexpected binary message")
		}
		env, err := proto.Decode(data)
		if err != nil {
			return err
		}
		if a.handling != nil {
			a.handling(env.Type)
		}
		switch env.Type {
		case proto.TypeWelcome:
			var w proto.Welcome
			if err := env.Decode(&w); err != nil {
				return err
			}
			// Connected and catching up start together: no live recording shipment can go ahead of the catch-up
			// (shipLive).
			a.mu.Lock()
			a.connected, a.lostAt, a.minor = true, time.Time{}, w.Minor
			a.welcomed = true
			if w.HeartbeatInterval > 0 {
				a.heartbeat = w.HeartbeatInterval
			}
			a.connCtx = hbCtx
			startPass := a.startCatchUpLocked()
			reprobe := a.connSeq > 1 // a first connection's catch-up compares what a restart left
			held := a.heldReports
			a.heldReports = nil
			a.mu.Unlock()
			if len(held) > 0 {
				go a.resendHeldReports(hbCtx, held)
			}
			if startPass {
				a.goTrack(a.catchUpRecordings)
			}
			if reprobe {
				a.goTrack(func() { a.reprobeRecordings(hbCtx, conn) })
			}
			go a.heartbeatLoop(hbCtx)
			go a.mem.resume(hbCtx)
			go a.resendKBResults(hbCtx)
			go a.resumeTranscripts(hbCtx)
			go a.resendRelocationReports(hbCtx)
			go a.resendRoleRenames(hbCtx)
			go a.resendDialogs(hbCtx)
			a.goTrack(func() { a.resendUsageFinals(hbCtx) })
			a.goTrack(func() { a.capsAfterHello(hbCtx, helloCaps) })
			go a.reportAllHookData(hbCtx)
			go a.resendDiskUsage()
			if len(follow) > 0 {
				go a.sendFollowUp(hbCtx, conn, follow)
			}
			a.log.Info("connected to central", slog.String(obs.FieldNodeID, w.NodeID), slog.Int("protocol_minor", w.Minor))
		case proto.TypeLeaseGrant:
			var g proto.LeaseGrant
			if err := env.Decode(&g); err != nil {
				return err
			}
			a.grant(ctx, g)
		case proto.TypeLeaseRevoke:
			var r proto.LeaseRevoke
			if err := env.Decode(&r); err != nil {
				return err
			}
			a.revoke(ctx, r)
		case proto.TypeCommand:
			var c proto.Command
			if err := env.Decode(&c); err != nil {
				return err
			}
			a.command(ctx, c)
		case proto.TypeReconcile:
			var rec proto.Reconcile
			if err := env.Decode(&rec); err != nil {
				return err
			}
			a.reconcileDesired(ctx, rec)
			a.finalAck(ctx, rec)
		case proto.TypeRecordingAck:
			var ack proto.RecordingAck
			if err := env.Decode(&ack); err == nil {
				a.recordingAck(ack)
			}
		case proto.TypeToolResult:
			var res proto.ToolResult
			if err := env.Decode(&res); err == nil {
				a.toolResult(res)
			}
		case proto.TypeAttachmentStageAck:
			var ack proto.AttachmentStageAck
			if err := env.Decode(&ack); err == nil {
				a.attachmentStageAck(ack)
			}
		case proto.TypeInquiryReply:
			var res proto.InquiryReply
			if err := env.Decode(&res); err == nil {
				a.inquiryReply(res)
			}
		case proto.TypeTakeoverState:
			var st proto.TakeoverState
			if err := env.Decode(&st); err == nil {
				a.applyTakeovers(ctx, st)
			}
		case proto.TypeTerminalSizes:
			var st proto.TerminalSizes
			if err := env.Decode(&st); err == nil {
				a.applyTerminalSizes(ctx, st)
			}
		case proto.TypeTakeoverInput:
			var in proto.TakeoverInput
			if err := env.Decode(&in); err == nil {
				a.takeoverInput(in)
			}
		case proto.TypeTranscriptAck:
			var ack proto.TranscriptAck
			if err := env.Decode(&ack); err == nil {
				go a.transcriptAck(context.WithoutCancel(ctx), ack)
			}
		case proto.TypeRelocationUploadAck:
			var ack proto.RelocationUploadAck
			if err := env.Decode(&ack); err == nil {
				a.relocAnswer(uploadKey(ack.RelocationID, ack.Name), env.Body)
			}
		case proto.TypeRelocationData:
			var d proto.RelocationData
			if err := env.Decode(&d); err == nil {
				a.relocAnswer(fetchKey(d.RelocationID, d.Name, d.Offset), env.Body)
			}
		case proto.TypeMemoryAck:
			var ack proto.MemoryAck
			if err := env.Decode(&ack); err == nil {
				go a.mem.acked(context.WithoutCancel(ctx), ack)
			}
		case proto.TypeMemoryRenamedAck:
			var ack proto.MemoryRenamedAck
			if err := env.Decode(&ack); err == nil {
				go a.track(func() { a.roleRenamedAck(context.WithoutCancel(ctx), ack) })
			}
		case proto.TypeUsageAck:
			var ack proto.UsageAck
			if err := env.Decode(&ack); err == nil {
				go a.track(func() { a.usageAcked(context.WithoutCancel(ctx), ack) })
			}
		case proto.TypeInstancePruneVerdict:
			var v proto.InstancePruneVerdict
			if err := env.Decode(&v); err == nil {
				a.instancePruneVerdict(v)
			}
		case proto.TypeMemoryFlush:
			var req proto.MemoryFlush
			if err := env.Decode(&req); err == nil {
				go a.track(func() { a.memoryFlush(hbCtx, req) })
			}
		case proto.TypeError:
			var e proto.Error
			_ = env.Decode(&e)
			return fmt.Errorf("central refused the connection: %s: %s", e.Code, e.Message)
		}
	}
}

func (a *Agent) send(ctx context.Context, typ string, body any) error {
	b, err := proto.Encode(ids.New(ids.Message), typ, a.now(), body)
	if err != nil {
		return err
	}
	a.mu.Lock()
	conn := a.conn
	a.mu.Unlock()
	return writeTo(ctx, conn, b)
}

// sendOn is send on a given connection: it fails, rather than use a newer one, when that connection is gone.
func (a *Agent) sendOn(ctx context.Context, conn *websocket.Conn, typ string, body any) error {
	b, err := proto.Encode(ids.New(ids.Message), typ, a.now(), body)
	if err != nil {
		return err
	}
	return writeTo(ctx, conn, b)
}

func writeTo(ctx context.Context, conn *websocket.Conn, b []byte) error {
	if conn == nil {
		return errors.New("not connected")
	}
	wctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return conn.Write(wctx, websocket.MessageText, b)
}

func (a *Agent) leaseStates() []proto.LeaseState {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := []proto.LeaseState{}
	for _, l := range a.leases {
		out = append(out, proto.LeaseState{SpaceID: l.SpaceID, Generation: l.Generation, ExpiresAt: l.ExpiresAt})
	}
	return out
}

func (a *Agent) heartbeatLoop(ctx context.Context) {
	a.mu.Lock()
	every := a.heartbeat
	a.mu.Unlock()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		running := 0
		if rs, err := a.j.runs(ctx, true); err == nil {
			running = len(rs)
		}
		if err := a.send(ctx, proto.TypeHeartbeat, proto.Heartbeat{Leases: a.leaseStates(), Running: running}); err != nil {
			return
		}
	}
}

// report sends a run's journaled state when connected (state-based: the next hello re-sends everything, so a report
// lost to a disconnect is not lost information).
// report sends a run's report. Its usage limit is read from the journal under limitSend, so a report built from an
// older row never undoes a limit change the scan has sent.
func (a *Agent) report(ctx context.Context, r runRow) {
	a.limitSend.Lock()
	defer a.limitSend.Unlock()
	if cur, err := a.j.getRun(ctx, r.RunID); err == nil {
		r.Limit = cur.Limit
	}
	a.sendReport(ctx, r)
}

// reportCurrent sends a run's report from the journal, read under limitSend, so a report that waited for the lock never
// sends an older state after a newer one (the row is the fallback when the journal cannot be read).
func (a *Agent) reportCurrent(ctx context.Context, row runRow) {
	a.limitSend.Lock()
	defer a.limitSend.Unlock()
	if cur, err := a.j.getRun(ctx, row.RunID); err == nil {
		row = cur
	}
	a.sendReport(ctx, row)
}

// resendHeldReports sends, from the journal, the reports held back before the welcome.
func (a *Agent) resendHeldReports(ctx context.Context, held map[string]struct{}) {
	for id := range held {
		// The row is read under limitSend, so a newer report is never followed by this older state.
		a.limitSend.Lock()
		if r, err := a.j.getRun(ctx, id); err == nil {
			a.sendReport(ctx, r)
		}
		a.limitSend.Unlock()
	}
}

// holdsReportsLocked is whether a report must wait for the welcome (mu held): the hello is being built or sent.
func (a *Agent) holdsReportsLocked() bool { return a.preConn || (a.conn != nil && !a.connected) }

// holdingReports is holdsReportsLocked, taking mu.
func (a *Agent) holdingReports() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.holdsReportsLocked()
}

// sendReport sends a run's report as it is (limitSend held).
func (a *Agent) sendReport(ctx context.Context, r runRow) {
	a.mu.Lock()
	if a.holdsReportsLocked() {
		if a.heldReports == nil {
			a.heldReports = map[string]struct{}{}
		}
		a.heldReports[r.RunID] = struct{}{}
		a.mu.Unlock()
		return
	}
	// The connection is taken with the minor negotiated on it: a report decided before the first connection (minor 0)
	// must not go out on a connection set up meanwhile, where it would follow the hello without its limit. It is not
	// lost: the hello is built from the journal, which the report's state is already in.
	conn, minor := a.conn, a.minor
	a.mu.Unlock()
	if a.reportStage != nil {
		a.reportStage()
	}
	if err := a.sendOn(ctx, conn, proto.TypeRunReport, a.withHookData(a.withDialog(r).report(a.now())).ForMinor(minor)); err != nil {
		a.log.Debug("run report deferred until reconnect", slog.String(obs.FieldRunID, r.RunID))
	}
}

func (a *Agent) ack(ctx context.Context, c proto.Command, result, reason string) {
	_ = a.send(ctx, proto.TypeAck, proto.Ack{CommandID: c.CommandID, Result: result, Reason: reason})
}

func (a *Agent) poke() {
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

// lease returns a space's lease and whether it currently authorizes execution of generation gen.
func (a *Agent) lease(spaceID string, gen int64) (leaseRow, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.leaseLocked(spaceID, gen)
}

// leaseLocked is lease with a.mu held.
func (a *Agent) leaseLocked(spaceID string, gen int64) (leaseRow, bool) {
	l, ok := a.leases[spaceID]
	return l, ok && l.Generation == gen && a.now().Before(l.ExpiresAt.Add(l.Grace))
}

func writeJSONFile(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
