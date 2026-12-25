package agent

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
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

// InstancePruneOptions configure the deletion of ended instances' folders (agent configuration instance_retention).
type InstancePruneOptions struct {
	// Retention is how long after its last run ended an instance's folder is kept; 0 deletes nothing.
	Retention time.Duration
	// FirstDelay is the wait before the first pass; 0 is 10 minutes plus a random 0-10 minutes (tests shorten it).
	FirstDelay time.Duration
	// Interval is the time between two passes; 0 is an hour (tests shorten it).
	Interval time.Duration
}

// prunedPrefix marks an instance folder that was set aside for deletion.
const prunedPrefix = ".pruned-"

// The pace of the prune. Variables for tests.
var (
	// instancePruneFolders bounds the folders one pass deletes: a backlog clears over several passes.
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
	keepUnmatched = "unmatched"      // a live program of the space that no journaled instance accounts for
	keepOtherCore = "other_core"     // a run of another core, which never reported its end: its program may still run
	keepOther     = "other"
)

var centralKeepReasons = []string{proto.PruneKeepUnknown, proto.PruneKeepNotPlaced, proto.PruneKeepActive, proto.PruneKeepControl,
	proto.PruneKeepKB, proto.PruneKeepDreamer, proto.PruneKeepTask, proto.PruneKeepRecent, proto.PruneKeepUnsupported,
	proto.PruneKeepTranscript, proto.PruneKeepTruncated, proto.PruneKeepTooManyRuns, proto.PruneKeepError}

// instancePass is what one pass did.
type instancePass struct {
	folders int   // folders deleted
	bytes   int64 // the sizes of the regular files deleted
	failed  int   // folders that could not be set aside or deleted completely
	capped  bool  // more folders may be waiting: the pass stopped at its cap or budget
	kept    map[string]int
	skipped string // why nothing was asked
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
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		a.pruneInstances(ctx)
		t.Reset(every)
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
	a.mu.Lock()
	spaces := map[string]string{}
	for id, l := range a.leases {
		if _, ok := a.leaseLocked(id, l.Generation); ok && validWorkdir(l.Workdir) {
			spaces[id] = l.Workdir
		}
	}
	a.mu.Unlock()
	order := make([]string, 0, len(spaces))
	for id := range spaces {
		order = append(order, id)
	}
	slices.Sort(order)
	for _, id := range order {
		if pctx.Err() != nil {
			p.capped = true
			break
		}
		a.pruneSpaceInstances(pctx, id, spaces[id], &p)
	}
	attrs := []any{slog.Int("folders", p.folders), slog.Int64("bytes", p.bytes), slog.Any("kept", p.kept), slog.Int("failed", p.failed),
		slog.Bool("more", p.capped), slog.Duration("took", time.Since(start))}
	if p.skipped != "" {
		attrs = append(attrs, slog.String("not_asked", p.skipped))
	}
	a.log.Info("instance folders pruned", attrs...)
	return p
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
		id, pruned := strings.CutPrefix(e.Name(), prunedPrefix)
		switch {
		case !e.IsDir() || !ids.Valid(ids.Instance, id): // IsDir is false for a symbolic link
		case pruned:
			aside = append(aside, e.Name())
		default:
			found = append(found, id)
		}
	}
	if len(aside)+len(found) == 0 {
		return
	}
	// The runner is asked before the journal is read: a launch journals its run before it starts the program.
	live, unmatched, err := a.liveInstances(ctx, spaceID)
	if err != nil {
		p.kept[keepNoRunner] += len(aside) + len(found)
		log.Warn("instance prune: every folder kept, the live programs are not known", obs.Err(err))
		return
	}
	if len(unmatched) > 0 {
		p.kept[keepUnmatched] += len(aside) + len(found)
		for _, proc := range unmatched {
			log.Warn("instance prune: the space's folders are kept, a live program belongs to no journaled instance",
				slog.String("run.id", proc.Labels["spaceman.run"]), slog.String("terminal.id", proc.ID))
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
		switch id := strings.TrimPrefix(name, prunedPrefix); {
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
	left := func() int { return instancePruneFolders - p.folders }
	cutoff := a.now().Add(-a.o.InstancePrune.Retention).UnixMicro()
	busy := map[string]string{}
	for _, r := range runs {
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
		verdicts, why := a.askInstancePrune(ctx, spaceID, batch)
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
			}
			reason, err := a.setInstanceAside(ctx, root, spaceID, v, cutoff, positions)
			switch {
			case err != nil:
				p.failed++
				log.Warn("instance prune: folder kept", slog.String("instance.id", id), obs.Err(err))
			case reason != "":
				p.kept[reason]++
			default:
				aside = append(aside, prunedPrefix+id)
			}
		}
		a.deleteAside(ctx, log, root, aside, p)
	}
}

// liveInstances asks the runner which instances have a live program, by the journal's runs of its terminals, whatever
// state the journal gives them: a run wrongly marked lost keeps its folder. It fails when the runner or the journal
// can't answer. unmatched are this agent's live programs that no journaled instance accounts for and that may be of
// spaceID, by their space label; one without a readable label may be of any space.
func (a *Agent) liveInstances(ctx context.Context, spaceID string) (live map[string]bool, unmatched []runner.Process, err error) {
	ctx, cancel := context.WithTimeout(ctx, instancePruneRunnerWait)
	defer cancel()
	procs, err := a.o.Runner.List(ctx, map[string]string{"spaceman.managed": "1"}, false)
	if err != nil {
		return nil, nil, err
	}
	live = map[string]bool{}
	for _, proc := range procs {
		id := proc.Labels["spaceman.run"]
		if proc.State != runner.StateLive || id == "" {
			continue
		}
		r, err := a.j.getRun(ctx, id)
		switch space := proc.Labels["spaceman.space"]; {
		case err != nil && !errors.Is(err, sql.ErrNoRows):
			return nil, nil, err
		case r.InstanceID != "":
			live[r.InstanceID] = true
		case !a.ownsTerminal(proc, id): // another agent's program on a shared core holds nothing back
		case space == spaceID || !ids.Valid(ids.Space, space):
			unmatched = append(unmatched, proc)
		}
	}
	return live, unmatched, nil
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
	case "exited", "killed", "signaled", "server_stop", "host_shutdown", "holder_lost", "stopped_by_restart":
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
func (a *Agent) askInstancePrune(ctx context.Context, spaceID string, instances []string) (verdicts map[string]proto.InstanceVerdict, why string) {
	req := proto.InstancePruneCheck{CheckID: ids.New("ipc"), SpaceID: spaceID, Instances: instances, RetentionNS: int64(a.o.InstancePrune.Retention)}
	ch := make(chan proto.InstancePruneVerdict, 1)
	a.mu.Lock()
	conn, connected, minor := a.conn, a.connected, a.minor
	if connected && minor >= proto.MinorInstancePrune {
		if a.pruneAsks == nil {
			a.pruneAsks = map[string]chan proto.InstancePruneVerdict{}
		}
		a.pruneAsks[req.CheckID] = ch
	}
	a.mu.Unlock()
	switch {
	case !connected:
		return nil, "central is not connected"
	case minor < proto.MinorInstancePrune:
		return nil, "central is older than protocol minor 21"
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
// It returns why the folder is kept ("" when it was set aside).
func (a *Agent) setInstanceAside(ctx context.Context, root *os.Root, spaceID string, v proto.InstanceVerdict, cutoff int64, positions map[string]map[string]int64) (string, error) {
	if a.beforeStage != nil {
		a.beforeStage(v.InstanceID)
	}
	defer a.instanceLock(v.InstanceID)()
	runs, pending, err := a.j.instanceUse(ctx, v.InstanceID)
	if err != nil {
		return "", err
	}
	for _, r := range runs {
		_, live := a.endPending.Load(r.id) // the row ended, its adopted program has not
		switch {
		case !ended(r.state) || live || a.launchRunning(r.id):
			return proto.PruneKeepActive, nil
		case r.updatedAt >= cutoff:
			return proto.PruneKeepRecent, nil
		case a.recordingPending(r.id):
			return keepRecording, nil
		case a.mayRunOnOtherCore(r.coreID, r.reason, r.exited, r.updatedAt):
			return keepOtherCore, nil
		}
	}
	if pending {
		return keepPending, nil
	}
	live, unmatched, err := a.liveInstances(ctx, spaceID)
	if err != nil {
		return keepNoRunner, nil //nolint:nilerr // the runner's silence is a reason to keep, not a failed deletion
	}
	if len(unmatched) > 0 {
		return keepUnmatched, nil // the next pass logs the program
	}
	if live[v.InstanceID] {
		return keepLive, nil
	}
	if a.mem.unpublished(ctx, spaceID, v.InstanceID) {
		return keepMemory, nil
	}
	if reason, err := a.transcriptsHeld(ctx, root, v, len(runs) > 0, positions); err != nil || reason != "" {
		return reason, err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return "", root.Rename(v.InstanceID, prunedPrefix+v.InstanceID)
}

// transcriptsHeld checks the session files in an instance's folder: each Claude Code transcript must be one central
// stored whole and must not have grown since, its session must have no second transcript in another project folder
// (central names a session and a size, not which file it got), no Codex session may be there (they are never
// uploaded), and, while the journal has the instance's runs (a dream finds an instance's role there, dreamEvidence),
// every scheduled dream that reads the role must have read them to their end. It returns why the folder is kept, or "".
func (a *Agent) transcriptsHeld(ctx context.Context, root *os.Root, v proto.InstanceVerdict, journaled bool, positions map[string]map[string]int64) (string, error) {
	stored := map[string]int64{}
	for _, t := range v.Transcripts {
		stored[t.SessionID] = max(stored[t.SessionID], t.Bytes)
	}
	if journaled {
		for _, d := range v.Dreams {
			if positions[d] == nil {
				pos, err := a.j.dreamPositions(ctx, d)
				if err != nil {
					return "", err
				}
				positions[d] = pos
			}
		}
	}
	reason := ""
	seen := map[string]bool{} // sessions with a transcript in some project folder
	for _, sub := range [][2]string{{"claude", "projects"}, {"codex", "sessions"}} {
		dir := path.Join(v.InstanceID, sub[0], sub[1])
		there, err := plainDirs(root, v.InstanceID, sub[0], sub[1])
		if err != nil {
			return "", err
		}
		if !there {
			continue
		}
		err = fs.WalkDir(root.FS(), dir, func(name string, e fs.DirEntry, err error) error {
			if err == nil {
				err = ctx.Err()
			}
			if err != nil {
				return err
			}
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
			if journaled && fi.Size() > 0 {
				for _, d := range v.Dreams {
					if positions[d][filepath.FromSlash(name)] != fi.Size() {
						reason = keepDream
						return fs.SkipAll
					}
				}
			}
			return nil
		})
		if err != nil || reason != "" {
			return reason, err
		}
	}
	return "", nil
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
	done := make(chan struct{})
	go func() {
		defer close(done)
		runtime.LockOSThread() // never unlocked: the thread ends with the goroutine
		_ = lowerThreadPriority()
		r := treeRemover{ctx: ctx, start: time.Now()}
		var err error
		if r.dev, r.mnt, err = folderMount(root); err != nil {
			p.failed += len(names)
			log.Warn("instance prune: the instances folder cannot be read", obs.Err(err))
			return
		}
		for _, name := range names {
			switch err := r.remove(root, name); {
			case err == nil:
				p.folders++
			case ctx.Err() != nil:
				p.capped = true
			default:
				p.failed++
				log.Warn("instance prune: a folder is not deleted completely; the next pass tries again",
					slog.String("instance.id", strings.TrimPrefix(name, prunedPrefix)), slog.String("error", removeErrClass(err)))
			}
		}
		p.bytes += r.bytes
	}()
	<-done
}

// removeErrClass describes a deletion error without a file name (an agent chose the names).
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
	return "could not be deleted"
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
	const rwx = 0o700
	dir, err := openDir(parent, name, false)
	if errors.Is(err, fs.ErrPermission) { // a folder its program made unreadable
		if err := parent.Chmod(name, rwx); err != nil {
			return err
		}
		dir, err = openDir(parent, name, false)
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	if dev, mnt, err := folderMount(dir); err != nil {
		return err
	} else if dev != r.dev || mnt != r.mnt {
		return errOtherMount
	}
	if fi.Mode().Perm()&rwx != rwx { // a read-only folder (a module cache) refuses the removal of its entries
		if err := dir.Chmod(".", rwx); err != nil {
			return err
		}
	}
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
