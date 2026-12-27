package wsalive

import "testing"

func TestSilenceCountsOnlyUnansweredWaits(t *testing.T) {
	var q silence
	for i, c := range []struct {
		reading bool
		heard   uint64
		want    int
	}{
		{true, 1, 0}, {true, 1, 1}, {true, 1, 2},
		{true, 2, 0},                 // something arrived
		{true, 2, 1},                 //
		{false, 2, 0}, {false, 2, 0}, // a message is being handled and nothing is read
		{true, 2, 1},
	} {
		if got := q.tick(c.reading, c.heard); got != c.want {
			t.Fatalf("check %d: %d silent ticks, want %d", i, got, c.want)
		}
	}
}
