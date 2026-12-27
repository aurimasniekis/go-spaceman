package agent

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// With a central that never answers, runs that start to write one after another are each held for seqKnownWait at most:
// one run's question is not waited for inside another's.
func TestUnansweredQuestionsDoNotAddUp(t *testing.T) {
	old := seqKnownWait
	seqKnownWait = time.Second
	t.Cleanup(func() { seqKnownWait = old })
	e := newShipEnv(t)
	runs := []string{"run_a", "run_b", "run_c"}
	for _, id := range runs {
		e.liveRun(id)
		e.add(id, 10)
	}
	var cut, mute atomic.Bool
	e.drop = func(proto.Envelope) bool { return cut.CompareAndSwap(true, false) }
	e.lose = func(c proto.RecordingChunk) bool { return mute.Load() && len(c.Records) == 0 }
	e.connect()
	for _, id := range runs {
		e.whole(id, 1, 10)
	}
	e.idle()

	mute.Store(true)
	e.reconnect(&cut)
	// A run starts to write every 600 ms, so each but the first starts while the one before is waited for.
	began, held, seq := map[string]time.Time{}, map[string]time.Duration{}, map[string]uint64{}
	started := 0
	next, give := time.After(0), time.After(10*time.Second)
	for len(held) < len(runs) {
		select {
		case <-next:
			id := runs[started]
			began[id] = time.Now()
			recs := e.add(id, 1)
			seq[id] = recs[0].Seq
			e.live(id, recs)
			if started++; started < len(runs) {
				next = time.After(600 * time.Millisecond)
			}
		case env := <-e.fc.msgs:
			e.apply(env)
			for id, at := range began {
				if _, ok := held[id]; !ok && e.top(id) >= seq[id] {
					held[id] = time.Since(at)
				}
			}
		case <-give:
			t.Fatalf("held %v", held)
		}
	}
	// One inside the other, the first run's output would be held until the last one's wait ended: 2.2 s.
	for _, id := range runs {
		if held[id] > 1700*time.Millisecond {
			t.Errorf("%s was held for %s, with a limit of %s", id, held[id], seqKnownWait)
		}
	}
}
