package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/runner"
)

// What an inquiry run leaves on a node holds its inquiry's text: the run's folder (the configuration folder with the
// transcript, and under home the MCP logs the program writes to its cache folder) and the run's recording. The node
// deletes them itself, so also when it cannot reach central or lost its journal (SM-INQ-020). The fetched sources go
// when the run ends (sweepInquirySources).

// inquiryKeep is how long after its last change a node keeps what an inquiry run left.
const inquiryKeep = 30 * 24 * time.Hour

// sweepInquiries deletes what inquiry runs left that nothing has changed for inquiryKeep. A run that has not ended
// keeps everything.
func (a *Agent) sweepInquiries(ctx context.Context) {
	rows, err := a.j.runs(ctx, false)
	if err != nil {
		return
	}
	cutoff := a.now().Add(-inquiryKeep)
	live := map[string]bool{}
	for _, r := range rows {
		switch {
		case !ended(r.State):
			live[a.inquiryRoot(r.RunID)] = true
		case r.Kind == proto.KindInquiry && r.UpdatedAt < cutoff.UnixMicro():
			a.discardRecording(r.RunID)
		}
	}
	base := filepath.Join(a.o.DataDir, "inquiries")
	folders, err := os.ReadDir(base)
	if err != nil {
		return
	}
	// A folder is named after a hash of its run. The runs folder says which run that was where the journal does not.
	owners := map[string]string{}
	if runs, err := os.ReadDir(filepath.Join(a.o.DataDir, "runs")); err == nil {
		for _, e := range runs {
			if ids.Valid(ids.Run, e.Name()) {
				owners[a.inquiryRoot(e.Name())] = e.Name()
			}
		}
	}
	n := 0
	for _, e := range folders {
		dir := filepath.Join(base, e.Name())
		if ctx.Err() != nil || !e.IsDir() || live[dir] { // IsDir is false for a symlink
			continue
		}
		_, newest, ok := recordingTreeStat(dir)
		if !ok {
			// Its text stays until somebody can read the folder again, so this is not left unsaid. Its name is a hash.
			a.log.Warn("inquiry folder not swept: it cannot be read", slog.String("folder", e.Name()))
			continue
		}
		if newest.After(cutoff) {
			continue
		}
		if id := owners[dir]; id != "" {
			a.discardRecording(id)
		}
		if err := os.RemoveAll(dir); err != nil {
			a.log.Warn("inquiry folder removal", obs.Err(err))
			continue
		}
		n++
	}
	if n > 0 {
		a.log.Info("inquiry folders removed", slog.Int("folders", n))
	}
}

// discardRecording deletes a run's recording, shipped or not: there is nothing left to ship after this.
func (a *Agent) discardRecording(runID string) {
	a.removeRecording(runID)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.recordingGone == nil {
		a.recordingGone = map[string]bool{}
	}
	a.recordingGone[runID] = true
}

// handleInquiryDiscard deletes what the inquiry runs of a purged space left here. It starts nothing, so it needs no
// lease, which a purged space no longer has. A repeat does the same again.
func (a *Agent) handleInquiryDiscard(ctx context.Context, c proto.Command) {
	var p proto.InquiryDiscardPayload
	if err := json.Unmarshal(c.Payload, &p); err != nil {
		a.j.commandDone(ctx, c.CommandID, "rejected", "bad inquiry discard payload")
		a.ack(ctx, c, proto.AckRejected, "bad inquiry discard payload")
		return
	}
	if _, running := a.discarding.LoadOrStore(c.CommandID, true); running {
		return // a re-send while the first one still works
	}
	ctx = context.WithoutCancel(ctx)
	// Answered only at the end: central keeps the command, and sends it again, until everything is gone.
	a.goTrack(func() {
		defer a.discarding.Delete(c.CommandID)
		failed := false
		for _, id := range p.RunIDs {
			if !ids.Valid(ids.Run, id) { // the ID becomes a path below
				continue
			}
			if err := a.discardInquiry(ctx, id, c.SpaceID); err != nil {
				a.log.Warn("inquiry discard", slog.String(obs.FieldRunID, id), obs.Err(err))
				failed = true
			}
		}
		if failed {
			a.ack(ctx, c, proto.AckRejected, proto.RefusedDiscardFailed)
			return
		}
		a.j.commandDone(ctx, c.CommandID, "done", "")
		a.ack(ctx, c, proto.AckAccepted, "")
	})
}

// discardInquiry ends an inquiry run of the space if it still runs and deletes its folders and its recording. It fails
// when something is left, or may be written again by a program that did not end.
func (a *Agent) discardInquiry(ctx context.Context, runID, spaceID string) error {
	r, err := a.j.getRun(ctx, runID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return err
	case r.SpaceID != spaceID || r.Kind != proto.KindInquiry:
		return nil
	case !ended(r.State):
		a.stop(ctx, runID, "kill", 0, "the space was deleted")
		if err := a.programEnded(ctx, runID); err != nil {
			return err // its folders stay: removing them under a live program would not last
		}
	}
	a.removeInquirySources(runID)
	a.discardRecording(runID)
	if err := os.RemoveAll(a.inquiryRoot(runID)); err != nil {
		return err
	}
	for _, p := range []string{a.inquiryRoot(runID), a.inquirySources(runID), a.RecordingDir(runID)} {
		if _, err := os.Lstat(p); !errors.Is(err, fs.ErrNotExist) {
			return errors.New("a folder of the run is left")
		}
	}
	return nil
}

// programEnded reports nil once a stopped run's program is known to have ended: a stop can return before that.
func (a *Agent) programEnded(ctx context.Context, runID string) error {
	r, err := a.j.getRun(ctx, runID)
	if err != nil || ended(r.State) {
		return err
	}
	if r.TerminalID == "" {
		return errors.New("the run's program may still be starting")
	}
	p, err := a.getCore(ctx, r.TerminalID)
	switch {
	case errors.Is(err, runner.ErrNotFound):
		return nil
	case err != nil:
		return err
	case p.State != runner.StateFinished:
		return errors.New("the run's program did not end")
	}
	return nil
}
