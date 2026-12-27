package fleet

import (
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/ids"
)

// A purged space leaves its recordings on the node, which asks about each of them at every start. Central has no row for
// them, so a warning each would name nothing and there can be hundreds: they are summed up per connection instead.
const (
	// unknownLogDelay is how long after the first such refusal the summary is logged: long enough to gather what a node
	// asks at its start, short enough to be read with it.
	unknownLogDelay = time.Minute
	// maxUnknownRuns and maxUnknownSpaces bound what one connection remembers and names of the IDs a node sent.
	maxUnknownRuns   = 10000
	maxUnknownSpaces = 20
)

// unknownRecordings are the runs without a row whose recording one connection was refused.
type unknownRecordings struct {
	mu sync.Mutex
	// seen are the runs already counted: a node below minor 19 is not told to stop and asks again and again.
	seen map[string]bool
	// count and spaces are what the next summary holds; badIDs counts its spaces the node named with no space ID, and
	// omitted those over maxUnknownSpaces.
	count, badIDs, omitted int
	spaces                 map[string]bool
	armed                  bool
}

// add counts a refused run and reports whether the caller is to arrange the delayed summary. The IDs are the node's
// word: only well-formed ones are kept.
func (u *unknownRecordings) add(runID, spaceID string) (arm bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if !ids.Valid(ids.Run, runID) {
		runID = ""
	}
	if u.seen[runID] || len(u.seen) >= maxUnknownRuns {
		return false
	}
	if u.seen == nil {
		u.seen, u.spaces = map[string]bool{}, map[string]bool{}
	}
	u.seen[runID] = true
	u.count++
	switch {
	case !ids.Valid(ids.Space, spaceID):
		u.badIDs++
	case u.spaces[spaceID]:
	case len(u.spaces) >= maxUnknownSpaces:
		u.omitted++
	default:
		u.spaces[spaceID] = true
	}
	arm, u.armed = !u.armed, true
	return arm
}

// flush logs what was counted since the last summary, if anything.
func (u *unknownRecordings) flush(log *slog.Logger) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.count == 0 {
		return
	}
	attrs := []any{slog.Int("runs", u.count), slog.Any("space_ids", slices.Sorted(maps.Keys(u.spaces)))}
	if u.omitted > 0 {
		attrs = append(attrs, slog.Int("runs_of_spaces_not_listed", u.omitted))
	}
	if u.badIDs > 0 {
		attrs = append(attrs, slog.Int("runs_with_malformed_space_id", u.badIDs))
	}
	log.Warn("recordings refused for runs central has no record of", attrs...)
	u.count, u.badIDs, u.omitted = 0, 0, 0
	clear(u.spaces)
}

// summarizeUnknown logs the connection's summary after the delay, unless the connection ends first: its end logs it.
func (h *Hub) summarizeUnknown(s *session) {
	delay := h.unknownDelay
	if delay == 0 {
		delay = unknownLogDelay
	}
	h.spawn(func() {
		t := time.NewTimer(delay)
		defer t.Stop()
		select {
		case <-s.done:
		case <-t.C:
			s.unknown.flush(s.log)
		}
	})
}
