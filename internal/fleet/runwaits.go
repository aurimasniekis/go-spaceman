package fleet

import (
	"context"
	"encoding/json"
	"strconv"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// RunWaits summarises the open event waits of a run's agent instance (ADR-0123 §9.1). It is derived on every read and
// stored nowhere: a run with no open wait has none.
type RunWaits struct {
	Open         int64      `json:"open" doc:"Open event waits of the run's agent instance"`
	NextDeadline *time.Time `json:"next_deadline,omitempty" doc:"The earliest timeout among them"`
	Label        string     `json:"label,omitempty" doc:"What the next wait to time out waits for, built from constrained fields only"`
}

// waitLabel names what a wait waits for from its constrained fields: the kind, the repository and the commit, pull request
// or run it is pinned to. Free text of the matcher (a subject, a note) never goes in.
func waitLabel(w db.EventWait) string {
	var m struct {
		HeadSHA     string `json:"head_sha"`
		PullRequest int64  `json:"pull_request"`
		RunID       int64  `json:"run_id"`
	}
	_ = json.Unmarshal([]byte(w.MatcherJson), &m)
	label := w.Kind
	if w.Repository != "" {
		label += " " + w.Repository
	}
	switch {
	case len(m.HeadSHA) >= 7:
		label += "@" + m.HeadSHA[:7]
	case m.PullRequest != 0:
		label += "#" + strconv.FormatInt(m.PullRequest, 10)
	case m.RunID != 0:
		label += " run " + strconv.FormatInt(m.RunID, 10)
	}
	return label
}

// runWaitsOf summarises one instance's open waits (nil for none).
func runWaitsOf(rows []db.EventWait) *RunWaits {
	if len(rows) == 0 {
		return nil
	}
	next := rows[0]
	for _, w := range rows[1:] {
		if w.Deadline < next.Deadline {
			next = w
		}
	}
	d := time.UnixMicro(next.Deadline).UTC()
	return &RunWaits{Open: int64(len(rows)), NextDeadline: &d, Label: waitLabel(next)}
}

// attachWaits sets Waits on one run. An ended run has none: its instance's open waits belong to the run now serving the
// instance, and an instance's waits are shown on its live run only.
func (svc *Service) attachWaits(ctx context.Context, r *Run) error {
	if r.InstanceID == "" || !Live(r.Observed) {
		return nil
	}
	rows, err := svc.s.R().ListOpenEventWaitsOfInstance(ctx, db.ListOpenEventWaitsOfInstanceParams{SpaceID: r.SpaceID, InstanceID: r.InstanceID})
	if err != nil {
		return err
	}
	r.Waits = runWaitsOf(rows)
	return nil
}

// attachWaitsOfSpace sets Waits on a space's runs with one read.
func (svc *Service) attachWaitsOfSpace(ctx context.Context, spaceID string, runs []*Run) error {
	rows, err := svc.s.R().ListOpenEventWaitsOfSpace(ctx, spaceID)
	if err != nil || len(rows) == 0 {
		return err
	}
	by := map[string][]db.EventWait{}
	for _, w := range rows {
		by[w.InstanceID] = append(by[w.InstanceID], w)
	}
	for _, r := range runs {
		if Live(r.Observed) {
			r.Waits = runWaitsOf(by[r.InstanceID])
		}
	}
	return nil
}
