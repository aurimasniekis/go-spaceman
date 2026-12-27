package agent

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/harness"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// Removing the scratch folders of runs that ended for good (ADR-0126). Claude Code keeps one per session outside the
// instance folder, in <tmp>/claude-<uid>/<project key of the working folder>/<session>, and they grow to many gigabytes
// within days. The node journals a run's project folder at its launch and takes the session from the run's row, so only a
// folder SpaceMan can tie to a session it recorded is ever removed: everything else there, a person's own sessions
// included, stays.
//
// The same timer as the instance folders' prune starts a pass, hourly, and also after a worktree was removed. A session's
// folder goes when every journaled run of the session is of one instance and has ended, no program of the instance is
// live, central says that nothing of SpaceMan's will resume the instance, and either central says its work is over (the
// task is done or cancelled, or the last run is older than the retention) or the run's worktree is gone. It is renamed to
// .pruned-<session> first and then deleted like an instance folder, through open folder handles and without following a
// link; a pass that is interrupted leaves that name, which the next one finishes.

var (
	reScratchSession = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{7,63}$`)
	reScratchKey     = regexp.MustCompile(`^[A-Za-z0-9-]{1,240}$`)
)

// claudeScratchRoot is Claude Code's own folder in a temporary folder.
func claudeScratchRoot() string { return "claude-" + strconv.Itoa(os.Getuid()) }

// scratchDir is the project folder Claude Code keeps the scratch folders of a session in, for a run started in work with
// built: CLAUDE_CODE_TMPDIR as the run gets it (its profile's settings, else its environment), and /tmp without one, as
// Claude Code does. "" when that can't be told.
func scratchDir(p proto.LaunchPayload, built harness.Launch, work string) string {
	const name = "CLAUDE_CODE_TMPDIR"
	tmp := "/tmp"
	env, _ := p.ClaudeSettings["env"].(map[string]any)
	own, _ := env[name].(string)
	for _, v := range []string{built.Env[name], built.SecretEnv[name], own} {
		if v != "" {
			tmp = v
		}
	}
	if !filepath.IsAbs(tmp) || work == "" {
		return ""
	}
	// Claude Code resolves the folder's links (macOS: /tmp is /private/tmp); the prune then follows none.
	if real, err := filepath.EvalSymlinks(tmp); err == nil {
		tmp = real
	}
	return filepath.Join(tmp, claudeScratchRoot(), ClaudeProjectKey(work))
}

// openScratch opens a journaled project folder, refusing anything but <tmp>/claude-<uid>/<key> with no link on the way.
func openScratch(dir string) (*os.Root, error) {
	claude := filepath.Dir(dir)
	tmp, key := filepath.Dir(claude), filepath.Base(dir)
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || filepath.Base(claude) != claudeScratchRoot() || !reScratchKey.MatchString(key) {
		return nil, errors.New("not a Claude Code project folder")
	}
	// A missing folder is fs.ErrNotExist, also here: the node's own clean-up may have removed all of it.
	real, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		return nil, err
	}
	if real != tmp {
		return nil, errors.New("the temporary folder is now behind a link")
	}
	root, err := os.OpenRoot(tmp)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	uid, err := openDir(root, claudeScratchRoot(), false)
	if err != nil {
		return nil, err
	}
	defer uid.Close()
	// The temporary folder may be shared: another user could have made this folder first.
	switch fi, err := uid.Stat("."); {
	case err != nil:
		return nil, err
	case !ownScratch(fi):
		return nil, errors.New("the folder of Claude Code in the temporary folder is not this user's own")
	}
	return openDir(uid, key, false)
}

// ownScratch reports whether Claude Code's folder in the temporary folder is this user's and nobody else's to write.
func ownScratch(fi fs.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid() && fi.Mode().Perm()&0o022 == 0
}

// scratchRun is one journaled run of a session that may have a scratch folder.
type scratchRun struct {
	runID, spaceID, instanceID, session, state, coreID, reason, dir, work string
	exited                                                                bool
	updatedAt                                                             int64
}

// scratchRuns reads every journaled run of the sessions some run of which has a scratch folder; session "" is all of them.
func (j *Journal) scratchRuns(ctx context.Context, session string) ([]scratchRun, error) {
	rows, err := j.s.ReadDB().QueryContext(ctx, `SELECT run_id, space_id, instance_id, session_id, state, core_id, reason,
		exit_code IS NOT NULL, updated_at, scratch_dir, work_dir FROM runs
		WHERE session_id IN (SELECT session_id FROM runs WHERE scratch_dir != '' AND session_id != '') AND (? = '' OR session_id = ?)
		ORDER BY run_id`, session, session)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []scratchRun
	for rows.Next() {
		var r scratchRun
		if err := rows.Scan(&r.runID, &r.spaceID, &r.instanceID, &r.session, &r.state, &r.coreID, &r.reason, &r.exited, &r.updatedAt,
			&r.dir, &r.work); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// scratchFolder is one session's folder on disk and the runs that had the session.
type scratchFolder struct {
	dir, session string
	runs         []scratchRun
	aside        bool // set aside by an earlier pass
}

// instance is the one instance all the session's runs are of; "" when they are not of one, or of none.
func (f scratchFolder) instance() string {
	id := f.runs[0].instanceID
	for _, r := range f.runs {
		if r.instanceID != id || r.spaceID != f.runs[0].spaceID {
			return ""
		}
	}
	return id
}

// scratchFolders lists the recorded sessions of a space whose folder, or what is left of it after an interrupted
// deletion, is there.
func scratchFolders(runs []scratchRun, spaceID string, p *instancePass) []scratchFolder {
	sessions := map[string][]scratchRun{}
	for _, r := range runs {
		sessions[r.session] = append(sessions[r.session], r)
	}
	var out []scratchFolder
	for _, session := range slices.Sorted(maps.Keys(sessions)) {
		if !reScratchSession.MatchString(session) {
			continue
		}
		of := sessions[session]
		var dirs []string
		for _, r := range of {
			if r.dir != "" && r.spaceID == spaceID && !slices.Contains(dirs, r.dir) {
				dirs = append(dirs, r.dir)
			}
		}
		for _, dir := range dirs {
			key, err := openScratch(dir)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				p.kept[keepOther]++
				continue
			}
			for _, aside := range []bool{true, false} { // what was set aside is finished first
				name := session
				if aside {
					name = prunedPrefix + session
				}
				switch fi, err := key.Lstat(name); {
				case errors.Is(err, fs.ErrNotExist):
				case err != nil || !fi.IsDir(): // a link is not a session's folder
					p.kept[keepOther]++
				default:
					out = append(out, scratchFolder{dir: dir, session: session, runs: of, aside: aside})
				}
			}
			_ = key.Close()
		}
	}
	return out
}

// pruneScratch runs one pass over the scratch folders. removed counts the folders removed since the last timed pass,
// which instancePruneFolders bounds.
func (a *Agent) pruneScratch(ctx context.Context, removed *int) instancePass {
	p := instancePass{kept: map[string]int{}}
	if a.o.InstancePrune == nil || a.o.InstancePrune.Retention <= 0 {
		return p
	}
	start := time.Now()
	pctx, cancel := context.WithTimeout(ctx, instancePruneBudget)
	defer cancel()
	spaces := a.pruneSpaces()
	// Each pass starts one space further, as for the instance folders.
	order := startAfter(slices.Sorted(maps.Keys(spaces)), a.scratchFirst)
	if len(order) > 0 {
		a.scratchFirst = order[0]
	}
	for _, id := range order {
		if pctx.Err() != nil {
			p.capped = true
			break
		}
		a.pruneSpaceScratch(pctx, id, spaces[id], removed, &p)
	}
	if p.folders == 0 && p.failed == 0 && len(p.kept) == 0 {
		return p
	}
	attrs := []any{slog.Int("folders", p.folders), slog.Int64("bytes", p.bytes), slog.Any("kept", p.kept), slog.Int("failed", p.failed),
		slog.Bool("more", p.capped), slog.Duration("took", time.Since(start))}
	if p.skipped != "" {
		attrs = append(attrs, slog.String("not_asked", p.skipped))
	}
	a.log.Info("scratch folders pruned", attrs...)
	return p
}

// pruneSpaceScratch removes the scratch folders of one space's runs that ended for good.
func (a *Agent) pruneSpaceScratch(ctx context.Context, spaceID, workdir string, removed *int, p *instancePass) {
	log := a.log.With(slog.String(obs.FieldSpaceID, spaceID))
	runs, err := a.j.scratchRuns(ctx, "")
	if err != nil {
		p.failed++
		return
	}
	folders := scratchFolders(runs, spaceID, p)
	if len(folders) == 0 {
		return
	}
	live, unmatched, err := a.liveInstances(ctx)
	switch {
	case err != nil:
		p.kept[keepNoRunner] += len(folders)
		return
	case len(unmatched) > 0:
		p.kept[keepUnmatched] += len(folders)
		return
	}
	// What the node's own journal keeps is not asked about. What was set aside was decided, but a program that may be
	// live still holds it back.
	var ask []string
	folders = slices.DeleteFunc(folders, func(f scratchFolder) bool {
		id := f.instance()
		why := a.scratchInUse(f.runs, live)
		switch {
		case id == "":
			why = keepOther
		case why == "" && !f.aside:
			ask = append(ask, id)
		}
		if why == "" && f.aside {
			a.deleteScratch(ctx, log, f, p, removed)
		}
		if why != "" {
			p.kept[why]++
		}
		return why != "" || f.aside
	})
	slices.Sort(ask)
	verdicts := map[string]proto.InstanceVerdict{}
	for batch := range slices.Chunk(slices.Compact(ask), proto.InstancePruneMax) {
		got, why := a.askInstancePrune(ctx, spaceID, batch, true)
		if why != "" {
			p.skipped = why
		}
		maps.Copy(verdicts, got)
	}
	space, err := filepath.EvalSymlinks(a.spaceDir(workdir))
	if err != nil {
		space = "" // no worktree counts as gone
	}
	for _, f := range folders {
		if ctx.Err() != nil || *removed >= instancePruneFolders {
			p.capped = true
			return
		}
		v, ok := verdicts[f.instance()]
		switch {
		case !ok:
			p.kept[keepNoAnswer]++
		case !v.Prune:
			if !slices.Contains(centralKeepReasons, v.Reason) {
				v.Reason = keepOther
			}
			p.kept[v.Reason]++
		case !v.Final && !worktreesGone(space, f.runs):
			p.kept[proto.PruneKeepRecent]++
		default:
			aside, why, err := a.setScratchAside(ctx, spaceID, f)
			switch {
			case err != nil:
				p.failed++
				log.Warn("instance prune: a scratch folder is kept", slog.String("instance.id", f.instance()), slog.String("error", removeErrClass(err)))
			case why != "":
				p.kept[why]++
			case aside:
				f.aside = true
				a.deleteScratch(ctx, log, f, p, removed)
			}
		}
	}
}

// scratchInUse says why the journal still needs a session's folder, or "".
func (a *Agent) scratchInUse(runs []scratchRun, live map[string]bool) string {
	for _, r := range runs {
		_, adopted := a.endPending.Load(r.runID) // the row ended, its adopted program has not
		switch {
		case !ended(r.state) || adopted || a.launchRunning(r.runID):
			return proto.PruneKeepActive
		case live[r.instanceID]:
			return keepLive
		case a.mayRunOnOtherCore(r.coreID, r.reason, r.exited, r.updatedAt):
			return keepOtherCore
		}
	}
	return ""
}

// worktreesGone reports whether every working folder of the session's runs was in a worktree of the space that is not
// there any more. space is the space folder's real path.
func worktreesGone(space string, runs []scratchRun) bool {
	if space == "" {
		return false
	}
	trees := filepath.Join(space, "worktrees") + string(filepath.Separator)
	for _, r := range runs {
		rest, ok := strings.CutPrefix(r.work, trees)
		if !ok {
			return false
		}
		name, _, _ := strings.Cut(rest, string(filepath.Separator))
		if name == "" || name == "." || name == ".." {
			return false
		}
		if _, err := os.Lstat(trees + name); !errors.Is(err, fs.ErrNotExist) {
			return false
		}
	}
	return len(runs) > 0
}

// setScratchAside checks a session once more under its instance's lock, which a launch takes to journal its run, and
// renames its folder. why says why it is kept; neither an error nor why means there was nothing to do.
func (a *Agent) setScratchAside(ctx context.Context, spaceID string, f scratchFolder) (aside bool, why string, err error) {
	id := f.instance()
	defer a.instanceLock(id)()
	runs, err := a.j.scratchRuns(ctx, f.session)
	if err != nil {
		return false, "", err
	}
	now := scratchFolder{session: f.session, runs: runs}
	// A run that came since central was asked, a resume say, is not covered by its answer.
	if len(runs) != len(f.runs) || now.instance() != id {
		return false, proto.PruneKeepActive, nil
	}
	live, unmatched, err := a.liveInstances(ctx)
	switch {
	case err != nil:
		return false, keepNoRunner, nil //nolint:nilerr // the runner's silence is a reason to keep, not a failed deletion
	case len(unmatched) > 0:
		return false, keepUnmatched, nil
	}
	if why := a.scratchInUse(runs, live); why != "" {
		return false, why, nil
	}
	key, err := openScratch(f.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, "", nil
	}
	if err != nil {
		return false, "", err
	}
	defer key.Close()
	switch fi, err := key.Lstat(f.session); {
	case errors.Is(err, fs.ErrNotExist):
		return false, "", nil
	case err != nil:
		return false, "", err
	case !fi.IsDir():
		return false, keepOther, nil
	}
	if err := key.Rename(f.session, prunedPrefix+f.session); err != nil {
		return false, "", err
	}
	return true, "", nil
}

// deleteScratch deletes a session's folder that was set aside.
func (a *Agent) deleteScratch(ctx context.Context, log *slog.Logger, f scratchFolder, p *instancePass, removed *int) {
	if *removed >= instancePruneFolders {
		p.capped = true
		return
	}
	onIdleThread(func() {
		key, err := openScratch(f.dir)
		if errors.Is(err, fs.ErrNotExist) {
			return
		}
		r := treeRemover{ctx: ctx, start: time.Now()}
		if err == nil {
			defer key.Close()
			if r.dev, r.mnt, err = folderMount(key); err == nil {
				err = r.remove(key, prunedPrefix+f.session)
			}
		}
		p.bytes += r.bytes
		switch {
		case err == nil:
			p.folders++
			*removed++
		case ctx.Err() != nil:
			p.capped = true
		default:
			p.failed++
			log.Warn("instance prune: a scratch folder is not deleted completely; the next pass tries again",
				slog.String("instance.id", f.instance()), slog.String("error", removeErrClass(err)))
		}
	})
}
