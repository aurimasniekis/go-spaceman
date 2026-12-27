package agent

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/runner"
)

// Pruning ended instances' folders (ADR-0126). Each launch without an instance ID creates spaces/<space>/instances/<id>,
// and nothing deleted those folders. One node-wide timer starts a pass every hour: it lists the instance folders of the
// spaces the node holds a lease of, leaves out the ones its own journal still needs, and asks central about the rest
// (instance.prune_check, protocol minor 21), since only central knows whether an instance may run again and which
// transcripts it holds. A folder is deleted only when central says so and the node's own checks agree, under the
// instance's lock, which a launch takes to journal its run. No answer, an older central or any doubt keeps it. So does a
// run whose program the runner still has live, whatever the journal says of the run, and a runner that can't answer
// keeps every folder. A live program of this agent that the journal ties to no instance keeps its space's folders.
//
// The runner lists only the programs of the core the node is connected to. After a core with another ID took over (another
// session or socket, say), the old core's programs may still run unlisted, so a run of another core keeps its folder
// unless that core reported its end, for as long as the journal keeps an ended run.
//
// A folder is first renamed to .pruned-<id> beside the others (one step, so a launch never meets a half-deleted folder),
// then deleted entry by entry on a thread with idle I/O priority, rate limited. Every step is relative to an open folder
// handle and no symbolic link is followed: a link is removed, never what it points at. A pass that is interrupted leaves
// .pruned- folders, which the next pass finishes. Only the instance folder goes: role memory, auto memory, worktrees,
// recordings and repositories live elsewhere.
//
// A folder that only a scheduled dream still holds is reduced instead: under the same lock, everything in it but the
// transcripts the dream may read is renamed into .reduced-<id> beside the others, laid out as in the instance folder, and
// deleted like a folder set aside. The transcripts are never touched, so a pass can stop anywhere: the next one deletes
// what was moved and moves the rest.

// InstancePruneOptions configure the deletion of ended instances' folders (agent configuration instance_retention).
type InstancePruneOptions struct {
	// Retention is how long after its last run ended an instance's folder is kept; 0 deletes nothing.
	Retention time.Duration
	// FirstDelay is the wait before the first pass; 0 is 10 minutes plus a random 0-10 minutes (tests shorten it).
	FirstDelay time.Duration
	// Interval is the time between two passes; 0 is an hour (tests shorten it).
	Interval time.Duration
}

const (
	// prunedPrefix marks an instance folder that was set aside for deletion.
	prunedPrefix = ".pruned-"
	// reducedPrefix marks what was taken out of an instance folder that keeps only its transcripts, for deletion.
	reducedPrefix = ".reduced-"
)

// asideID is the instance a folder set aside for deletion is of; ok is false for any other name.
func asideID(name string) (id string, ok bool) {
	if id, ok = strings.CutPrefix(name, prunedPrefix); ok {
		return id, true
	}
	return strings.CutPrefix(name, reducedPrefix)
}

// The pace of the prune. Variables for tests.
var (
	// instancePruneFolders bounds the folders one pass deletes or reduces: a backlog clears over several passes.
	instancePruneFolders = 50
	// instancePruneRate bounds the entries deleted per second.
	instancePruneRate = 500
	// instancePruneBudget bounds one pass.
	instancePruneBudget = 15 * time.Minute
	// instancePruneAnswer bounds the wait for central's verdict.
	instancePruneAnswer = 30 * time.Second
	// instancePruneRunnerWait bounds one question to the runner, which is asked under an instance's lock too.
	instancePruneRunnerWait = 10 * time.Second
)

// Why the node itself keeps a folder; central's reasons are proto.PruneKeep*.
const (
	keepPending   = "pending_upload" // a transcript upload, final usage report or dream position is unfinished
	keepRecording = "recording"      // a recording is not fully at central
	keepMemory    = "memory"         // role memory central has not acknowledged
	keepDream     = "dream"          // transcript bytes a scheduled dream has not read
	keepNoAnswer  = "no_answer"      // central did not answer for it
	keepLive      = "live_program"   // the runner has a live program of a run the journal ended
	keepNoRunner  = "no_runner"      // the runner or the journal can't say which programs are live
	keepUnmatched = "unmatched"      // a live program of this agent that no journaled instance accounts for
	keepOtherCore = "other_core"     // a run of another core, which never reported its end: its program may still run
	keepOther     = "other"
)

var centralKeepReasons = []string{proto.PruneKeepUnknown, proto.PruneKeepNotPlaced, proto.PruneKeepActive, proto.PruneKeepControl,
	proto.PruneKeepKB, proto.PruneKeepDreamer, proto.PruneKeepTask, proto.PruneKeepRecent, proto.PruneKeepUnsupported,
	proto.PruneKeepTranscript, proto.PruneKeepTruncated, proto.PruneKeepTooManyRuns, proto.PruneKeepError}

// instancePass is what one pass did.
type instancePass struct {
	folders int   // folders deleted
	reduced int   // folders kept for a dream that lost everything but their transcripts
	bytes   int64 // the sizes of the regular files deleted
	// reducedBytes is the part of bytes that came out of reduced folders.
	reducedBytes int64
	failed       int  // folders that could not be set aside or deleted completely
	capped       bool // more folders may be waiting: the pass stopped at its cap or budget
	kept         map[string]int
	skipped      string // why nothing was asked
}

func (a *Agent) instanceLock(instanceID string) func() { return a.runLock("instance/" + instanceID) }

// instancePruneLoop is the prune's one timer (SM-ARCH-004). Without a retention it does nothing at all.
func (a *Agent) instancePruneLoop(ctx context.Context) {
	o := a.o.InstancePrune
	if o == nil || o.Retention <= 0 {
		return
	}
	delay := o.FirstDelay
	if delay <= 0 {
		delay = 10*time.Minute + randDuration(10*time.Minute)
	}
	every := o.Interval
	if every <= 0 {
		every = time.Hour
	}
	t := time.NewTimer(delay)
	defer t.Stop()
	// Scratch folders removed since the last timed pass: the passes a removed worktree starts in between share its cap.
	scratch := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-a.pruneKick:
			a.pruneScratch(ctx, &scratch)
			continue
		case <-t.C:
		}
		scratch = 0
		a.pruneScratch(ctx, &scratch)
		a.pruneInstances(ctx)
		t.Reset(every)
	}
}

// kickPrune looks at the scratch folders again soon: a run's worktree was removed, so it may have ended for good.
func (a *Agent) kickPrune() {
	select {
	case a.pruneKick <- struct{}{}:
	default: // one is waiting already, or the prune is off
	}
}

// pruneInstances runs one pass and logs it.
func (a *Agent) pruneInstances(ctx context.Context) instancePass {
	p := instancePass{kept: map[string]int{}}
	if a.o.InstancePrune == nil || a.o.InstancePrune.Retention <= 0 {
		return p
	}
	start := time.Now()
	pctx, cancel := context.WithTimeout(ctx, instancePruneBudget)
	defer cancel()
	// A warning of an earlier pass goes once its program has, also when no folder is left to make anyone look.
	if a.unmatched.Load() {
		_, _, _ = a.liveInstances(pctx) // an error leaves the warning
	}
	spaces := a.pruneSpaces()
	// Each pass starts one space further, so that the spaces that come first don't use up the cap pass after pass.
	order := startAfter(slices.Sorted(maps.Keys(spaces)), a.pruneFirst)
	if len(order) > 0 {
		a.pruneFirst = order[0]
	}
	for _, id := range order {
		if pctx.Err() != nil {
			p.capped = true
			break
		}
		a.pruneSpaceInstances(pctx, id, spaces[id], &p)
	}
	attrs := []any{slog.Int("folders", p.folders), slog.Int("reduced", p.reduced), slog.Int64("bytes", p.bytes),
		slog.Int64("reduced_bytes", p.reducedBytes), slog.Any("kept", p.kept), slog.Int("failed", p.failed),
		slog.Bool("more", p.capped), slog.Duration("took", time.Since(start))}
	if p.skipped != "" {
		attrs = append(attrs, slog.String("not_asked", p.skipped))
	}
	a.log.Info("instance folders pruned", attrs...)
	return p
}

// startAfter turns the sorted IDs so that the first one after last comes first.
func startAfter(sorted []string, last string) []string {
	i, found := slices.BinarySearch(sorted, last)
	if found {
		i++
	}
	if i >= len(sorted) {
		i = 0
	}
	return append(slices.Clone(sorted[i:]), sorted[:i]...)
}

// pruneSpaces is the working folder of each space the node holds a valid lease of.
func (a *Agent) pruneSpaces() map[string]string {
	a.mu.Lock()
	defer a.mu.Unlock()
	spaces := map[string]string{}
	for id, l := range a.leases {
		if _, ok := a.leaseLocked(id, l.Generation); ok && validWorkdir(l.Workdir) {
			spaces[id] = l.Workdir
		}
	}
	return spaces
}

// pruneSpaceInstances prunes one space's instance folders.
func (a *Agent) pruneSpaceInstances(ctx context.Context, spaceID, workdir string, p *instancePass) {
	log := a.log.With(slog.String(obs.FieldSpaceID, spaceID))
	root, err := a.openInstances(workdir)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		p.failed++
		log.Warn("instance prune: the space's instances folder cannot be opened", obs.Err(err))
		return
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		p.failed++
		log.Warn("instance prune: the space's instances folder cannot be listed", obs.Err(err))
		return
	}
	var aside, found []string
	for _, e := range entries {
		id, set := asideID(e.Name())
		switch {
		case !e.IsDir() || !ids.Valid(ids.Instance, id): // IsDir is false for a symbolic link
		case set:
			aside = append(aside, e.Name())
		default:
			found = append(found, id)
		}
	}
	if len(aside)+len(found) == 0 {
		return
	}
	// The runner is asked before the journal is read: a launch journals its run before it starts the program.
	live, unmatched, err := a.liveInstances(ctx)
	if err != nil {
		p.kept[keepNoRunner] += len(aside) + len(found)
		log.Warn("instance prune: every folder kept, the live programs are not known", obs.Err(err))
		return
	}
	if len(unmatched) > 0 {
		p.kept[keepUnmatched] += len(aside) + len(found)
		for _, proc := range unmatched {
			log.Warn("instance prune: folders are kept, a live program belongs to no journaled instance",
				slog.String("run.id", a.startedRunID(proc)), slog.String("terminal.id", proc.ID))
		}
		return
	}
	runs, err := a.j.runs(ctx, false)
	if err != nil {
		p.failed++
		return
	}
	elsewhere := map[string]bool{} // instances with a run that may still be running on another core
	for _, r := range runs {
		if a.mayRunOnOtherCore(r.CoreID, r.Reason, r.ExitCode != nil, r.UpdatedAt) {
			elsewhere[r.InstanceID] = true
		}
	}
	// What an interrupted pass set aside is finished first: it was already decided. A program that may be live still
	// holds it back.
	aside = slices.DeleteFunc(aside, func(name string) bool {
		switch id, _ := asideID(name); {
		case live[id]:
			p.kept[keepLive]++
		case elsewhere[id]:
			p.kept[keepOtherCore]++
		default:
			return false
		}
		return true
	})
	a.deleteAside(ctx, log, root, aside, p)
	left := func() int { return instancePruneFolders - p.folders - p.reduced }
	cutoff := a.now().Add(-a.o.InstancePrune.Retention).UnixMicro()
	busy := map[string]string{}
	changed := map[string]int64{} // instance → the last change of its journaled runs
	for _, r := range runs {
		changed[r.InstanceID] = max(changed[r.InstanceID], r.UpdatedAt)
		switch {
		case !ended(r.State):
			busy[r.InstanceID] = proto.PruneKeepActive
		case r.UpdatedAt >= cutoff && busy[r.InstanceID] == "":
			busy[r.InstanceID] = proto.PruneKeepRecent
		}
	}
	onOtherCore := 0
	found = slices.DeleteFunc(found, func(id string) bool {
		if busy[id] == "" && !live[id] && elsewhere[id] {
			onOtherCore++
			busy[id] = keepOtherCore
		}
		if busy[id] == "" && live[id] {
			log.Warn("instance prune: folder kept, an ended run's program is still live", slog.String("instance.id", id))
			busy[id] = keepLive
		}
		if reason := busy[id]; reason != "" {
			p.kept[reason]++
			return true
		}
		return false
	})
	if onOtherCore > 0 {
		log.Warn("instance prune: folders kept, their runs were on another herdr-core that did not report their end; "+
			"stop any program still running there", slog.Int("folders", onOtherCore))
	}
	positions := map[string]map[string]int64{} // dream configuration → read positions
	for batch := range slices.Chunk(found, proto.InstancePruneMax) {
		if left() <= 0 || ctx.Err() != nil {
			p.capped = true
			return
		}
		verdicts, why := a.askInstancePrune(ctx, spaceID, batch, false)
		if why != "" {
			p.skipped = why
			p.kept[keepNoAnswer] += len(batch)
			continue
		}
		aside = aside[:0]
		for _, id := range batch {
			if len(aside) >= left() || ctx.Err() != nil {
				p.capped = true
				break
			}
			v, ok := verdicts[id]
			switch {
			case !ok:
				p.kept[keepNoAnswer]++
				continue
			case !v.Prune:
				if !slices.Contains(centralKeepReasons, v.Reason) {
					v.Reason = keepOther
				}
				p.kept[v.Reason]++
				continue
			case a.dreamStillHolds(ctx, root, a.dreamHeld, v, changed[id], positions):
				p.kept[keepDream]++
				continue
			}
			// Reductions get half of the cap, so that they never hold up every full deletion behind them.
			reducing := p.reduced
			for _, n := range aside {
				if strings.HasPrefix(n, reducedPrefix) {
					reducing++
				}
			}
			share := (instancePruneFolders + 1) / 2
			// One that waited for the share before needs no second look while the share is used up and the dream has still
			// not read it.
			if reducing >= share && a.dreamStillHolds(ctx, root, a.dreamWaits, v, changed[id], positions) {
				p.kept[keepDream]++
				p.capped = true
				continue
			}
			mayReduce := func() bool {
				ok := reducing < share
				p.capped = p.capped || !ok
				return ok
			}
			name, reason, err := a.setInstanceAside(ctx, root, spaceID, v, cutoff, positions, mayReduce)
			if name != "" {
				aside = append(aside, name)
			}
			switch {
			case err != nil:
				p.failed++
				log.Warn("instance prune: folder kept", slog.String("instance.id", id), slog.String("error", removeErrClass(err)))
			case reason != "":
				p.kept[reason]++
			}
		}
		a.deleteAside(ctx, log, root, aside, p)
	}
}

// liveInstances asks the runner which instances have a live program, by the journal's runs of its terminals, whatever
// state the journal gives them: a run wrongly marked lost keeps its folder. It fails when the runner or the journal
// can't answer. A program's labels can be changed while it lives, so this agent's programs are known by the run their
// command names (startedRun), and every terminal of the core is looked at. unmatched are this agent's live programs that
// no journaled instance accounts for: nothing trustworthy says which space such a program is in, so it holds back the
// folders of every space. A run label only ever adds an instance to keep.
func (a *Agent) liveInstances(ctx context.Context) (live map[string]bool, unmatched []runner.Process, err error) {
	ctx, cancel := context.WithTimeout(ctx, instancePruneRunnerWait)
	defer cancel()
	procs, err := a.o.Runner.List(ctx, nil, false)
	if err != nil {
		return nil, nil, err
	}
	live = map[string]bool{}
	for _, proc := range procs {
		if proc.State != runner.StateLive {
			continue
		}
		started, own := a.startedRun(proc)
		accounted := false
		for _, id := range []string{started, proc.Labels["spaceman.run"]} {
			if id == "" {
				continue
			}
			r, err := a.j.getRun(ctx, id)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, nil, err
			}
			if r.InstanceID != "" {
				live[r.InstanceID] = true
				accounted = accounted || id == started
			}
		}
		if own && !accounted { // another agent's program on a shared core holds nothing back
			unmatched = append(unmatched, proc)
		}
	}
	a.noteUnmatched(len(unmatched) > 0)
	return live, unmatched, nil
}

// unmatchedWarning is what people see of a node whose prune is held back by a program it can't account for.
const unmatchedWarning = "A running program that no run in the node's journal accounts for keeps ended instances' folders and " +
	"scratch folders from being removed. Stop it on the node; the agent's log names its terminal."

// noteUnmatched has the node's capabilities report, and no longer report, that the prune is held back.
func (a *Agent) noteUnmatched(held bool) {
	if a.unmatched.Swap(held) == held {
		return
	}
	select {
	case a.capsKick <- struct{}{}:
	default: // one is waiting already, and takes the newest state
	}
}

// mayRunOnOtherCore reports whether a journaled run's program may still run where the runner's list doesn't show it: it
// was started on another core than the one the node is connected to, and that core never reported it finished (an exit
// code, or one of herdr-core's reasons). That the current core doesn't list it proves nothing. A run is held this way no
// longer than the journal keeps an ended run, so a core that is gone for good doesn't keep its folders forever.
func (a *Agent) mayRunOnOtherCore(coreID, reason string, exited bool, updatedAt int64) bool {
	current := a.o.RunnerInfo.CoreID
	if current == "" || coreID == "" || coreID == current || exited {
		return false
	}
	switch reason {
	case "exited", "killed", "signaled", "server_stop", "host_shutdown", "holder_lost", "stopped_by_restart", endReasonLeaseExpired:
		return false
	}
	return updatedAt >= a.now().Add(-a.retention()).UnixMicro()
}

// openInstances opens spaces/<workdir>/instances, refusing a link at either level (openDir).
func (a *Agent) openInstances(workdir string) (*os.Root, error) {
	spaces, err := os.OpenRoot(filepath.Join(a.o.DataDir, "spaces"))
	if err != nil {
		return nil, err
	}
	defer spaces.Close()
	space, err := openDir(spaces, workdir, false)
	if err != nil {
		return nil, err
	}
	defer space.Close()
	return openDir(space, "instances", false)
}

// askInstancePrune asks central about instances of a space. why says why there is no verdict at all.
func (a *Agent) askInstancePrune(ctx context.Context, spaceID string, instances []string, scratch bool) (verdicts map[string]proto.InstanceVerdict, why string) {
	req := proto.InstancePruneCheck{CheckID: ids.New("ipc"), SpaceID: spaceID, Instances: instances, RetentionNS: int64(a.o.InstancePrune.Retention), Scratch: scratch}
	ch := make(chan proto.InstancePruneVerdict, 1)
	need := proto.MinorInstancePrune
	if scratch {
		need = proto.MinorScratchPrune
	}
	a.mu.Lock()
	conn, connected, minor := a.conn, a.connected, a.minor
	if connected && minor >= need {
		if a.pruneAsks == nil {
			a.pruneAsks = map[string]chan proto.InstancePruneVerdict{}
		}
		a.pruneAsks[req.CheckID] = ch
	}
	a.mu.Unlock()
	switch {
	case !connected:
		return nil, "central is not connected"
	case minor < need:
		return nil, "central is older than protocol minor " + strconv.Itoa(need)
	}
	defer func() {
		a.mu.Lock()
		delete(a.pruneAsks, req.CheckID)
		a.mu.Unlock()
	}()
	if err := a.sendOn(ctx, conn, proto.TypeInstancePruneCheck, req); err != nil {
		return nil, "the connection to central ended"
	}
	t := time.NewTimer(instancePruneAnswer)
	defer t.Stop()
	select {
	case v := <-ch:
		if v.SpaceID != spaceID {
			return nil, "central answered for another space"
		}
		out := map[string]proto.InstanceVerdict{}
		for _, i := range v.Instances {
			out[i.InstanceID] = i
		}
		return out, ""
	case <-t.C:
		return nil, "central did not answer in time"
	case <-ctx.Done():
		return nil, "the pass ended"
	}
}

// instancePruneVerdict hands central's answer to the pass that asked; one nobody waits for any more is dropped.
func (a *Agent) instancePruneVerdict(v proto.InstancePruneVerdict) {
	a.mu.Lock()
	ch := a.pruneAsks[v.CheckID]
	delete(a.pruneAsks, v.CheckID)
	a.mu.Unlock()
	if ch != nil {
		ch <- v
	}
}

// setInstanceAside checks an instance central lets go once more and renames its folder, both under the instance's lock:
// a launch of the instance journals its run under it, so either the run is seen here or the launch creates a new folder.
// A folder that only a dream holds is reduced to its transcripts instead (reduceInstance). It returns the name of the
// folder to delete now, if any, and why the instance's folder is kept ("" when it was set aside).
func (a *Agent) setInstanceAside(ctx context.Context, root *os.Root, spaceID string, v proto.InstanceVerdict, cutoff int64, positions map[string]map[string]int64, mayReduce func() bool) (aside, reason string, err error) {
	if a.beforeStage != nil {
		a.beforeStage(v.InstanceID)
	}
	defer a.instanceLock(v.InstanceID)()
	runs, pending, err := a.j.instanceUse(ctx, v.InstanceID)
	if err != nil {
		return "", "", err
	}
	changed := int64(0)
	for _, r := range runs {
		changed = max(changed, r.updatedAt)
		_, live := a.endPending.Load(r.id) // the row ended, its adopted program has not
		switch {
		case !ended(r.state) || live || a.launchRunning(r.id):
			return "", proto.PruneKeepActive, nil
		case r.updatedAt >= cutoff:
			return "", proto.PruneKeepRecent, nil
		case a.recordingPending(r.id):
			return "", keepRecording, nil
		case a.mayRunOnOtherCore(r.coreID, r.reason, r.exited, r.updatedAt):
			return "", keepOtherCore, nil
		}
	}
	if pending {
		return "", keepPending, nil
	}
	live, unmatched, err := a.liveInstances(ctx)
	if err != nil {
		return "", keepNoRunner, nil //nolint:nilerr // the runner's silence is a reason to keep, not a failed deletion
	}
	if len(unmatched) > 0 {
		return "", keepUnmatched, nil // the next pass logs the program
	}
	if live[v.InstanceID] {
		return "", keepLive, nil
	}
	if a.mem.unpublished(ctx, spaceID, v.InstanceID) {
		return "", keepMemory, nil
	}
	delete(a.dreamWaits, v.InstanceID)
	reason, unread, skip, err := a.transcriptsHeld(ctx, root, v, len(runs) > 0, positions)
	if err == nil {
		err = ctx.Err()
	}
	// Only a folder that is let go: what is too old for a dream to read is counted as skipped before it can vanish.
	if err == nil && (reason == "" || reason == keepDream) {
		err = a.j.skipUnread(ctx, v.Dreams, skip)
	}
	switch {
	case err != nil:
		return "", "", err
	case reason == keepDream && !mayReduce():
		if a.dreamWaits == nil {
			a.dreamWaits = map[string]dreamHold{}
		}
		a.dreamWaits[v.InstanceID] = dreamHold{unread: unread, changed: changed}
		return "", reason, nil // a later pass reduces it
	case reason == keepDream: // the only reason: everything else was checked first
		aside, err = a.reduceInstance(ctx, root, v.InstanceID)
		if err != nil {
			return aside, "", errors.New("not reduced to its transcripts completely: " + removeErrClass(err))
		}
		if a.dreamHeld == nil {
			a.dreamHeld = map[string]dreamHold{}
		}
		a.dreamHeld[v.InstanceID] = dreamHold{unread: unread, changed: changed}
		return aside, reason, nil
	case reason != "":
		return "", reason, nil
	}
	if err := root.Rename(v.InstanceID, prunedPrefix+v.InstanceID); err != nil {
		return "", "", err
	}
	return prunedPrefix + v.InstanceID, "", nil
}

// unreadFile is a transcript some dream has not read to its end: its path under instances/ and its size.
type unreadFile struct {
	path string
	size int64
}

// dreamHold is what a pass remembers of a folder it left with nothing but transcripts, so that the next passes don't walk
// it (and don't ask the runner, git and the journal about it) while the dream has not read that one transcript.
type dreamHold struct {
	unread  unreadFile
	changed int64 // the last change of the instance's journaled runs: a later run may have filled the folder again
}

// dreamStillHolds reports whether a folder an earlier pass noted in held (dreamHeld, dreamWaits) still waits for a dream.
// It can only keep a folder; when it is not sure, the full checks decide.
func (a *Agent) dreamStillHolds(ctx context.Context, root *os.Root, held map[string]dreamHold, v proto.InstanceVerdict, changed int64, positions map[string]map[string]int64) bool {
	h, ok := held[v.InstanceID]
	if !ok {
		return false
	}
	if changed != 0 && changed == h.changed && a.loadPositions(ctx, v.Dreams, positions) == nil && unreadBy(v.Dreams, positions, h.unread) {
		if fi, err := root.Lstat(filepath.FromSlash(h.unread.path)); err == nil && fi.Mode().IsRegular() && fi.Size() == h.unread.size && !a.expired(fi.ModTime(), v.DreamIntervalHours) {
			return true
		}
	}
	delete(held, v.InstanceID)
	return false
}

// loadPositions reads the read positions of the dreams that positions does not have yet.
func (a *Agent) loadPositions(ctx context.Context, dreams []string, positions map[string]map[string]int64) error {
	for _, d := range dreams {
		if positions[d] == nil {
			pos, err := a.j.dreamPositions(ctx, d)
			if err != nil {
				return err
			}
			positions[d] = pos
		}
	}
	return nil
}

// unreadBy reports whether one of the dreams has not read a transcript to its end.
func unreadBy(dreams []string, positions map[string]map[string]int64, f unreadFile) bool {
	return f.size > 0 && slices.ContainsFunc(dreams, func(d string) bool { return positions[d][filepath.FromSlash(f.path)] != f.size })
}

// reduceInstance takes everything out of an instance's folder but its transcripts: the regular .jsonl files under
// claude/projects, which stay where they are, and the folders they are in. The caller holds the instance's lock and has
// checked that nothing but a dream needs the folder. What goes is renamed into .reduced-<id>, whose name is returned when
// something was moved, also with an error: the rest then waits for the next pass. A folder that holds only transcripts is
// left as it is.
func (a *Agent) reduceInstance(ctx context.Context, root *os.Root, id string) (aside string, err error) {
	r := reducer{ctx: ctx, moved: a.reduceMoved, stage: func() (*os.Root, error) {
		if err := root.Mkdir(reducedPrefix+id, 0o700); err != nil {
			return nil, err // it exists when an earlier one could not be deleted: that comes first
		}
		aside = reducedPrefix + id
		return openDir(root, aside, false)
	}}
	defer r.close()
	if r.dev, r.mnt, err = folderMount(root); err != nil {
		return "", err
	}
	var dirs [3]*os.Root // <id>, <id>/claude, <id>/claude/projects
	parent := root
	for i, name := range []string{id, "claude", "projects"} {
		fi, err := parent.Lstat(name)
		if err != nil {
			return "", err
		}
		if dirs[i], err = openOwn(parent, name, fi, r.dev, r.mnt); err != nil {
			return "", err
		}
		defer dirs[i].Close()
		parent = dirs[i]
	}
	_, err = r.sift(dirs[2], true)
	err = errors.Join(err, r.moveAllBut(dirs[1], "projects", 1), r.moveAllBut(dirs[0], "claude", 0))
	return aside, err // read only now: the moves set it
}

// reducer moves what is not a transcript out of one instance's folder, through open folder handles.
type reducer struct {
	ctx      context.Context
	stage    func() (*os.Root, error) // creates the folder the entries go to
	to       [3]*os.Root              // it, its claude and its claude/projects; nil until something is moved
	dev, mnt uint64
	n        int
	moved    func(n int) // test hook: after the nth entry was moved
	// open replaces openOwn where sift looks into a folder (tests); nil is openOwn.
	open func(parent *os.Root, name string, fi fs.FileInfo, dev, mnt uint64) (*os.Root, error)
}

func (r *reducer) close() {
	for _, d := range r.to {
		if d != nil {
			_ = d.Close()
		}
	}
}

// sift moves everything but transcripts out of dir, a folder in claude/projects or that folder itself (top). A folder
// without a transcript anywhere below it is left for its parent to move whole. It reports whether dir has to stay.
func (r *reducer) sift(dir *os.Root, top bool) (stays bool, err error) {
	names, err := firstNames(dir, -1)
	if err != nil {
		return true, err
	}
	var loose []string
	var first error
	for _, name := range names {
		if err := r.ctx.Err(); err != nil {
			return true, err
		}
		fi, err := dir.Lstat(name)
		keep := false
		switch {
		case err != nil:
		case fi.IsDir():
			var sub *os.Root
			open := r.open
			if open == nil {
				open = openOwn
			}
			if sub, err = open(dir, name, fi, r.dev, r.mnt); err == nil {
				keep, err = r.sift(sub, false)
				_ = sub.Close()
			}
		default:
			keep = fi.Mode().IsRegular() && strings.HasSuffix(name, ".jsonl")
		}
		if err != nil && first == nil {
			first = err
		}
		if keep || err != nil {
			stays = true
		} else {
			loose = append(loose, name)
		}
	}
	if !stays && !top {
		return false, nil
	}
	for _, name := range loose {
		// Numbered, since entries of several folders come together there.
		if err := r.move(dir, name, 2, strconv.Itoa(r.n)); err != nil && first == nil {
			first = err
		}
	}
	return true, first
}

// moveAllBut moves every entry of dir but the folder keep, under its own name, so the disk usage scan counts it for what
// it was. In the order of their names: settings.json goes before the record of the keys SpaceMan owns in it
// (settings.json.spaceman-keys), so a launch after an interruption never meets settings without their record.
func (r *reducer) moveAllBut(dir *os.Root, keep string, level int) error {
	names, err := firstNames(dir, -1)
	if err != nil {
		return err
	}
	slices.Sort(names)
	var first error
	for _, name := range names {
		if name == keep {
			continue
		}
		if err := r.move(dir, name, level, name); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// move renames an entry into the folder set aside: level 0 is that folder, 1 its claude, 2 its claude/projects.
func (r *reducer) move(dir *os.Root, name string, level int, as string) error {
	if err := r.ctx.Err(); err != nil {
		return err
	}
	fi, err := dir.Lstat(name)
	if err != nil {
		return err
	}
	if fi.IsDir() { // moving a folder needs the right to write it; one on another mount stays
		d, err := openOwn(dir, name, fi, r.dev, r.mnt)
		if err != nil {
			return err
		}
		_ = d.Close()
	}
	if r.to[0] == nil {
		if r.to[0], err = r.stage(); err != nil {
			return err
		}
	}
	for i, sub := range []string{"claude", "projects"}[:level] {
		if r.to[i+1] == nil {
			if r.to[i+1], err = openDir(r.to[i], sub, true); err != nil {
				return err
			}
		}
	}
	if err := renameEntry(dir, name, r.to[level], as); err != nil {
		return err
	}
	r.n++
	if r.moved != nil {
		r.moved(r.n)
	}
	return nil
}

// transcriptsHeld checks the session files in an instance's folder: each Claude Code transcript must be one central
// stored whole and must not have grown since, its session must have no second transcript in another project folder
// (central names a session and a size, not which file it got), no Codex session may be there (they are never
// uploaded), and, while the journal has the instance's runs (a dream finds an instance's role there, dreamEvidence),
// every scheduled dream that reads the role must have read them to their end. It returns why the folder is kept, or "".
// keepDream, with a transcript some dream has not read, is returned only when every file was looked at and nothing else
// keeps the folder. A transcript some dream has not read that is too old (expired) holds nothing; those are returned
// in skip.
func (a *Agent) transcriptsHeld(ctx context.Context, root *os.Root, v proto.InstanceVerdict, journaled bool, positions map[string]map[string]int64) (reason string, unread unreadFile, skip []unreadFile, err error) {
	stored := map[string]int64{}
	for _, t := range v.Transcripts {
		stored[t.SessionID] = max(stored[t.SessionID], t.Bytes)
	}
	if journaled {
		if err := a.loadPositions(ctx, v.Dreams, positions); err != nil {
			return "", unread, nil, err
		}
	}
	seen := map[string]bool{} // sessions with a transcript in some project folder
	for _, sub := range [][2]string{{"claude", "projects"}, {"codex", "sessions"}} {
		dir := path.Join(v.InstanceID, sub[0], sub[1])
		there, err := plainDirs(root, v.InstanceID, sub[0], sub[1])
		if err != nil {
			return "", unread, nil, err
		}
		if !there {
			continue
		}
		// Through folder handles: a name need not be valid UTF-8, which the file system interface of root refuses.
		err = walkFolder(ctx, root, dir, func(name string, e fs.DirEntry) error {
			session, isLog := strings.CutSuffix(e.Name(), ".jsonl")
			if !e.Type().IsRegular() || !isLog {
				return nil
			}
			if sub[0] == "codex" {
				reason = proto.PruneKeepUnsupported
				return fs.SkipAll
			}
			fi, err := e.Info()
			if err != nil {
				return err
			}
			// projects/<folder>/<session>.jsonl is a session's transcript; deeper files are its subagents', which SpaceMan
			// does not upload (docs/LIMITATIONS.md).
			if strings.Count(strings.TrimPrefix(name, dir+"/"), "/") == 1 {
				size, ok := stored[session]
				again := seen[session]
				seen[session] = true
				if !ok || again || fi.Size() > size {
					reason = proto.PruneKeepTranscript
					return fs.SkipAll
				}
			}
			// Not the end of the walk: a later file may keep the folder whole.
			switch f := (unreadFile{name, fi.Size()}); {
			case !journaled || !unreadBy(v.Dreams, positions, f):
			case a.expired(fi.ModTime(), v.DreamIntervalHours):
				skip = append(skip, unreadFile{filepath.FromSlash(name), f.size})
			case unread.path == "":
				unread = f
			}
			return nil
		})
		if err != nil || reason != "" {
			return reason, unread, nil, err
		}
	}
	if unread.path != "" {
		return keepDream, unread, skip, nil
	}
	return "", unread, skip, nil
}

// walkFolder calls f for everything under the folder dir of root that is not a folder, in the order of the names, through
// open folder handles. No link is followed. f ends the walk without an error with fs.SkipAll.
func walkFolder(ctx context.Context, root *os.Root, dir string, f func(name string, e fs.DirEntry) error) error {
	if err := walkTree(ctx, root, dir, f); !errors.Is(err, fs.SkipAll) {
		return err
	}
	return nil
}

func walkTree(ctx context.Context, root *os.Root, dir string, f func(name string, e fs.DirEntry) error) error {
	entries, err := readFolder(root, dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := path.Join(dir, e.Name())
		if e.IsDir() { // false for a link
			err = walkTree(ctx, root, name, f)
		} else {
			err = f(name, e)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// readFolder lists a folder of root, sorted by name. Unlike fs.ReadDir it takes any name the file system has.
func readFolder(root *os.Root, name string) ([]fs.DirEntry, error) {
	d, err := root.Open(filepath.FromSlash(name))
	if err != nil {
		return nil, err
	}
	defer d.Close()
	entries, err := d.ReadDir(-1)
	slices.SortFunc(entries, func(x, y fs.DirEntry) int { return strings.Compare(x.Name(), y.Name()) })
	return entries, err
}

// plainDirs reports whether the folder elem[0]/elem[1]/… exists in root with every level a real folder. A level that is
// something else, a link for example, is an error: nobody can say what it stands for, so the instance is kept.
func plainDirs(root *os.Root, elem ...string) (bool, error) {
	for i := range elem {
		p := path.Join(elem[:i+1]...)
		fi, err := root.Lstat(filepath.FromSlash(p))
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if !fi.IsDir() {
			return false, errors.New("a session folder is not a plain folder")
		}
	}
	return true, nil
}

// unpublished reports whether an instance has role memory central has not acknowledged, in any role of the space: changes
// not checkpointed, commits not shared, or a shared history that is not at central's acknowledged head. What cannot be
// read counts as unpublished.
func (m *memManager) unpublished(ctx context.Context, spaceID, instance string) bool {
	roles, err := os.ReadDir(filepath.Join(m.root, spaceID))
	if err != nil {
		return !errors.Is(err, fs.ErrNotExist)
	}
	for _, e := range roles {
		role := e.Name()
		if !e.IsDir() || !validMemoryKey(spaceID, role, instance) {
			continue
		}
		inst := m.instance(spaceID, role, instance)
		if _, err := os.Lstat(inst); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil || m.git == nil {
			return true
		}
		head := m.git.RevParse(ctx, m.shared(spaceID, role), "refs/heads/main")
		st, err := m.a.j.memory(ctx, spaceID, role)
		if err != nil || head == "" || head != st.Acked {
			return true
		}
		if uncheckpointed, commits, ok := m.instanceStatus(ctx, inst, head); !ok || uncheckpointed+commits > 0 {
			return true
		}
	}
	return ctx.Err() != nil
}

type instanceRun struct {
	id, state, coreID, reason string
	exited                    bool // the journal has an exit code
	updatedAt                 int64
}

// instanceUse reads an instance's journaled runs and whether any of them has a transcript upload, a final usage report
// or dream positions that are not finished.
func (j *Journal) instanceUse(ctx context.Context, instanceID string) (runs []instanceRun, pending bool, err error) {
	rows, err := j.s.ReadDB().QueryContext(ctx, `SELECT run_id, state, core_id, reason, exit_code IS NOT NULL, updated_at,
		EXISTS (SELECT 1 FROM transcript_uploads t WHERE t.run_id = r.run_id AND t.done = 0)
		OR EXISTS (SELECT 1 FROM usage_finals u WHERE u.run_id = r.run_id AND u.acked = 0)
		OR EXISTS (SELECT 1 FROM dream_pending d WHERE d.run_id = r.run_id)
		FROM runs r WHERE instance_id = ?`, instanceID)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var r instanceRun
		var p bool
		if err := rows.Scan(&r.id, &r.state, &r.coreID, &r.reason, &r.exited, &r.updatedAt, &p); err != nil {
			return nil, false, err
		}
		runs, pending = append(runs, r), pending || p
	}
	return runs, pending, rows.Err()
}

// deleteAside deletes folders that were set aside, on a goroutine of its own locked to a low-priority thread (as the disk
// usage walk, walkOnLockedThread). It returns when they are gone, or ctx ended (the next pass goes on).
func (a *Agent) deleteAside(ctx context.Context, log *slog.Logger, root *os.Root, names []string, p *instancePass) {
	if len(names) == 0 {
		return
	}
	onIdleThread(func() {
		r := treeRemover{ctx: ctx, start: time.Now()}
		var err error
		if r.dev, r.mnt, err = folderMount(root); err != nil {
			p.failed += len(names)
			log.Warn("instance prune: the instances folder cannot be read", obs.Err(err))
			return
		}
		for _, name := range names {
			before := r.bytes
			err := r.remove(root, name)
			reduced := strings.HasPrefix(name, reducedPrefix)
			if reduced {
				p.reducedBytes += r.bytes - before
			}
			id, _ := asideID(name)
			switch {
			case err == nil && reduced:
				p.reduced++
			case err == nil:
				p.folders++
			case ctx.Err() != nil:
				p.capped = true
			default:
				p.failed++
				log.Warn("instance prune: a folder is not deleted completely; the next pass tries again",
					slog.String("instance.id", id), slog.String("error", removeErrClass(err)))
			}
		}
		p.bytes += r.bytes
	})
}

// onIdleThread runs f on a goroutine of its own, locked to a low-priority thread, and waits for it.
func onIdleThread(f func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		runtime.LockOSThread() // never unlocked: the thread ends with the goroutine
		_ = lowerThreadPriority()
		f()
	}()
	<-done
}

// removeErrClass describes an error of a check, a move or a deletion without a file name (an agent chose the names).
func removeErrClass(err error) string {
	switch {
	case errors.Is(err, errOtherMount):
		return errOtherMount.Error()
	case errors.Is(err, fs.ErrPermission):
		return "permission denied"
	}
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err.Error()
	}
	for _, known := range []error{context.Canceled, context.DeadlineExceeded, errors.ErrUnsupported} {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	return "could not be read or deleted"
}

var errOtherMount = errors.New("a folder in it is another file system or mount")

// treeRemover deletes folder trees through open folder handles.
type treeRemover struct {
	ctx      context.Context
	start    time.Time
	ops      int
	bytes    int64
	dev, mnt uint64
}

// remove deletes the entry name of parent, with everything in it when it is a folder. A symbolic link is removed as a
// link. A folder on another file system or mount is left alone, with the folders it is in. It goes on past an entry it
// cannot delete and returns the first error.
func (r *treeRemover) remove(parent *os.Root, name string) error {
	if err := r.pace(); err != nil {
		return err
	}
	fi, err := parent.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		if err := parent.Remove(name); err != nil {
			return err
		}
		if fi.Mode().IsRegular() {
			r.bytes += fi.Size()
		}
		return nil
	}
	if err := r.removeContents(parent, name, fi); err != nil {
		return err
	}
	return parent.Remove(name)
}

func (r *treeRemover) removeContents(parent *os.Root, name string, fi fs.FileInfo) error {
	dir, err := openOwn(parent, name, fi, r.dev, r.mnt)
	if err != nil {
		return err
	}
	defer dir.Close()
	// Deleting while listing may skip entries, so the folder is listed again until it is empty.
	for {
		names, err := firstNames(dir, 1000)
		if err != nil || len(names) == 0 {
			return err
		}
		var first error
		for _, n := range names {
			if err := r.remove(dir, n); err != nil {
				if r.ctx.Err() != nil {
					return err
				}
				if first == nil {
					first = err
				}
			}
		}
		if first != nil {
			return first
		}
	}
}

// openOwn opens the folder name of parent (openDir; fi is its Lstat) to change what is in it: it must be on the given
// mount, and it is made readable and writable when its program took that away.
func openOwn(parent *os.Root, name string, fi fs.FileInfo, dev, mnt uint64) (*os.Root, error) {
	const rwx = 0o700
	dir, err := openDir(parent, name, false)
	if errors.Is(err, fs.ErrPermission) { // a folder its program made unreadable
		if err := parent.Chmod(name, rwx); err != nil {
			return nil, err
		}
		dir, err = openDir(parent, name, false)
	}
	if err != nil {
		return nil, err
	}
	d, m, err := folderMount(dir)
	if err == nil && (d != dev || m != mnt) {
		err = errOtherMount
	}
	if err == nil && fi.Mode().Perm()&rwx != rwx { // a read-only folder (a module cache) refuses the removal of its entries
		err = dir.Chmod(".", rwx)
	}
	if err != nil {
		_ = dir.Close()
		return nil, err
	}
	return dir, nil
}

// firstNames lists up to n entries of a folder, all of them when n is negative.
func firstNames(dir *os.Root, n int) ([]string, error) {
	f, err := dir.Open(".")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	names, err := f.Readdirnames(n)
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return names, err
}

// pace counts one entry and keeps the deletion under instancePruneRate entries a second.
func (r *treeRemover) pace() error {
	r.ops++
	if r.ops%50 == 0 {
		if ahead := time.Duration(r.ops)*time.Second/time.Duration(instancePruneRate) - time.Since(r.start); ahead > 0 {
			t := time.NewTimer(ahead)
			defer t.Stop()
			select {
			case <-t.C:
			case <-r.ctx.Done():
			}
		}
	}
	return r.ctx.Err()
}
