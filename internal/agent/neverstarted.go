package agent

import (
	"log/slog"
	"os"
	"path/filepath"

	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// removeSecrets removes a run's secrets file, and what an interrupted write of it left (writeJSONFile).
func (a *Agent) removeSecrets(runID string) {
	for _, name := range []string{SecretsFile, SecretsFile + ".tmp"} {
		if err := os.Remove(filepath.Join(a.runDir(runID), name)); err != nil && !os.IsNotExist(err) {
			a.log.Warn("a run's secrets file is not removed", slog.String(obs.FieldRunID, runID), slog.String("error", removeErrClass(err)))
		}
	}
}

// clearNeverStarted removes what a launch left behind when it did not get to clear up itself, for a run that the runner
// has no program of and that is about to be ended: an agent that stops in the middle of a launch runs none of its own
// clean-up. r is the journal's row from before that end.
//
// The secrets file goes in every case: without a program nothing reads it. An inquiry's folders go only when the start was
// certainly never asked for, which is when the row has no terminal and either is still pending or has no session: the
// write right before the start records the session. A run whose program may exist keeps its folders.
func (a *Agent) clearNeverStarted(r runRow) {
	a.removeSecrets(r.RunID)
	if r.Kind != proto.KindInquiry || r.TerminalID != "" || (r.State != proto.RunPending && r.SessionID != "") {
		return
	}
	root := a.inquiryRoot(r.RunID)
	if privateDir(filepath.Dir(root)) != nil { // never through a link put in its place
		return
	}
	if err := os.RemoveAll(root); err != nil {
		a.log.Warn("the folders of an inquiry run that never started are not removed", slog.String(obs.FieldRunID, r.RunID),
			slog.String("error", removeErrClass(err)))
	}
}
