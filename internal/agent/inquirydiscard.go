package agent

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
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
		if _, newest, ok := recordingTreeStat(dir); !ok || newest.After(cutoff) {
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
	a.ack(ctx, c, proto.AckAccepted, "")
	ctx = context.WithoutCancel(ctx)
	a.goTrack(func() {
		for _, id := range p.RunIDs {
			if ids.Valid(ids.Run, id) { // the ID becomes a path below
				a.discardInquiry(ctx, id, c.SpaceID)
			}
		}
		a.j.commandDone(ctx, c.CommandID, "done", "")
	})
}

// discardInquiry ends an inquiry run of the space if it still runs and deletes its folders and its recording.
func (a *Agent) discardInquiry(ctx context.Context, runID, spaceID string) {
	if r, err := a.j.getRun(ctx, runID); err == nil {
		if r.SpaceID != spaceID || r.Kind != proto.KindInquiry {
			return
		}
		if !ended(r.State) {
			a.stop(ctx, runID, "kill", 0, "the space was deleted")
		}
	}
	a.removeInquirySources(runID)
	a.discardRecording(runID)
	if err := os.RemoveAll(a.inquiryRoot(runID)); err != nil {
		a.log.Warn("inquiry folder removal", slog.String(obs.FieldRunID, runID), obs.Err(err))
	}
}
