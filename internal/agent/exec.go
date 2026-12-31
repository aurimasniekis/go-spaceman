package agent

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/harness"
	"github.com/aurimasniekis/go-spaceman/internal/harness/dist"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/runner"
)

// LeaseFile is the content of a space's lease file, read by the lease guard.
type LeaseFile struct {
	SpaceID    string    `json:"space_id"`
	Generation int64     `json:"generation"`
	ValidUntil time.Time `json:"valid_until"`
	// Revoked says central ended the lease: the guard's end of the runs is then not for an expiry nobody renewed.
	Revoked bool `json:"revoked,omitempty"`
}

// guardSlack is how long after the daemon's own enforcement point the guard ends a space's runs (the daemon stops
// them politely first; the guard is the hard bound when the daemon is gone).
const guardSlack = 10 * time.Second

func (a *Agent) grant(ctx context.Context, g proto.LeaseGrant) {
	l := leaseRow{SpaceID: g.SpaceID, Generation: g.Generation, ExpiresAt: g.ExpiresAt, Workdir: g.Workdir, DisconnectPolicy: g.DisconnectPolicy, Grace: g.Grace}
	if l.DisconnectPolicy == "" {
		l.DisconnectPolicy = "interrupt"
	}
	a.mu.Lock()
	prev, had := a.leases[g.SpaceID]
	a.leases[g.SpaceID] = l
	a.mu.Unlock()
	if err := a.j.putLease(ctx, l); err != nil {
		a.log.Warn("journal lease", obs.Err(err))
	}
	// Without this record the markers stay: they too keep a release of an earlier relocation off the folders.
	if err := a.j.putLeasedWorkdir(ctx, g.SpaceID, g.Workdir, g.Generation); err != nil {
		a.log.Warn("journal space folder", obs.Err(err))
	} else {
		a.forgetPrepared(g.SpaceID, g.Workdir)
	}
	if err := writeJSONFile(a.leaseFile(g.SpaceID), LeaseFile{SpaceID: g.SpaceID, Generation: g.Generation,
		ValidUntil: g.ExpiresAt.Add(g.Grace + guardSlack)}); err != nil {
		a.log.Warn("lease file", obs.Err(err))
	}
	if err := os.MkdirAll(filepath.Join(a.spaceDir(g.Workdir), "work"), 0o700); err != nil {
		a.log.Warn("space folder", obs.Err(err))
	}
	if had && prev.Generation != g.Generation {
		// A new assignment epoch: runs of the old generation are fenced and stopped (SM-NODE-006).
		a.stopSpaceRuns(ctx, g.SpaceID, func(r runRow) bool { return r.Generation != g.Generation }, "kill", "fenced: lease generation changed")
	}
}

func (a *Agent) revoke(ctx context.Context, r proto.LeaseRevoke) {
	a.mu.Lock()
	l, ok := a.leases[r.SpaceID]
	if ok && l.Generation == r.Generation {
		delete(a.leases, r.SpaceID)
	}
	a.mu.Unlock()
	if !ok || l.Generation != r.Generation {
		return
	}
	_ = a.j.deleteLease(ctx, r.SpaceID)
	_ = writeJSONFile(a.leaseFile(r.SpaceID), LeaseFile{SpaceID: r.SpaceID, Generation: r.Generation, ValidUntil: a.now(), Revoked: true})
	mode := r.Mode
	if mode != "kill" {
		mode = "interrupt"
	}
	a.stopSpaceHolds(r.SpaceID)
	a.stopSpaceRuns(ctx, r.SpaceID, func(runRow) bool { return true }, mode, "lease revoked: "+r.Reason)
}

// command handles one command. It is journaled before any side effect; a repeat is acknowledged as duplicate and
// never re-executed (SM-NODE-004). Commands for a generation the node does not hold are rejected (fencing).
func (a *Agent) command(ctx context.Context, c proto.Command) {
	if err := c.Validate(); err != nil {
		a.ack(ctx, c, proto.AckRejected, err.Error())
		return
	}
	fresh, err := a.j.commandSeen(ctx, c)
	if err != nil {
		a.log.Warn("journal command", obs.Err(err))
		return // no ack: central re-sends after reconnect
	}
	if proto.IsRelocation(c.Kind) {
		// Relocation steps are not execution: no lease is needed (ADR-0037). A repeat re-sends the stored outcome.
		if !fresh {
			a.ack(ctx, c, proto.AckDuplicate, "")
		}
		a.handleRelocation(ctx, c, fresh)
		return
	}
	if c.Kind == proto.CmdInquiryDiscard {
		a.handleInquiryDiscard(ctx, c)
		return
	}
	if c.Kind == proto.CmdMemoryRename {
		// A role rename (ADR-0093): a repeat is answered from the journaled rename, not just acknowledged.
		a.handleMemoryRename(ctx, c, fresh)
		return
	}
	if !fresh && c.Kind == proto.CmdWorktreeRemove {
		a.ack(ctx, c, proto.AckDuplicate, "")
		a.resendWorktreeRemoved(ctx, c)
		return
	}
	if !fresh && c.Kind == proto.CmdReposSync {
		a.ack(ctx, c, proto.AckDuplicate, "")
		a.resendReposSync(ctx, c)
		return
	}
	if !fresh {
		note := ""
		if c.Kind == proto.CmdDreamDone {
			note = a.j.commandNote(ctx, c.CommandID)
		}
		a.ack(ctx, c, proto.AckDuplicate, note)
		if r, err := a.j.getRun(ctx, c.RunID); err == nil {
			a.report(ctx, r)
		}
		return
	}
	if c.Kind != proto.CmdStop {
		if _, ok := a.lease(c.SpaceID, c.Generation); !ok {
			a.j.commandDone(ctx, c.CommandID, "rejected", proto.RefusedNoLease)
			a.ack(ctx, c, proto.AckRejected, proto.RefusedNoLease)
			return
		}
	}
	switch c.Kind {
	case proto.CmdLaunch:
		var p proto.LaunchPayload
		if err := json.Unmarshal(c.Payload, &p); err != nil {
			a.ack(ctx, c, proto.AckRejected, "bad launch payload")
			return
		}
		a.ack(ctx, c, proto.AckAccepted, "")
		a.goTrack(func() { a.launch(context.WithoutCancel(ctx), c, p) })
	case proto.CmdStop:
		var p proto.StopPayload
		_ = json.Unmarshal(c.Payload, &p)
		a.ack(ctx, c, proto.AckAccepted, "")
		a.goTrack(func() {
			if a.endUnlaunched(context.WithoutCancel(ctx), c) {
				return
			}
			a.stop(context.WithoutCancel(ctx), c.RunID, p.Mode, time.Duration(p.Grace)*time.Second, p.Reason)
		})
	case proto.CmdReposSync:
		a.handleReposSync(ctx, c)
		return // the sync journals its own outcome (its report) when it finishes
	case proto.CmdWorktreeRemove:
		a.handleWorktreeRemove(ctx, c)
		return // the removal journals its own outcome (its report) when it finishes
	case proto.CmdKBAccept:
		a.handleKBAccept(ctx, c)
	case proto.CmdDreamDone:
		a.handleDreamCommit(ctx, c)
	case proto.CmdInterrupt:
		// On the session's reader, like input: an interrupt the core can't take now is refused, not kept for later, when it
		// would stop another turn.
		if r, err := a.j.getRun(ctx, c.RunID); err == nil && r.Kind == proto.KindInquiry {
			a.ack(ctx, c, proto.AckRejected, proto.RefusedInquiry)
			return
		} else if err == nil && r.TerminalID != "" {
			at := a.now()
			_, err := a.o.Runner.Interrupt(ctx, r.TerminalID)
			if err == nil || errors.Is(err, runner.ErrUncertain) {
				a.turnCut(ctx, c.RunID, at)
			}
			if err != nil {
				reason := proto.RefusedInterruptFailed
				switch {
				case errors.Is(err, runner.ErrUncertain):
					reason = proto.RefusedInterruptUncertain
				case errors.Is(err, runner.ErrUnavailable):
					reason = proto.RefusedInterruptUnreached
				}
				a.log.Info("interrupt not delivered", slog.String(obs.FieldRunID, c.RunID), slog.String(proto.RefusalKey, reason), obs.Err(err))
				a.ack(ctx, c, proto.AckRejected, reason)
				return
			}
		}
		a.ack(ctx, c, proto.AckAccepted, "")
	case proto.CmdInput:
		var p proto.InputPayload
		_ = json.Unmarshal(c.Payload, &p)
		r, err := a.j.getRun(ctx, c.RunID)
		// A refused input is logged with its reason (one of the fixed proto.Refused* texts), never its text (ADR-0119: notices into a working turn).
		refuse := func(reason string, more ...any) {
			a.log.Info("input not delivered", append([]any{slog.String(obs.FieldRunID, c.RunID), slog.String(proto.RefusalKey, reason),
				slog.Bool("force", p.Force), slog.Bool("working", p.Working)}, more...)...)
			a.ack(ctx, c, proto.AckRejected, reason)
		}
		if err != nil || r.TerminalID == "" || ended(r.State) {
			refuse(proto.RefusedNotRunning)
			return
		}
		if r.Kind == proto.KindInquiry {
			refuse(proto.RefusedInquiry)
			return
		}
		// Under the instance's input gate: a fast-forward of its memory checkout (ADR-0094) finishes first. That can take a
		// while, so what refuses input is asked after it, right before the text is typed.
		if err := a.mem.deliverInput(r, func() error { return a.typeInput(ctx, r, p) }); err != nil {
			var no inputRefused
			if errors.As(err, &no) {
				refuse(string(no))
				return
			}
			reason := proto.RefusedSendFailed
			switch {
			case errors.Is(err, runner.ErrBusy):
				reason = proto.RefusedBusy
			case errors.Is(err, runner.ErrUncertain):
				reason = proto.RefusedInputUncertain
			case errors.Is(err, runner.ErrUnavailable):
				reason = proto.RefusedInputUnreachable
			default:
				refuse(reason, slog.String("cause", sendFailure(err)))
				return
			}
			refuse(reason)
			return
		}
		a.ack(ctx, c, proto.AckAccepted, "")
	default:
		a.ack(ctx, c, proto.AckRejected, "unsupported command")
	}
	a.j.commandDone(ctx, c.CommandID, "done", "")
}

// launch starts (or adopts) a run's process. The intent is journaled first; if a terminal with the run's name already
// exists (a repeated delivery, or a restart between start and journal update) it is adopted (SM-NODE-004/009).
func (a *Agent) launch(ctx context.Context, c proto.Command, p proto.LaunchPayload) {
	log := a.log.With(slog.String(obs.FieldRunID, c.RunID), slog.String(obs.FieldSpaceID, c.SpaceID))
	defer a.launchInFlight(c.RunID)()
	inquiry := p.Kind == proto.KindInquiry
	// The cache and role memory report their long waits through the context (launchwait.go).
	ctx = obs.WithWaitReporter(ctx, launchWaits(log))
	l, ok := a.lease(c.SpaceID, c.Generation)
	row := runRow{RunID: c.RunID, SpaceID: c.SpaceID, Generation: c.Generation, Kind: p.Kind, Role: p.Role, Harness: p.Harness, InstanceID: p.InstanceID,
		TerminalName: RunName(c.RunID), Desired: "running", State: proto.RunPending, SessionID: p.SessionID}
	// Under the run's lock, so a stop of a run this node had no record of (endUnlaunched) either finishes first (the
	// insert below is then a no-op and the ended row is read back) or finds this row and leaves it alone.
	// The instance's lock makes the row and a prune of the instance's folder (instanceprune.go) one after the other: the
	// prune sees this run, or the folder is gone before the launch creates it again.
	unlockInstance := a.instanceLock(p.InstanceID)
	unlockRun := a.runLock(c.RunID)
	err := a.j.insertRun(ctx, row)
	unlockInstance()
	if err != nil {
		unlockRun()
		log.Error("journal run intent", obs.Err(err))
		return
	}
	row, _ = a.j.getRun(ctx, c.RunID)
	unlockRun()
	if err := a.saveRecordingQuota(c.RunID, p.RecordingMaxBytes); err != nil {
		log.Warn("store the recording bound; the default applies", obs.Err(err))
	}
	// abandoned re-reads the run before a step that would act on it: when it was stopped meanwhile (stop journaled
	// desired stopped and ended it) the launch must neither start it nor overwrite that.
	abandoned := func() bool {
		r, err := a.j.getRun(ctx, c.RunID)
		return err == nil && (r.Desired == "stopped" || ended(r.State))
	}
	labels := map[string]string{"spaceman.managed": "1", "spaceman.run": c.RunID, "spaceman.space": c.SpaceID}
	found, listErr := a.listCore(ctx, launchCoreWait, map[string]string{"spaceman.run": c.RunID})
	if listErr == nil && len(found) > 0 {
		a.adopt(ctx, log, c.RunID, found[0])
		return
	}
	if abandoned() {
		log.Info("launch abandoned: the run was stopped before it started")
		return
	}
	// held is true while this launch holds the run's lock (from the last check before the start on); fail then writes
	// under it instead of taking it again.
	held := false
	// guardTried is set once ensureGuard has run for this launch: the guard it may have started is then this launch's to
	// retire when the launch is abandoned, since a stop may have retired the guard before it was started (it saw no
	// live run), and nothing else would end it after.
	guardTried := false
	abandonedAfterGuard := func() {
		if guardTried {
			a.goTrack(func() { a.retireGuard(context.WithoutCancel(ctx), c.SpaceID) })
		}
	}
	fail := func(msg string, err error) {
		if abandoned() {
			log.Info("launch abandoned: the run was stopped before it started", slog.String("at", msg))
			abandonedAfterGuard()
			return
		}
		row.State, row.Error = proto.RunFailed, msg
		if err != nil && !inquiry { // whose error is one of the fixed texts, never what a program or the system said
			row.Error = msg + ": " + err.Error()
		}
		if !held {
			if a.beforeFailWrite != nil {
				a.beforeFailWrite() // test hook: a stop may land here, before the lock is taken
			}
			// The check and the write are one step under the run's lock, which stop also takes: the write replaces
			// the whole row (desired running), so a stop landing between the two would be overwritten. The observe
			// lock is taken after it (lock order: runLock, then observeLock), as every write that ends a run does.
			unlockFail := a.runLock(c.RunID)
			unlockObs := a.observeLock(c.RunID)
			if abandoned() {
				unlockObs()
				unlockFail()
				log.Info("launch abandoned: the run was stopped before it started", slog.String("at", msg))
				abandonedAfterGuard()
				return
			}
			_ = a.j.updateRun(ctx, row)
			unlockObs()
			unlockFail()
		} else {
			// The launch holds the run's lock here (released when it returns), so the observe lock is all it adds.
			unlockObs := a.observeLock(c.RunID)
			_ = a.j.updateRun(ctx, row)
			unlockObs()
		}
		a.report(ctx, row)
		log.Warn("launch failed", slog.String("reason", msg), obs.Err(err))
		// ensureGuard may have started the space's guard for this launch; nothing else will retire it now. The end
		// hooks run after the locks are released, as stop does. When the launch holds the run's lock they run under
		// it (their async parts go through goTrack), and the launch releases it on return.
		a.runEndHooks(ctx, row, false)
	}
	// stillWanted is checked after every wait: the run was not stopped, and the space's lease still authorizes this
	// generation (central may have fenced it meanwhile).
	stillWanted := func() bool {
		if abandoned() {
			log.Info("launch abandoned: the run was stopped before it started")
			abandonedAfterGuard()
			return false
		}
		fresh, valid := a.lease(c.SpaceID, c.Generation)
		if !valid {
			fail("no valid lease for this space and generation", nil)
			return false
		}
		l = fresh
		return true
	}
	if inquiry {
		// Only what the locked launch may take is left of the payload (ADR-0130); nothing else of it is looked at again.
		if p, err = lockInquiry(p); err != nil {
			fail(errInquiryPayload, err)
			return
		}
		if p.HarnessVersion == "" && a.managedClaude() {
			p.HarnessVersion = harness.ClaudeInquiryVersion() // whatever the node's channel is
		}
	}
	if !ok {
		fail("no valid lease for this space and generation", nil)
		return
	}
	if errors.Is(listErr, runner.ErrUnavailable) {
		fail("herdr-core is not reachable", listErr)
		return
	}
	h, err := harness.Get(p.Harness)
	if err != nil {
		fail("unknown harness", err)
		return
	}
	bin := a.o.HarnessBinaries[p.Harness]
	selfUpdate := a.o.Claude.SelfUpdate
	managed := p.Harness == harness.KindClaude && a.managedClaude()
	var (
		want      dist.Resolution // the Claude Code version the managed launch waited for
		waitLimit time.Duration
	)
	wctx := ctx // a managed launch bounds its waits for the version by download_timeout, together (claudeWait)
	if p.HarnessVersion != "" && p.Harness != harness.KindClaude {
		fail("pinned harness versions are supported for claude-code only", nil)
		return
	}
	requested := a.claudeRequest(p) // the profile's pin overrides the node's channel (ADR-0077)
	if p.Harness == harness.KindClaude && (managed || !selfUpdate) {
		warnClaudeUpdateSettings(log, p.ClaudeSettings)
	}
	if managed {
		// Node-managed Claude Code (ADR-0077): the run waits in starting while its version is resolved, and downloaded
		// when nothing it may run is cached. The wait holds nothing (no guard lock, no version), so a long download
		// blocks no other launch of the space; the version is held, from the cache only, right before the launch is
		// built (see below).
		selfUpdate = false
		if a.beforeStartingWrite != nil {
			a.beforeStartingWrite() // test hook: a stop may land here, before the lock is taken
		}
		// The check and the write are one step under the run's lock, which stop also takes: the write replaces the
		// whole row (desired running), so a stop landing between the two would be overwritten.
		unlockStart := a.runLock(c.RunID)
		if abandoned() {
			unlockStart()
			log.Info("launch abandoned: the run was stopped before it started")
			return
		}
		row.State = proto.RunStarting
		_ = a.j.updateRun(ctx, row)
		a.preStart.Store(c.RunID, true)
		defer a.preStart.Delete(c.RunID)
		unlockStart()
		a.report(ctx, row)
		var cancel context.CancelFunc
		wctx, cancel, waitLimit = a.claudeWait(ctx)
		defer cancel()
		if want, err = a.waitClaude(wctx, waitLimit, requested); err != nil {
			fail("resolve the Claude Code version", err)
			return
		}
		a.stage("waited", want)
		if !stillWanted() {
			return
		}
	}
	if bin == "" && !managed { // a managed launch takes the cached binary's path below
		fail("harness not installed on this node", nil)
		return
	}
	space := a.spaceDir(l.Workdir)
	if p.Worktree != nil && p.Repository != nil && p.Repository.Path == p.Worktree.Repo {
		// A configured repository is cloned at its first use when its policy allows it (ADR-0044). This happens before
		// the guard lock is taken: the lock order is guard, then repository, and a launch never waits for the space's
		// repository lock (a sync, a clone) while it holds the guard lock, which every launch of the space needs.
		if err := a.ensureRepo(ctx, log, c.RunID, c.SpaceID, space, *p.Repository); err != nil {
			fail("clone the repository", err)
			return
		}
		if !stillWanted() {
			return
		}
		space = a.spaceDir(l.Workdir)
	}
	if inquiry {
		// The same place, for the same reason: a fetch can take minutes. What is checked about the program and written
		// for it comes after.
		if err := a.pinSources(ctx, c.RunID, p.RunToken); errors.Is(err, errAgentStops) {
			fail(errRestartedBeforeStart, err)
			return
		} else if err != nil {
			fail(proto.InquiryNoSource, err)
			return
		}
		if !stillWanted() {
			return
		}
		if managed { // the time the fetch took is not part of download_timeout
			var cancel context.CancelFunc
			wctx, cancel, _ = a.claudeWait(ctx)
			defer cancel()
		}
	}
	if inquiry && !managed {
		// The program behind the name, by its real path: what is checked here is what runs. It is
		// looked at after the fetch, which leaves time to replace it.
		var version string
		if bin, version, err = inquiryBinary(ctx, h, bin); err != nil {
			fail(errInquiryVersion, err)
			return
		}
		p.HarnessVersion = cmp.Or(p.HarnessVersion, version)
	}
	if !managed && p.HarnessVersion != "" {
		// An unmanaged node runs a pinned launch only when the installed version is the pin, and then by the absolute
		// path it checked, so the core's PATH can't substitute another binary (ADR-0077).
		info, err := a.checkUnmanagedPin(ctx, bin, p.HarnessVersion)
		if err != nil {
			fail("pinned Claude Code version", err)
			return
		}
		bin = info.Path
		row.Bin = harnessRun{Version: info.Version, Path: info.Path, Requested: p.HarnessVersion}
		if err := a.j.setRunHarness(ctx, c.RunID, row.Bin); err != nil {
			fail("journal the Claude Code version", err)
			return
		}
	}
	// The space's guard lock is held until the run is started under the guard, so retiring an idle space's guard
	// (retireGuard) never ends it under a starting run.
	if a.beforeEnsureGuard != nil {
		a.beforeEnsureGuard() // test hook: a stop may land (and retire the guard) here
	}
	gl := a.guardLock(c.SpaceID)
	lockGuard := func() { a.waitLock(log, stageGuardLock, guardKey(c.SpaceID), "launch of run "+c.RunID, gl.Lock) }
	unlockGuard := func() {
		a.setHolder(guardKey(c.SpaceID), "")
		gl.Unlock()
	}
	lockGuard()
	locked := true
	defer func() {
		if locked {
			unlockGuard()
		}
	}()
	// Without a helper binary nothing is started or prepared (ADR-0127).
	helper, err := a.helperBinary()
	if err != nil {
		fail("find the helper binary", err)
		return
	}
	// This only fails a launch early that can't have a guard. The run's parent is resolved again right before its start.
	err = a.awaitCore(ctx, launchCoreWait, func() error { // repeatable: it looks for the guard before it starts one
		_, err := a.ensureGuard(ctx, c.SpaceID)
		return err
	})
	guardTried = true
	if err != nil {
		fail("lease guard unavailable", err)
		return
	}
	rd := a.runDir(c.RunID)
	var (
		dirs launchDirs
		inq  inquiryDirs
		step string
	)
	if inquiry {
		inq, err = a.makeInquiryDirs(c.RunID)
		defer func() { inq.discard() }()
		step, dirs.work = errInquiryFolders, inq.work
		if err == nil { // a worktree removal or a sync takes a live run without a record for one that may use any worktree
			err = a.recordWorkdir(c.RunID, inq.root, inq.work)
		}
	} else {
		dirs, step, err = a.prepareLaunch(ctx, log, c, &p, l.Workdir, space)
	}
	if err != nil {
		fail(step, err)
		return
	}
	a.step("prepared")
	if managed {
		// The version is held as late as practical (after clone, worktree and memory preparation), so the tamper
		// check's gap is only the build, the launch files and the start (ADR-0077). It runs the verified cached binary
		// by absolute path, so the core's PATH no longer matters. The version is held against GC until the journal
		// records it; from then on GC keeps it while the run is live or adoptable.
		//
		// Under the guard lock the hold is cache-only and never waits: when the version waited for is gone meanwhile
		// (the channel moved on, GC removed a fallback, or it failed its launch check), the lock is released and the
		// launch waits again, within the same download_timeout, at most claudeHoldAttempts times.
		var release func()
		for attempt := 1; ; attempt++ {
			release, err = a.o.Claude.Dist.HoldCached(wctx, want.Version)
			if err == nil {
				break
			}
			if attempt >= claudeHoldAttempts || wctx.Err() != nil {
				fail(fmt.Sprintf("hold Claude Code %s for the launch", want.Version), err)
				return
			}
			log.Info("claude code: the version waited for is no longer usable; waiting again", slog.String("version", want.Version), obs.Err(err))
			unlockGuard()
			locked = false
			a.stage("unlocked", want)
			if want, err = a.waitClaude(wctx, waitLimit, requested); err != nil {
				fail("resolve the Claude Code version", err)
				return
			}
			a.stage("waited", want)
			if !stillWanted() {
				return
			}
			lockGuard()
			locked = true
		}
		res := want
		a.stage("acquired", res)
		row.Bin = harnessRun{Version: res.Version, Path: res.Path, Requested: res.Requested, Fallback: res.Fallback}
		err = a.j.setRunHarness(ctx, c.RunID, row.Bin)
		a.stage("recorded", res) // the hold is still taken here (review N2: released only after the journal has it)
		release()
		a.stage("released", res)
		if err != nil {
			fail("journal the Claude Code version", err)
			return
		}
		if res.Fallback != "" {
			log.Warn("claude code: the run gets another version than its channel's target", slog.String("requested", res.Requested),
				slog.String("target", res.Target), slog.String("version", res.Version), slog.String("fallback", res.Fallback))
		}
		log.Info("claude code version resolved", slog.String("requested", res.Requested), slog.String("version", res.Version))
		bin = res.Path
	}
	var built harness.Launch
	if inquiry {
		built, err = harness.BuildClaudeInquiry(harness.ClaudeInquiry{AgentBinary: helper, BridgeSocket: a.o.BridgeSocket, RunID: c.RunID, RunDir: rd, Binary: bin,
			ConfigDir: inq.config, WorkDir: inq.work, HomeDir: inq.home, SystemText: p.SystemText, Prompt: p.Prompt, Model: p.Model,
			OAuthToken: p.Secrets[harness.ClaudeOAuthTokenEnv]})
	} else {
		built, err = h.Build(harness.Context{AgentBinary: helper, BridgeSocket: a.o.BridgeSocket, ConfigDir: filepath.Join(space, "instances", p.InstanceID),
			SpaceDir: dirs.space, SpaceInstances: spaceInstances(space), WorkDir: dirs.work, RunID: c.RunID, SpaceID: c.SpaceID, RunDir: rd, Binary: bin, Payload: p,
			MemoryDir: dirs.memDir, ExtraDirs: dirs.dreamMem, AutoMemoryDir: dirs.autoMem, SelfUpdate: selfUpdate})
	}
	if err != nil {
		fail("build launch", err)
		return
	}
	if inquiry {
		step, err = errInquiryLock, inq.write(built)
	} else {
		step, err = a.writeLaunch(log, p, built)
	}
	if err != nil {
		fail(step, err)
		return
	}
	if !inquiry { // whose environment is exact, and whose terminal is never typed into
		built.SecretEnv = passthroughEnv(a.o.EnvPassthrough, os.LookupEnv, built) // before the secrets file the shim reads
		secretValues := []string{p.RunToken}
		for _, v := range built.SecretEnv {
			secretValues = append(secretValues, v)
		}
		if err := a.saveDialogLaunch(c.RunID, p.Harness, row.Bin.Version, append([]string{dirs.work, dirs.memDir}, dirs.dreamMem...), built, secretValues); err != nil {
			log.Warn("dialog watch: save the launch context", obs.Err(err)) // the watch then answers nothing that depends on it
		}
	}
	if err := a.rememberRunToken(ctx, c.RunID, p.RunToken); err != nil {
		fail("journal the run token", err)
		return
	}
	a.step("built")
	if err := writeSecrets(rd, built.SecretEnv, p.RunToken); err != nil {
		fail("write secret file", err)
		return
	}
	a.step("secrets")
	argv := a.wrap(helper, rd, built)
	if a.beforeLastCheck != nil {
		a.beforeLastCheck() // test hook: what the launch wrote may change here
	}
	// The last check before the start, under the run's lock, which stop also takes: a stop either is seen here, or
	// waits until the program is started and recorded and then stops it.
	unlock := a.runLock(c.RunID)
	defer unlock()
	held = true
	if !stillWanted() {
		_ = os.Remove(filepath.Join(rd, SecretsFile))
		return
	}
	a.preStart.Delete(c.RunID)
	row.State, row.SessionID = proto.RunStarting, built.SessionID
	// An inquiry's folders are removed after a restart when its row says the start was never asked for, so no start
	// without that record.
	if err := a.j.updateRun(ctx, row); err != nil && inquiry {
		a.removeSecrets(c.RunID)
		fail("journal the start", err)
		return
	}
	a.step("starting")
	if row.Harness == harness.KindClaude {
		if err := a.j.setRunScratch(ctx, c.RunID, scratchDir(p, built, dirs.work), dirs.work); err != nil {
			log.Warn("journal the run's scratch folder; it is left to the node's own clean-up", obs.Err(err))
		}
	}
	a.limitStartOffset(ctx, row)
	a.report(ctx, row)
	spec := runner.Spec{Name: row.TerminalName, Argv: argv, Cwd: dirs.work, Env: built.Env, Labels: labels}
	var proc *runner.Process
	for began := time.Now(); ; {
		// Resolved before every start: the guard may have ended since the last look (an outage, a retirement while the
		// guard lock was released), and herdr-core starts a program under a finished parent without an error (S-2).
		// Nothing would end that run if this agent died (SM-NODE-008).
		step = "lease guard unavailable"
		if spec.Parent, err = a.ensureGuard(ctx, c.SpaceID); err == nil {
			if inquiry { // right before every start: nothing of the lock may have changed while the launch waited
				if err := inq.verify(built, a.managedSettings); err != nil {
					_ = os.Remove(filepath.Join(rd, SecretsFile))
					fail(errInquiryLock, err)
					return
				}
				inq.started = true // from here on the program may exist, and its folders are its own
			}
			step = "start"
			proc, err = a.o.Runner.Start(ctx, spec)
			if errors.Is(err, runner.ErrNameTaken) || errors.Is(err, runner.ErrUncertain) {
				// The program exists, or the connection to the core was lost with the start under way and it may exist:
				// its label tells. Only the core can answer, so this waits for an answer without a limit; failing the run
				// instead could leave its program running unseen.
				var found []runner.Process
				lerr := a.answerFromCore(ctx, func() (err error) {
					found, err = a.o.Runner.List(ctx, map[string]string{"spaceman.run": c.RunID}, true)
					return err
				})
				if lerr != nil {
					// The agent is stopping. The row stays starting, and the next agent's reconcile finds the program by
					// its label or marks the run lost.
					log.Warn("the agent stops before herdr-core said whether the run's program started", obs.Err(lerr))
					return
				}
				if len(found) > 0 {
					a.notePin(p.HarnessVersion)
					a.observe(ctx, row, found[0], true)
					a.checkGuarded(ctx, found[0])
					return
				}
			}
		}
		// Not started (never sent, or the core does not have it): start it once the core is back.
		if !errors.Is(err, runner.ErrUnavailable) || time.Since(began) >= launchCoreWait || !a.pauseForCore(ctx) {
			break
		}
		inq.started = false
		if !stillWanted() {
			_ = os.Remove(filepath.Join(rd, SecretsFile))
			return
		}
	}
	if err != nil {
		inq.started = false
		_ = os.Remove(filepath.Join(rd, SecretsFile))
		fail(step, err)
		return
	}
	a.notePin(p.HarnessVersion) // only a started run protects its pin from GC (claudePinned)
	a.launchedRecording(c.RunID)
	a.observe(ctx, row, *proc, false)
	a.checkGuarded(ctx, *proc)
}

func (a *Agent) step(name string) {
	if a.atStep != nil {
		a.atStep(name)
	}
}

// launchDirs are the folders an ordinary launch prepared.
type launchDirs struct {
	work, space string // real paths
	// memDir is the role memory checkout and autoMem Claude Code's auto memory ("" for none); dreamMem are the role memory
	// checkouts a dream's memory/<role> links point at.
	memDir, autoMem string
	dreamMem        []string
}

// prepareLaunch prepares the folders of an ordinary launch: its work folder or worktree, its instance's folder and its
// memory. On an error the string says what failed.
func (a *Agent) prepareLaunch(ctx context.Context, log *slog.Logger, c proto.Command, p *proto.LaunchPayload, workdir, space string) (lf launchDirs, step string, err error) {
	work := filepath.Join(space, "work")
	if p.Workspace != "" {
		work = filepath.Join(space, filepath.Clean("/"+p.Workspace))
	}
	// The worktree is prepared and the run's work folder recorded under the space's worktree lock, so a worktree removal
	// (ADR-0107) either finishes before this launch looks at the worktree or sees this run using it.
	unlockWorktrees := a.launchWorktreeLock(log, c.SpaceID, c.RunID)
	if p.Worktree != nil {
		if a.workBeingRemoved(space, worktreeDir(space, *p.Worktree)) {
			unlockWorktrees()
			return lf, "prepare worktree", errors.New("the worktree is being removed; launch again when that is done")
		}
		dir, err := prepareWorktree(ctx, space, *p.Worktree)
		if err != nil {
			unlockWorktrees()
			return lf, "prepare worktree", err
		}
		work = dir
	}
	if a.workBeingRemoved(space, work) {
		unlockWorktrees()
		return lf, "prepare the work folder", errors.New("a worktree in or around it is being removed; launch again when that is done")
	}
	if err := a.recordWorkdir(c.RunID, space, work); err != nil {
		unlockWorktrees()
		return lf, "record the work folder", err
	}
	unlockWorktrees()
	if a.afterRecordWorkdir != nil {
		a.afterRecordWorkdir(work) // test hook: a symlink may be planted here, before the folder is created and resolved
	}
	if p.Dream != nil {
		dir, links, err := a.prepareDream(ctx, c.SpaceID, space, c.RunID, p.InstanceID, *p.Dream)
		if err != nil {
			return lf, "prepare the dream", err
		}
		work = dir
		lf.dreamMem = links
	}
	for _, d := range []string{a.runDir(c.RunID), work, filepath.Join(space, "instances", p.InstanceID)} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return lf, "prepare folders", err
		}
	}
	// Saved attachments of this instance's earlier runs that ended without cleaning up (ADR-0073).
	a.pruneAttachments(ctx, workdir, p.InstanceID, c.RunID)
	// Harnesses key per-directory state by the real path (macOS: /tmp is /private/tmp).
	if real, err := filepath.EvalSymlinks(work); err == nil {
		work = real
	}
	// The folder was recorded and checked before it was created and resolved; a symlink planted in between could have
	// pointed it into a worktree a removal has since claimed. Check the final folder and record it, under the lock.
	unlockWorktrees = a.launchWorktreeLock(log, c.SpaceID, c.RunID)
	if a.workBeingRemoved(space, work) {
		unlockWorktrees()
		return lf, "prepare the work folder", errors.New("a worktree in or around it is being removed; launch again when that is done")
	}
	if err := a.recordWorkdir(c.RunID, space, work); err != nil {
		unlockWorktrees()
		return lf, "record the work folder", err
	}
	unlockWorktrees()
	lf.work, lf.space = work, space
	if real, err := filepath.EvalSymlinks(space); err == nil {
		lf.space = real
	}
	// Role memory (ADR-0025): the instance's checkout, refreshed from the shared history at this safe boundary. A node
	// without git runs without memory rather than not at all.
	memDir, err := a.mem.prepare(ctx, c.SpaceID, p.Role, p.InstanceID)
	if err != nil {
		log.Warn("role memory unavailable for this run", obs.Err(err))
		memDir = ""
	} else if real, err := filepath.EvalSymlinks(memDir); err == nil {
		memDir = real
	}
	if memDir != "" {
		a.addMemoryNote(ctx, c.SpaceID, memDir, p)
	}
	lf.memDir = memDir
	// Claude Code's auto memory is kept outside the space folder, where no other run's file tools reach (ADR-0068).
	if p.Harness == harness.KindClaude {
		if _, set := p.ClaudeSettings["autoMemoryDirectory"]; set {
			log.Warn("the profile's autoMemoryDirectory is ignored: SpaceMan keeps each instance's auto memory in its own folder")
		}
		lf.autoMem, err = PrepareAutoMemory(filepath.Join(space, "instances", p.InstanceID, "claude"), a.autoMemoryDir(c.SpaceID, p.InstanceID), work)
		if err != nil {
			return lf, "prepare auto memory", err
		}
	}
	return lf, "", nil
}

// writeLaunch writes the files, settings, skills and logins of an ordinary launch. On an error the string says what failed.
func (a *Agent) writeLaunch(log *slog.Logger, p proto.LaunchPayload, built harness.Launch) (string, error) {
	for path, content := range built.Files {
		if err := os.WriteFile(path, content, 0o600); err != nil {
			return "write harness files", err
		}
	}
	for path, patch := range built.MergeJSON {
		if err := MergeJSONFile(path, patch); err != nil {
			return "write harness state", err
		}
	}
	for path, keys := range built.OwnJSON {
		if err := OwnJSONKeysFile(log, path, keys, built.StripJSON[path]...); err != nil {
			return "write harness settings", err
		}
	}
	if built.SkillsRoot != "" {
		if err := syncSkills(built.SkillsRoot, p.Skills); err != nil {
			return "write skills", err
		}
	} else if len(p.Skills) > 0 {
		log.Warn("this harness's skill loading is not verified; skills were not materialized", slog.Int("skills", len(p.Skills)))
	}
	if err := a.linkLogin(built.Login, built.LoginLinks); err != nil {
		return "write login", err
	}
	if err := removeCredentialFiles(built.RemoveFiles); err != nil { // after the login links are gone
		return "remove stored credentials", err
	}
	if err := removeCredentialDirs(built.RemoveDirs); err != nil {
		return "remove stored credentials", err
	}
	if err := writeSecretFiles(built.SecretFiles); err != nil { // after the login links are gone
		return "write login", err
	}
	return "", nil
}

// The wait for an adopted program to go after its kill (adopt): tries polls apart. Variables so a test can shorten it.
var (
	adoptKillTries = 20
	adoptKillPoll  = 100 * time.Millisecond
)

// adopt takes over the program a launch found already running under the run's name (a repeated delivery, or a restart
// between start and journal update). The row is re-read under the run's lock first: a stop that landed since the launch
// read it, while the row still had no terminal, ended the run as stopped before start without killing anything, so the
// found program is stopped here instead of being recorded as running.
func (a *Agent) adopt(ctx context.Context, log *slog.Logger, runID string, found runner.Process) {
	if a.beforeAdoptObserve != nil {
		a.beforeAdoptObserve() // test hook: a stop may land here, before the lock is taken
	}
	unlock := a.runLock(runID)
	defer unlock()
	row, err := a.j.getRun(ctx, runID)
	if err != nil {
		log.Warn("adopt: read the run", obs.Err(err))
		return
	}
	if row.Desired == "stopped" || ended(row.State) {
		log.Info("launch abandoned: the run was stopped or ended before it was adopted; stopping its program")
		if found.State == runner.StateLive {
			if err := a.killCore(ctx, found.ID); err != nil {
				log.Warn("kill the program of a stopped run", obs.Err(err))
			}
			// Kill may return before the program is gone: wait briefly for it, so the row is not left live.
			for i := 0; i < adoptKillTries; i++ {
				p, err := a.getCore(ctx, found.ID)
				if err == nil {
					found = *p
				}
				if err != nil || p.State == runner.StateFinished {
					break
				}
				time.Sleep(adoptKillPoll)
			}
		}
		// The row is already ended, so observe would skip the run-end work: do it here once the program is gone. (A
		// row that ended with a program recorded was handled when it ended; one not yet ended is handled by observe
		// below.) The helper is safe to run again after a stop before start already ran it.
		atEnd := ended(row.State) && row.TerminalID == ""
		if found.State == runner.StateLive {
			// Still live: keep the row ended, record only the terminal, and leave the exit to the monitor's finished
			// event, which runs the end work (retiring the guard needs the program gone).
			if atEnd {
				a.endPending.Store(runID, true)
			}
			// The write is under the observe lock and from a fresh read, as every write that ends a run is (lock order:
			// runLock, then observeLock; observe never takes runLock): the row read above may be stale by now, since an
			// observe (the monitor's finished event for an already recorded terminal, or reconcile's found-program
			// branch) does not take the run's lock, and its exit code and reason must not be overwritten. The lock is not
			// held across the kill-wait above, so the monitor's events are not stalled by it.
			unlockObs := a.observeLock(runID)
			if fresh, ferr := a.j.getRun(ctx, runID); ferr == nil {
				row = fresh
			}
			row.TerminalID, row.CoreID, row.Identity, row.PID = found.ID, found.CoreID, found.Identity(), found.PID
			row.Adopted = true
			_ = a.j.updateRun(ctx, row)
			unlockObs()
			// The program may have exited since the last kill-wait read, and the monitor's finished event may have
			// been dropped before the terminal was recorded: look once more, and do the end work here if it is gone.
			if atEnd {
				if again, gerr := a.getCore(ctx, found.ID); gerr == nil && again.State == runner.StateFinished {
					if _, ok := a.endPending.LoadAndDelete(runID); ok {
						a.runEndHooks(ctx, row, true)
					}
				}
			}
			return
		}
		if atEnd {
			defer a.runEndHooks(ctx, row, true)
		}
	}
	a.observe(ctx, row, found, true)
	a.checkGuarded(ctx, found)
}

// checkGuarded stops, in the background, the runs whose program is live under a lease guard that is gone. It follows
// every start and adoption: a guard can end between its resolution and the start, or while herdr-core is away. A guard
// that is still live after the program started is enough, since herdr-core ends the program when that guard ends later.
func (a *Agent) checkGuarded(ctx context.Context, programs ...runner.Process) {
	ctx = context.WithoutCancel(ctx)
	// When the agent stops before the check is done, the next agent adopts the run and checks it then.
	a.goTrack(func() {
		gone := map[string]bool{} // by guard: a space's runs share one
		for _, p := range programs {
			if p.State != runner.StateLive || p.Parent == "" {
				continue
			}
			dead, seen := gone[p.Parent]
			if !seen {
				g, err := a.askCore(ctx, p.Parent)
				if err != nil && !errors.Is(err, runner.ErrNotFound) {
					return // the agent stops
				}
				dead = err != nil || g.State != runner.StateLive
				gone[p.Parent] = dead
			}
			if !dead {
				continue
			}
			// A guard is retired after its last run ended, so look at the program again before calling it unguarded.
			if now, err := a.askCore(ctx, p.ID); err != nil || now.State != runner.StateLive {
				continue
			}
			a.stopUnguarded(ctx, p.Labels["spaceman.run"])
		}
	})
}

// Errors of runs that did not end by themselves.
const (
	errUnguarded            = "the run's lease guard ended, so nothing would stop the run if the node agent died"
	errRestartedBeforeStart = "agent restarted before the process started"
)

// stopUnguarded ends a run whose lease guard is gone and records why.
func (a *Agent) stopUnguarded(ctx context.Context, runID string) {
	unlock := a.runLock(runID)
	unlockObs := a.observeLock(runID)
	row, err := a.j.getRun(ctx, runID)
	live := err == nil && !ended(row.State)
	if live {
		row.Error = errUnguarded
		_ = a.j.updateRun(ctx, row)
	}
	unlockObs()
	unlock()
	if !live {
		return
	}
	a.log.Warn("stopping a run without a lease guard", slog.String(obs.FieldRunID, runID))
	a.stop(ctx, runID, "kill", 0, errUnguarded)
}

func (a *Agent) wrap(helper, runDir string, l harness.Launch) []string {
	if a.o.Wrap != nil {
		return a.o.Wrap(runDir, l)
	}
	argv := []string{helper, "launch", "--secrets-file", filepath.Join(runDir, SecretsFile)}
	if l.ExactEnv {
		argv = append(argv, "--exact-env")
	}
	return append(append(argv, "--"), l.Argv...)
}

// observe updates a run from the runner's view of its process.
func (a *Agent) observe(ctx context.Context, row runRow, p runner.Process, adopted bool) {
	a.observeUnless(ctx, row, p, adopted, nil)
}

// observeUnless is observe, dropped when stale says so. It is asked under the run's observe lock, so nothing is recorded
// between its answer and the write.
func (a *Agent) observeUnless(ctx context.Context, row runRow, p runner.Process, adopted bool, stale func() bool) {
	row.TerminalID, row.CoreID, row.Identity, row.PID = p.ID, p.CoreID, p.Identity(), p.PID
	row.Adopted = row.Adopted || adopted
	row.Status, row.StatusKind, row.Turn = p.Status.State, p.Status.Kind, p.Turn
	if row.Kind == proto.KindInquiry {
		row.Status, row.StatusKind, row.Turn = "", "", 0 // its state comes from the process alone (ADR-0130)
	}
	switch p.State {
	case runner.StateLive:
		if row.Desired == "stopped" {
			row.State = proto.RunStopping
		} else {
			row.State = proto.RunRunning
		}
	case runner.StateFinished:
		row.ExitCode, row.Reason = p.ExitCode, p.Reason
		row.State = proto.RunExited
		if p.Reason == "holder_lost" || p.Reason == "server_stop" || p.Reason == "host_shutdown" {
			row.State = proto.RunLost
		}
	}
	session := row.SessionID
	if session == "" && (row.Status != "" || ended(row.State)) {
		session = a.codexSession(ctx, row) // Codex starts it by itself: known only once the conversation began
	}
	a.noteGuardEnd(ctx, &row, p)
	// Reading the previous row and writing the new one are one step, so of two concurrent observes (the monitor's and a
	// stop's) exactly one sees the run end and runs its end work. (Not the run's own lock: a launch and adopt call
	// observe while holding it.)
	unlockObs := a.observeLock(row.RunID)
	if stale != nil && stale() {
		unlockObs()
		return
	}
	prev, _ := a.j.getRun(ctx, row.RunID)
	if ended(prev.State) && !ended(row.State) {
		// A stale snapshot (taken before the run ended): never move an ended row back, or its later end would run the
		// end work a second time.
		unlockObs()
		return
	}
	turnStopped := a.turnStatus(ctx, &row, prev, p)
	if row.SessionID == "" {
		row.SessionID = cmp.Or(prev.SessionID, session) // a concurrent observe may have found it first
	}
	if ended(prev.State) && prev.Reason == endReasonLeaseExpired {
		row.Reason, row.Error = prev.Reason, prev.Error // said once: a later look may no longer find what told it
	}
	if p.State == runner.StateFinished {
		a.checkInquirySettings(ctx, prev) // before the end is recorded, so every report of the end has the result
	}
	_ = a.j.updateRun(ctx, row)
	unlockObs()
	if row.Status == "working" {
		a.failureEnded(row.RunID, prev.Status != "working" && !turnStopped)
	}
	a.dialogObserved(ctx, prev, row)
	if ended(row.State) && !ended(prev.State) && row.Harness == harness.KindClaude {
		// The limit a run's end reveals is journaled before the ended report goes (limitScanBeforeEnd).
		a.limitScanBeforeEnd(ctx, row.RunID)
	}
	// Read again under limitSend: of two concurrent observes, the one that sends second sends the newer journal state.
	a.reportCurrent(ctx, row)
	if p.State == runner.StateLive {
		a.startRecorder(ctx, row)
		if a.holdWanted(row.RunID) {
			a.reconcileHolds(ctx)
		}
	}
	// Role memory checkpoints at idle points (debounced) and at once when the run ends (SM-MEM-004/005).
	// An adopted program stopped before adoption has now gone: claim the pending end work atomically, so two
	// concurrent observes do not both run it.
	pending := false
	if p.State == runner.StateFinished && ended(row.State) {
		_, pending = a.endPending.LoadAndDelete(row.RunID)
	}
	switch {
	case ended(row.State) && !ended(prev.State):
		a.runEndHooks(ctx, row, true)
	case pending:
		a.runEndHooks(ctx, row, true)
	case row.State == proto.RunRunning && (row.Status == "idle" || row.Status == "done") && (prev.Status != row.Status || prev.Turn != row.Turn):
		a.mem.kick(row)
		a.usageKick(context.WithoutCancel(ctx), row)
	}
	// Usage limits (ADR-0079): scanned when a turn ends (idle, done) or fails (error), never per output chunk.
	if row.State == proto.RunRunning && row.Harness == harness.KindClaude && limitScanned(row.Status) &&
		(prev.Status != row.Status || prev.Turn != row.Turn) {
		a.limitKick(context.WithoutCancel(ctx), row.RunID)
	}
	// A run with an open limit that is working (the auto-continuation after the reset, any new turn, or one the agent
	// adopted already working after a restart) may have passed the record that ends the limit: scan for it now and
	// while the turn runs, not only when the turn ends. An observe that changes nothing (an adopt, a reconcile) arms
	// a scan only if none is pending.
	if row.State == proto.RunRunning && row.Harness == harness.KindClaude && row.Status == "working" && prev.Limit.Kind != "" {
		unchanged := prev.Status == row.Status && prev.Turn == row.Turn
		a.limitKickIn(context.WithoutCancel(ctx), row.RunID, limitSettle, unchanged)
	}
}

// runEndHooks does what a run's end leaves to do: forget its hook data, scan its transcript for a usage limit, flush
// its role memory, report its final usage, retry the role renames it deferred, retire the space's lease guard once no
// run is live, and remove its saved attachments. The paths that end a run call it: a normal exit (observe),
// a stop before the run had a program (started false: nothing ran, so no limit scan, memory flush or usage), and an
// adopted program that was stopped before adoption. The background work is tracked and uses a context that outlives ctx.
func (a *Agent) runEndHooks(ctx context.Context, row runRow, started bool) {
	if a.onRunEndHooks != nil {
		a.onRunEndHooks(row.RunID)
	}
	bctx := context.WithoutCancel(ctx)
	a.forgetHookData(row.RunID)
	// A flag the run's end leaves open ends first, so central is told (the paths that end a run without observing its
	// exit, a failed launch and the runner reconcile, never reached dialogObserved). Central also closes what is still
	// open when it records the end; a clear it already recorded is not published twice.
	a.dialogClear(ctx, row)
	a.dialogForget(row.RunID)
	if started {
		if row.Harness == harness.KindClaude {
			a.goTrack(func() { a.limitScan(bctx, row.RunID, true) })
		}
		a.goTrack(func() {
			if row.Kind != proto.KindInquiry { // it has no role memory
				a.mem.flush(bctx, row, "run ended")
			}
			a.usageFinal(bctx, row)
			a.retryRoleRenames(bctx, row.SpaceID) // a rename the run deferred moves now
		})
	} else {
		a.goTrack(func() { a.retryRoleRenames(bctx, row.SpaceID) })
	}
	a.goTrack(func() { a.retireGuard(bctx, row.SpaceID) })
	a.goTrack(func() { a.removeRunAttachments(bctx, row) })
	if row.Kind == proto.KindInquiry {
		a.goTrack(func() { a.removeInquirySources(row.RunID) })
	}
}

// endUnlaunched answers a stop for a run this node has no record of: central cancelled the run's launch before it was
// delivered, so the launch will never come and nothing else would move the run off pending. The node journals the run
// as ended (stopped before start) and reports it. A launch that arrives anyway finds the row and does not start it. It
// reports whether the run was unknown.
func (a *Agent) endUnlaunched(ctx context.Context, c proto.Command) bool {
	unlock := a.runLock(c.RunID)
	unlockObs := a.observeLock(c.RunID)
	if _, err := a.j.getRun(ctx, c.RunID); !errors.Is(err, sql.ErrNoRows) {
		unlockObs()
		unlock()
		return false
	}
	row := runRow{RunID: c.RunID, SpaceID: c.SpaceID, Generation: c.Generation, TerminalName: RunName(c.RunID), Desired: "running", State: proto.RunPending}
	if err := a.j.insertRun(ctx, row); err != nil {
		unlockObs()
		unlock()
		a.log.Error("journal run stopped before start", slog.String(obs.FieldRunID, c.RunID), obs.Err(err))
		return true
	}
	row.Desired, row.State, row.Reason = "stopped", proto.RunExited, "stopped before start"
	_ = a.j.updateRun(ctx, row)
	unlockObs()
	unlock()
	a.report(ctx, row)
	return true
}

// stop ends a run: interrupt, then kill if still live after grace; or kill at once.
func (a *Agent) stop(ctx context.Context, runID, mode string, grace time.Duration, reason string) {
	// Under the run's lock: a launch about to start the run either sees this stop, or has started and recorded it.
	unlock := a.runLock(runID)
	// Also under the observe lock (always taken inside the run's lock): every write that ends a run excludes an
	// observe's read-then-write, which reconcile's found-program branch calls without the run's lock.
	unlockObs := a.observeLock(runID)
	row, err := a.j.getRun(ctx, runID)
	if err != nil {
		unlockObs()
		unlock()
		return
	}
	row.Desired = "stopped"
	if ended(row.State) {
		_ = a.j.updateRun(ctx, row)
		unlockObs()
		unlock()
		a.report(ctx, row)
		return
	}
	if row.TerminalID == "" {
		if _, waiting := a.preStart.Load(runID); row.State == proto.RunStarting && !waiting {
			// The start was made and nothing said whether the program runs: a launch gives up its lock in this state only
			// when the agent stops (or died). Keep the row unended so the next reconcile finds the program or marks the
			// run lost.
			_ = a.j.updateRun(ctx, row)
			unlockObs()
			unlock()
			return
		}
		if !a.launchRunning(runID) { // a launch of this agent clears up after itself
			a.clearNeverStarted(row)
		}
		row.State, row.Reason = proto.RunExited, "stopped before start"
		_ = a.j.updateRun(ctx, row)
		unlockObs()
		unlock()
		a.report(ctx, row)
		// ensureGuard may have started the space's guard for this launch; nothing else will retire it now.
		a.runEndHooks(ctx, row, false)
		return
	}
	row.State = proto.RunStopping
	_ = a.j.updateRun(ctx, row)
	unlockObs()
	unlock()
	a.report(ctx, row)
	if mode != "kill" && row.Kind != proto.KindInquiry { // no key is ever sent to an inquiry run's terminal (ADR-0130)
		a.interruptCore(ctx, row.TerminalID)
		if grace <= 0 {
			grace = 15 * time.Second
		}
		deadline := time.Now().Add(grace)
		for time.Now().Before(deadline) {
			p, err := a.getCore(ctx, row.TerminalID)
			if err != nil || p.State == runner.StateFinished {
				break
			}
			time.Sleep(250 * time.Millisecond)
		}
	}
	// A core that is away does not end the stop: the program may still run, so the kill waits for the core to come back.
	p, err := a.getCore(ctx, row.TerminalID)
	if err == nil && p.State == runner.StateLive {
		err = a.killCore(ctx, row.TerminalID)
		if err != nil {
			a.log.Warn("kill", slog.String(obs.FieldRunID, runID), obs.Err(err))
		}
	}
	if errors.Is(err, runner.ErrUnavailable) {
		a.log.Warn("the agent stops before herdr-core could end the run; central or the lease guard ends it", slog.String(obs.FieldRunID, runID))
		return
	}
	a.log.Info("run stopped", slog.String(obs.FieldRunID, runID), slog.String("reason", reason))
	// The finished event (monitor) records the final state; record it here too in case events are delayed.
	if p, err := a.getCore(ctx, row.TerminalID); err == nil {
		row, _ = a.j.getRun(ctx, runID)
		a.observe(ctx, row, *p, false)
	}
}

func (a *Agent) stopSpaceRuns(ctx context.Context, spaceID string, match func(runRow) bool, mode, reason string) {
	runs, err := a.j.runs(ctx, true)
	if err != nil {
		return
	}
	for _, r := range runs {
		if r.SpaceID == spaceID && match(r) {
			a.goTrack(func() { a.stop(context.WithoutCancel(ctx), r.RunID, mode, 15*time.Second, reason) })
		}
	}
}

// reconcileDesired applies central's desired state after (re)connection.
func (a *Agent) reconcileDesired(ctx context.Context, rec proto.Reconcile) {
	want := map[string]proto.DesiredRun{}
	for _, d := range rec.Runs {
		want[d.RunID] = d
	}
	a.setDesired(ctx, want)
	runs, err := a.j.runs(ctx, true)
	if err != nil {
		return
	}
	for _, r := range runs {
		d, ok := want[r.RunID]
		switch {
		case !ok:
			// Unknown to central (or already ended there): report; central fences and stops it if needed.
			a.report(ctx, r)
		case d.Desired == "stopped" || d.Generation != r.Generation:
			a.goTrack(func() { a.stop(context.WithoutCancel(ctx), r.RunID, "interrupt", 15*time.Second, "central reconcile") })
		default:
			a.report(ctx, r)
		}
	}
}

// launchInFlight marks runID's launch as running until the returned function is called.
func (a *Agent) launchInFlight(runID string) func() {
	a.mu.Lock()
	if a.launching == nil {
		a.launching = map[string]int{}
	}
	a.launching[runID]++
	a.mu.Unlock()
	return sync.OnceFunc(func() {
		a.mu.Lock()
		if a.launching[runID]--; a.launching[runID] <= 0 {
			delete(a.launching, runID)
		}
		a.mu.Unlock()
	})
}

func (a *Agent) launchRunning(runID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.launching[runID] > 0
}

// reconcileRunner re-reads every managed terminal and brings the journal up to date (startup, missed events). A live run
// terminal without a live run in the journal is stopped (stopOrphans).
func (a *Agent) reconcileRunner(ctx context.Context) error {
	procs, err := a.o.Runner.List(ctx, map[string]string{"spaceman.managed": "1"}, true)
	if err != nil {
		return err
	}
	byRun := map[string]runner.Process{}
	for _, p := range procs {
		if id := a.runOf(p); id != "" {
			byRun[id] = p
		}
	}
	runs, err := a.j.runs(ctx, true)
	if err != nil {
		return err
	}
	var programs []runner.Process
	defer func() { a.checkGuarded(ctx, programs...) }()
	for _, r := range runs {
		p, ok := byRun[r.RunID]
		if !ok {
			// The runner's list and the journal's runs were read at different moments, so a run that is not in the list
			// may have been launched in between. A launch in flight is not judged: its row is pending or starting until
			// the process is started and observed. A launch that has finished since is found by a fresh look at the
			// runner, taken after the launch is known to be over (its process is started before it leaves the set).
			if a.launchRunning(r.RunID) {
				continue
			}
			found, lerr := a.o.Runner.List(ctx, map[string]string{"spaceman.run": r.RunID}, true)
			if lerr != nil {
				return lerr
			}
			found = slices.DeleteFunc(found, func(p runner.Process) bool { return a.runOf(p) != r.RunID })
			if len(found) > 0 {
				p, ok = found[0], true
			}
			if fresh, err := a.j.getRun(ctx, r.RunID); err == nil {
				if ended(fresh.State) {
					continue
				}
				r = fresh
			}
		}
		switch {
		case ok:
			a.observe(ctx, r, p, r.TerminalID == "" || r.TerminalID != p.ID)
			programs = append(programs, p)
		case r.State == proto.RunPending:
			// Intent journaled but never started (crash before start): leave it for central's reconcile; a launch
			// re-delivery is a duplicate, so mark it failed rather than starting it silently. Re-checked and written
			// under the run's lock: a re-delivered launch or an observe may have moved the row since it was read.
			unlock := a.runLock(r.RunID)
			unlockObs := a.observeLock(r.RunID) // every write that ends a run takes it (runLock, then observeLock)
			fresh, gerr := a.j.getRun(ctx, r.RunID)
			if gerr != nil || fresh.State != proto.RunPending {
				unlockObs()
				unlock()
				continue
			}
			a.clearNeverStarted(fresh)
			fresh.State, fresh.Error = proto.RunFailed, errRestartedBeforeStart
			_ = a.j.updateRun(ctx, fresh)
			unlockObs()
			unlock()
			a.reportCurrent(ctx, fresh) // a core that comes back under a connected agent: no hello follows to tell central
			a.runEndHooks(ctx, fresh, false)
		default:
			unlock := a.runLock(r.RunID)
			fresh, gerr := a.j.getRun(ctx, r.RunID)
			if gerr != nil || ended(fresh.State) || fresh.TerminalID != r.TerminalID {
				unlock() // ended or relaunched meanwhile: whoever did it owns the row
				continue
			}
			// Also under the observe lock (always taken inside the run's lock), so an observe's end detection and this
			// write exclude each other.
			unlockObs := a.observeLock(r.RunID)
			if fresh, gerr = a.j.getRun(ctx, r.RunID); gerr != nil || ended(fresh.State) {
				unlockObs()
				unlock()
				continue
			}
			if fresh.TerminalID != "" {
				a.checkInquirySettings(ctx, fresh)
			}
			a.clearNeverStarted(fresh)
			fresh.State, fresh.Reason = proto.RunLost, "process not found in the runner"
			_ = a.j.updateRun(ctx, fresh)
			unlockObs()
			unlock()
			a.reportCurrent(ctx, fresh)
			a.runEndHooks(ctx, fresh, fresh.TerminalID != "") // a program that ran: its memory flush and final usage still matter
		}
	}
	a.stopOrphans(ctx, procs, runs)
	return nil
}

// monitor follows runner events to keep run states and statuses current (no polling). A subscription ends with its
// connection to the core; the next one starts with a snapshot, whose reconcile adopts the runs by their labels, catches up
// on what happened meanwhile and starts recorders that ended.
func (a *Agent) monitor(ctx context.Context) {
	for ctx.Err() == nil {
		evs, err := a.o.Runner.Subscribe(ctx, map[string]string{"spaceman.managed": "1"})
		if errors.Is(err, runner.ErrUnavailable) {
			// The runner logs the outage and reconnects by itself: follow soon after it is back.
			select {
			case <-ctx.Done():
				return
			case <-time.After(coreRetry):
			}
			continue
		}
		if err != nil {
			a.log.Warn("runner events", obs.Err(err))
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
			continue
		}
		for ev := range evs {
			a.handleEvent(ctx, ev)
			if h := a.eventHandled.Load(); h != nil {
				(*h)(ev)
			}
		}
	}
}

// handleEvent applies one runner event to the run states.
func (a *Agent) handleEvent(ctx context.Context, ev runner.Event) {
	switch ev.Kind {
	case "snapshot", "missed", "restarted", "lost":
		if err := a.reconcileRunner(ctx); err != nil {
			a.log.Warn("runner reconcile", obs.Err(err))
		}
		if ev.Kind == "snapshot" && a.snapshotReconciled != nil {
			a.snapshotReconciled()
		}
	case "size":
		// The recording notes every size change (an operator's resize, a takeover, a hold that closed), so
		// replay redraws at the size the output was drawn for (ADR-0075).
		if cols, rows, ok := runnerSize(ev.Data); ok && ev.TerminalID != "" {
			if row, err := a.j.runByTerminal(ctx, ev.TerminalID); err == nil {
				a.recordSize(row.RunID, cols, rows)
			}
		}
	case "finished", "status", "turn":
		if ev.TerminalID == "" {
			return
		}
		row, err := a.j.runByTerminal(ctx, ev.TerminalID)
		if err != nil {
			return
		}
		if p, err := a.o.Runner.Get(ctx, ev.TerminalID); err == nil {
			a.observe(ctx, row, *p, false)
		}
	}
}

// enforce stops runs once central has been gone longer than the lease plus grace (SM-NODE-007). It wakes only at the
// next deadline (one timer per node, not per space).
func (a *Agent) enforce(ctx context.Context) {
	for {
		next := time.Hour
		a.mu.Lock()
		connected := a.connected
		var expired []leaseRow
		for _, l := range a.leases {
			until := l.ExpiresAt.Add(l.Grace)
			if !connected {
				if !a.now().Before(until) {
					expired = append(expired, l)
				} else if d := until.Sub(a.now()); d < next {
					next = d
				}
			}
		}
		for _, l := range expired {
			delete(a.leases, l.SpaceID)
		}
		a.mu.Unlock()
		for _, l := range expired {
			a.log.Warn("lease expired without central; stopping the space's runs", slog.String(obs.FieldSpaceID, l.SpaceID), slog.String("policy", l.DisconnectPolicy))
			a.stopSpaceHolds(l.SpaceID)
			a.stopSpaceRuns(ctx, l.SpaceID, func(runRow) bool { return true }, l.DisconnectPolicy, "central unreachable beyond lease and grace")
		}
		select {
		case <-ctx.Done():
			return
		case <-a.wake:
		case <-time.After(next):
		}
	}
}

// helperBinary is the executable a run or lease guard started now calls back into.
func (a *Agent) helperBinary() (string, error) {
	if a.o.Helper != nil {
		return a.o.Helper()
	}
	return a.o.AgentBinary, nil
}

// ensureGuard returns the space's live lease-guard terminal, starting it if needed (ADR-0017).
func (a *Agent) ensureGuard(ctx context.Context, spaceID string) (string, error) {
	name := GuardName(spaceID)
	found, err := a.o.Runner.List(ctx, map[string]string{"spaceman.guard": spaceID}, true)
	if err != nil {
		return "", err
	}
	for _, p := range found {
		if p.State == runner.StateLive {
			return p.ID, nil
		}
		_ = a.o.Runner.Remove(ctx, p.ID)
	}
	helper, err := a.helperBinary()
	if err != nil {
		return "", err
	}
	p, err := a.o.Runner.Start(ctx, runner.Spec{Name: name, Argv: []string{helper, "lease-guard", "--lease-file", a.leaseFile(spaceID)},
		Cwd: a.o.DataDir, Labels: map[string]string{"spaceman.guard": spaceID}})
	if errors.Is(err, runner.ErrNameTaken) {
		if found, lerr := a.o.Runner.List(ctx, map[string]string{"spaceman.guard": spaceID}, false); lerr == nil && len(found) > 0 {
			return found[0].ID, nil
		}
	}
	if err != nil {
		return "", err
	}
	return p.ID, nil
}

// observeLock serializes observe's read of a run's previous row with its write (see observe). It is never held across a
// call that takes runLock.
func (a *Agent) observeLock(runID string) func() { return a.runLock("observe/" + runID) }

// runLock locks one run against a concurrent launch and stop (the launch's last check and start, the stop's state
// change) and returns its unlock. Entries are dropped when nobody holds or waits for them.
func (a *Agent) runLock(runID string) func() {
	a.mu.Lock()
	l := a.runLocks[runID]
	if l == nil {
		l = &refMutex{}
		a.runLocks[runID] = l
	}
	l.refs++
	a.mu.Unlock()
	l.mu.Lock()
	return sync.OnceFunc(func() {
		l.mu.Unlock()
		a.mu.Lock()
		if l.refs--; l.refs == 0 {
			delete(a.runLocks, runID)
		}
		a.mu.Unlock()
	})
}

// refMutex is a mutex with the number of its holders and waiters (runLock).
type refMutex struct {
	mu   sync.Mutex
	refs int
}

// guardLock returns the lock that serializes a space's lease guard.
func (a *Agent) guardLock(spaceID string) *sync.Mutex {
	a.mu.Lock()
	defer a.mu.Unlock()
	m := a.guardLocks[spaceID]
	if m == nil {
		m = &sync.Mutex{}
		a.guardLocks[spaceID] = m
	}
	return m
}

// retireGuard ends a space's lease guard once none of the space's runs is live on the node (ADR-0043, SM-ARCH-004): a
// space without runs keeps no process polling its lease file. The guard has nothing left to end, and the next launch
// starts a new one before its run.
func (a *Agent) retireGuard(ctx context.Context, spaceID string) {
	defer a.lockHeld(a.guardLock(spaceID), guardKey(spaceID), "guard retirement")()
	live, err := a.o.Runner.List(ctx, map[string]string{"spaceman.managed": "1", "spaceman.space": spaceID}, false)
	if err != nil || len(live) > 0 {
		return
	}
	guards, err := a.o.Runner.List(ctx, map[string]string{"spaceman.guard": spaceID}, true)
	if err != nil {
		return
	}
	for _, g := range guards {
		if g.State == runner.StateLive {
			if _, err := a.o.Runner.Kill(ctx, g.ID); err != nil {
				a.log.Warn("retire the lease guard", slog.String(obs.FieldSpaceID, spaceID), obs.Err(err))
				continue
			}
		}
		_ = a.o.Runner.Remove(ctx, g.ID)
	}
}

// passthroughEnv adds the configured harness.env_passthrough variables the agent has set to the launch's secret
// environment, which the launcher shim applies after scrubbing inherited variables (so CLAUDE_CODE_* names survive)
// and which herdr-core never persists. A name the launch already sets (Env or SecretEnv) keeps the agent's value.
func passthroughEnv(names []string, lookup func(string) (string, bool), l harness.Launch) map[string]string {
	out := maps.Clone(l.SecretEnv)
	for _, n := range names {
		if _, ok := l.Env[n]; ok {
			continue
		}
		if _, ok := out[n]; ok {
			continue
		}
		if v, ok := lookup(n); ok {
			if out == nil {
				out = map[string]string{}
			}
			out[n] = v
		}
	}
	return out
}

// SecretsFile is the per-run secret file read (and unlinked) by the launcher shim.
const SecretsFile = "secrets.json"

func writeSecrets(runDir string, env map[string]string, runToken string) error {
	all := map[string]string{}
	for k, v := range env {
		all[k] = v
	}
	if runToken != "" {
		all["SPACEMAN_RUN_TOKEN"] = runToken
	}
	if len(all) == 0 {
		return nil
	}
	return writeJSONFile(filepath.Join(runDir, SecretsFile), all)
}

func (a *Agent) startRecorder(ctx context.Context, row runRow) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.recorders[row.RunID]; ok || a.recordersStopped {
		return
	}
	rctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	rec := &recorder{cancel: cancel, sizes: make(chan [2]int, 16)}
	a.recorders[row.RunID] = rec
	a.recWG.Add(1) // under a.mu, with recordersStopped checked above: stopRecorders never Waits concurrently with an Add
	go func() {
		defer a.recWG.Done()
		defer func() {
			a.mu.Lock()
			if a.recorders[row.RunID] == rec {
				delete(a.recorders, row.RunID)
			}
			a.mu.Unlock()
			cancel()
		}()
		a.record(rctx, row, rec.sizes)
	}()
}

// spaceInstances lists the instance folders of a space (the names in <space>/instances), for the harness's rules that keep a
// run out of the other instances' folders (ADR-0068). A folder that can't be listed has none.
func spaceInstances(space string) []string {
	entries, err := os.ReadDir(filepath.Join(space, "instances"))
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if _, aside := asideID(e.Name()); e.IsDir() && !aside {
			out = append(out, e.Name())
		}
	}
	return out
}

// sendFailure names, for the log, why herdr-core failed an input that proto.RefusedSendFailed reports: a fixed name or the
// core's own error kind, never its message.
func sendFailure(err error) string {
	var core interface{ ErrorKind() string }
	switch {
	case errors.Is(err, runner.ErrNotFound):
		return "terminal_not_found"
	case errors.Is(err, runner.ErrFinished):
		return "terminal_finished"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.As(err, &core) && reErrorKind.MatchString(core.ErrorKind()):
		return "core:" + core.ErrorKind()
	}
	return "unknown"
}

var reErrorKind = regexp.MustCompile(`^[a-z_]{1,40}$`)

// inputRefused is why the node itself refuses an input: one of the fixed proto.Refused* texts.
type inputRefused string

func (r inputRefused) Error() string { return string(r) }

// typeInput types a run.input into the run's terminal unless something forbids it now. It is the one place that types for
// central, so nothing may wait between its checks and the send.
func (a *Agent) typeInput(ctx context.Context, r runRow, p proto.InputPayload) error {
	// Automated input is paused while an operator has taken over the terminal (SM-UI-004).
	if a.takenOver(r.RunID) {
		return inputRefused(proto.RefusedTakenOver)
	}
	gate := inputGate(p)
	if !p.Force {
		// A program found running at agent start may show a dialog nobody has seen yet: safe input waits, queued at central,
		// until its screen was read once. Asked before the flag: the first read sets the flag before it ends the wait, so
		// this order can't miss both.
		a.dialogAdoptUnlisted(r)
		unread := a.dialogUnread(r.RunID)
		// Safe input never goes into a dialog the run is flagged at (ADR-0102): it would answer it.
		if a.dialogBlocked(r.RunID) {
			return inputRefused(proto.RefusedDialog)
		}
		if unread {
			return inputRefused(proto.RefusedUnread)
		}
		if byHooks, takes := a.turnInput(r); byHooks {
			// The core knows no status to check, so the hooks decide, and only a run at its prompt takes input (ADR-0133).
			if !takes {
				return inputRefused(proto.RefusedBusy)
			}
			gate = runner.GateUnreported
		}
	}
	return a.o.Runner.Send(ctx, r.TerminalID, p.Text, gate)
}

// inputGate is how a run.input command is gated: forced input (an operator's) types at once, a notice waits for a
// program that takes it, and one marked Working may also be queued into a Claude Code turn (ADR-0110).
func inputGate(p proto.InputPayload) runner.Gate {
	switch {
	case p.Force:
		return runner.GateNone
	case p.Working:
		return runner.GateQueued
	}
	return runner.GateIdle
}
