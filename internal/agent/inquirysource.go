package agent

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/memory"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// The repositories of an inquiry run (ADR-0130, SM-INQ-010). The space's own clones are no source: agents can write
// there, their Git configuration and replaced objects included. Every run gets bare copies of its own, of one commit
// each, in its folder on the node, which its program has no tool to open. They are removed when the run ends.
//
// Reading takes objects of the pinned commit by their ID. There is no work tree, so there are no links to follow, no
// submodules to enter and nothing Git would run: no hook, filter or textconv.

const (
	inquirySourcesDir = "sources"
	sourceRef         = "refs/inquiry/source"

	// maxReadFile is the largest file that can be read. The fetch leaves larger ones out where the server can.
	maxReadFile = 1 << 20
	// maxTreeBytes and maxTreeEntries bound the list of a commit's files.
	maxTreeBytes = 64 << 20
)

// maxTreeEntries is a variable so that a test can lower it.
var maxTreeEntries = 200_000

// Limits of fetching a run's repositories, together. Variables so that tests can shorten them.
var (
	inquiryFetchLimit       = 4 * time.Minute
	maxInquirySources int64 = 1 << 30
	inquiryFetchCheck       = time.Second
)

var (
	errSourceTooBig  = errors.New("the repositories are larger than an inquiry may fetch")
	errFetchUnwanted = errors.New("the run ended while its repositories were fetched")
	errAgentStops    = errors.New("the agent stops")
)

func (a *Agent) inquirySources(runID string) string {
	return filepath.Join(a.runDir(runID), inquirySourcesDir)
}

// pinInquirySources fetches what a journaled inquiry run may read and has central pin it, before the run's program is
// started. The newest commit of a branch is looked up here, once; an inquiry that is pinned already keeps its commits.
// After an error nothing is left, and the run must not start: a repository could not be fetched, or it was not worth
// waiting for (the run was stopped, or the agent stops: errAgentStops). The error is for the log. It must not reach whoever
// asked, because it may say where a repository is.
func (a *Agent) pinInquirySources(ctx context.Context, runID, token string) (err error) {
	if !ids.Valid(ids.Run, runID) {
		return errors.New("malformed run ID")
	}
	a.sweepInquirySources(ctx)
	defer func() {
		if err == nil && a.runEnded(context.WithoutCancel(ctx), runID) {
			err = errFetchUnwanted
		}
		if err != nil {
			a.removeInquirySources(runID)
		}
	}()
	ctx, cancel := context.WithTimeoutCause(ctx, inquiryFetchLimit, fmt.Errorf("fetching took longer than %s", inquiryFetchLimit))
	defer cancel()
	g, err := newProjectGit()
	if err != nil {
		return err
	}
	res := a.callInquiry(ctx, proto.InquiryCall{RunID: runID, RunToken: token, Op: proto.InquirySources})
	if res.Error != "" {
		return errors.New(res.Error)
	}
	root := a.inquirySources(runID)
	if err := os.RemoveAll(root); err != nil {
		return err
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}
	ctx, stop := context.WithCancelCause(ctx)
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		a.watchFetch(ctx, runID, root, stop)
	}()
	// The watcher reads the folder, so it has ended before the folder is removed or the call returns.
	defer func() {
		stop(nil)
		<-watched
	}()
	pins := make([]proto.InquiryRev, 0, len(res.Sources))
	for _, s := range res.Sources {
		commit, err := g.fetchInquirySource(ctx, root, s)
		if ctx.Err() != nil {
			return context.Cause(ctx)
		} else if err != nil {
			return fmt.Errorf("repository %s: %w", s.Repository.ID, err)
		}
		pins = append(pins, proto.InquiryRev{RepositoryID: s.Repository.ID, Commit: commit})
	}
	if size, _, _ := recordingTreeStat(root); size > maxInquirySources {
		return errSourceTooBig
	}
	if res := a.callInquiry(ctx, proto.InquiryCall{RunID: runID, RunToken: token, Op: proto.InquiryPin, Pins: pins}); ctx.Err() != nil {
		return context.Cause(ctx)
	} else if res.Error != "" {
		return errors.New(res.Error)
	}
	return nil
}

// watchFetch stops the fetches once their folder is too big, the run has ended or the agent stops.
func (a *Agent) watchFetch(ctx context.Context, runID, root string, stop context.CancelCauseFunc) {
	t := time.NewTicker(inquiryFetchCheck)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if a.draining() {
				stop(errAgentStops)
				return
			}
			if a.runEnded(ctx, runID) {
				stop(errFetchUnwanted)
				return
			}
			if size, _, _ := recordingTreeStat(root); size > maxInquirySources {
				stop(errSourceTooBig)
				return
			}
		}
	}
}

// fetchInquirySource makes a repository's bare copy and returns the commit in it. It fetches from the configured URL with
// the authentication and host keys of an ordinary clone.
func (g *projectGit) fetchInquirySource(ctx context.Context, root string, s proto.InquirySource) (string, error) {
	r := s.Repository
	if !ids.Valid(ids.Repository, r.ID) {
		return "", errors.New("malformed repository ID")
	}
	if r.URL == "" {
		return "", errors.New("it has no URL to fetch from")
	}
	if err := proto.ValidateRepoURL(r.URL, true); err != nil {
		return "", fmt.Errorf("the URL %w", err)
	}
	if !validRef(s.Branch) {
		return "", errors.New("invalid branch")
	}
	auth, err := newRepoAuth(ctx, r)
	if err != nil {
		return "", err
	}
	defer auth.Close()
	commit := s.Commit
	if commit == "" {
		ref := "refs/heads/" + s.Branch
		out, err := g.lsRemote(ctx, auth.Env(), "--", r.URL, ref)
		if err != nil {
			return "", listingFailed(err, r.SSHKey != "")
		}
		for line := range strings.Lines(out) {
			if id, name, _ := strings.Cut(strings.TrimSpace(line), "\t"); name == ref {
				commit = id
			}
		}
	}
	if !memory.ValidCommit(commit) {
		return "", errors.New("the branch has no commit")
	}
	format := "sha1"
	if len(commit) == 64 {
		format = "sha256"
	}
	dir := filepath.Join(root, r.ID)
	if _, err := g.rawEnv(ctx, root, time.Minute, nil, "init", "--quiet", "--bare", "--template=", "--object-format="+format, "--", dir); err != nil {
		return "", err
	}
	if _, err := g.rawEnv(ctx, dir, inquiryFetchLimit, append([]string{"GIT_DIR=" + dir}, auth.Env()...), "fetch", "--quiet", "--depth=1", "--no-tags",
		"--no-write-fetch-head", "--no-auto-gc", "--filter=blob:limit="+strconv.Itoa(maxReadFile+1), "--", r.URL, "+"+commit+":"+sourceRef); err != nil {
		return "", sshError(err, r.SSHKey != "")
	}
	out, err := g.sourceCmd(ctx, dir, "rev-parse", "--verify", "--end-of-options", sourceRef+"^{commit}").Output()
	if err != nil || strings.TrimSpace(string(out)) != commit {
		return "", errors.New("the fetch did not bring the commit")
	}
	return commit, nil
}

func (a *Agent) removeInquirySources(runID string) {
	if !ids.Valid(ids.Run, runID) {
		return
	}
	var err error
	for range 10 {
		if err = os.RemoveAll(a.inquirySources(runID)); err == nil {
			return
		}
		time.Sleep(200 * time.Millisecond) // a helper of a stopped git may still be writing
	}
	a.log.Warn("inquiry sources removal", slog.String(obs.FieldRunID, runID), obs.Err(err))
}

// sweepInquirySources removes the copies of runs that ended or that the journal doesn't know: an agent that stopped
// before it could clean up left them.
func (a *Agent) sweepInquirySources(ctx context.Context) {
	entries, err := os.ReadDir(filepath.Join(a.o.DataDir, "runs"))
	if err != nil {
		return
	}
	for _, e := range entries {
		id := e.Name()
		if !e.IsDir() || !ids.Valid(ids.Run, id) {
			continue
		}
		if _, err := os.Lstat(a.inquirySources(id)); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if r, err := a.j.getRun(ctx, id); (err == nil && !ended(r.State)) || (err != nil && !errors.Is(err, sql.ErrNoRows)) {
			continue
		}
		a.removeInquirySources(id)
	}
}

// sourceCmd is a git command that reads a run's bare copy: with no configuration but the copy's own, no replaced
// objects, no pathspec magic and no fetching of what isn't there.
func (g *projectGit) sourceCmd(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, g.bin, append(append([]string{}, safeGitOpts...), args...)...) //nolint:gosec // fixed git subcommands; validated arguments
	cmd.Dir = dir
	cmd.Env = gitEnv("GIT_DIR="+dir, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_NO_REPLACE_OBJECTS=1", "GIT_LITERAL_PATHSPECS=1")
	memory.TermFirst(cmd)
	return cmd
}

type treeFile struct {
	path, blob string
}

// sourceFiles lists the regular files of a commit that are small enough to be read and that keep takes, in Git's order. A
// link or a submodule is no regular file.
func (g *projectGit) sourceFiles(ctx context.Context, dir, commit string, keep func(string) bool) ([]treeFile, error) {
	if !memory.ValidCommit(commit) {
		return nil, errors.New("not a commit ID")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := g.sourceCmd(ctx, dir, "ls-tree", "-r", "-l", "-z", "--full-tree", commit)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	var files []treeFile
	br := bufio.NewReader(io.LimitReader(out, maxTreeBytes+1))
	size, n := 0, 0
	for {
		rec, err := br.ReadString(0)
		if errors.Is(err, io.EOF) && rec == "" {
			break
		}
		if size, n = size+len(rec), n+1; err != nil || size > maxTreeBytes || n > maxTreeEntries {
			cancel()
			_ = cmd.Wait()
			return nil, errors.New("the list of files can't be read or is too long")
		}
		// "<mode> <type> <object> <size>\t<path>", the size padded, "-" or, for a file left out by the fetch, "BAD".
		meta, path, ok := strings.Cut(strings.TrimSuffix(rec, "\x00"), "\t")
		f := strings.Fields(meta)
		if !ok || len(f) != 4 || f[1] != "blob" || (f[0] != "100644" && f[0] != "100755") || !memory.ValidCommit(f[2]) {
			continue
		}
		if b, err := strconv.ParseInt(f[3], 10, 64); err != nil || b > maxReadFile || !keep(path) {
			continue
		}
		files = append(files, treeFile{path: path, blob: f[2]})
	}
	return files, cmd.Wait()
}

// readSources hands the contents of files to fn, in order, until it returns false. A file that isn't there has nil.
func (g *projectGit) readSources(ctx context.Context, dir string, files []treeFile, fn func(treeFile, []byte) bool) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := g.sourceCmd(ctx, dir, "cat-file", "--batch")
	var list bytes.Buffer
	for _, f := range files {
		list.WriteString(f.blob + "\n")
	}
	cmd.Stdin = &list
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	stop := func(err error) error {
		cancel()
		_ = cmd.Wait()
		return err
	}
	br := bufio.NewReader(out)
	for _, f := range files {
		head, err := br.ReadString('\n')
		if err != nil {
			return stop(err)
		}
		h := strings.Fields(head)
		if len(h) == 2 && h[0] == f.blob && h[1] == "missing" {
			if !fn(f, nil) {
				return stop(nil)
			}
			continue
		}
		if len(h) != 3 || h[0] != f.blob || h[1] != "blob" {
			return stop(errors.New("git answered with another object"))
		}
		n, err := strconv.Atoi(h[2])
		if err != nil || n < 0 || n > maxReadFile {
			return stop(errors.New("git answered with another size"))
		}
		b := make([]byte, n+1)
		if _, err := io.ReadFull(br, b); err != nil {
			return stop(err)
		}
		if !fn(f, b[:n]) {
			return stop(nil)
		}
	}
	return cmd.Wait()
}
