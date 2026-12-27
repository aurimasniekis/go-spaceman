package fleet

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/recording"
)

// A node asking what central stores of an ended run (an empty chunk) leaves no writer open, and asking again opens
// nothing. A live run keeps its writer, and records that arrive for the ended one are stored.
func TestProbeOfEndedRunKeepsNoWriter(t *testing.T) {
	r := newRecordings(t.TempDir(), nil, nil, time.Now)
	t.Cleanup(r.Close)
	const run = "run_00000000000000000000000001"
	chunk := func(seqs ...uint64) proto.RecordingChunk {
		c := proto.RecordingChunk{RunID: run, Records: []json.RawMessage{}}
		for _, s := range seqs {
			b, _ := json.Marshal(recording.Record{Seq: s, Kind: recording.KindOut, Data: []byte("x")})
			c.Records = append(c.Records, b)
		}
		return c
	}
	apply := func(c proto.RecordingChunk, ended bool, want uint64, writers int) {
		t.Helper()
		seq, _, err := r.applyRun(1, c, false, ended)
		r.mu.Lock()
		defer r.mu.Unlock()
		if err != nil || seq != want || len(r.w) != writers {
			t.Fatalf("seq %d (%v), %d writers; want %d, %d", seq, err, len(r.w), want, writers)
		}
	}
	apply(chunk(1, 2), false, 2, 1)
	apply(chunk(), false, 2, 1)
	r.RunEnded(run)
	apply(chunk(), true, 2, 0)
	if r.ends[run] != 2 {
		t.Fatalf("cached %v", r.ends)
	}
	apply(chunk(), true, 2, 0)
	apply(chunk(3), true, 3, 1)
	if _, ok := r.ends[run]; ok {
		t.Fatal("the cache outlived the records that arrived")
	}
}
