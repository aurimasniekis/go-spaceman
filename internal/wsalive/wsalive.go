// Package wsalive notices a websocket peer that has gone silent without closing the connection: a vanished host or a
// cut network sends nothing, and nothing else would end the connection before TCP gives up. Central watches its nodes
// (internal/fleet) and the node agent watches central (internal/agent).
package wsalive

import (
	"context"
	"io"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// Ticks is how many times in its silence limit a connection is checked.
const Ticks = 18

// readChunk bounds one read of a message, so a large message on a slow link counts as heard while it arrives.
const readChunk = 4 << 10

// Activity is what a connection's reader has seen.
type Activity struct {
	// heard counts the parts received and reading is true while the reader waits for more.
	heard   atomic.Uint64
	reading atomic.Bool
}

// Heard counts a sign of life that is not part of a message (a pong).
func (a *Activity) Heard() { a.heard.Add(1) }

// ReadMessage reads one message, counting every part of it that arrives as a sign of life.
func (a *Activity) ReadMessage(ctx context.Context, conn *websocket.Conn) (websocket.MessageType, []byte, error) {
	a.reading.Store(true)
	defer a.reading.Store(false)
	typ, r, err := conn.Reader(ctx)
	if err != nil {
		return 0, nil, err
	}
	a.heard.Add(1)
	data, err := io.ReadAll(&heardReader{r: r, a: a})
	return typ, data, err
}

type heardReader struct {
	r io.Reader
	a *Activity
}

func (h *heardReader) Read(p []byte) (int, error) {
	// The library fills the whole slice before it returns.
	n, err := h.r.Read(p[:min(len(p), readChunk)])
	if n > 0 {
		h.a.heard.Add(1)
	}
	return n, err
}

// silence counts the checks in a row that found the reader waiting with nothing received since the last one. It counts
// checks, not elapsed time: a process that was itself stalled gets one check for the whole stall, and does not take its
// own pause for the peer's silence.
type silence struct {
	heard uint64
	ticks int
}

// tick records one check. While a message is being handled nothing is read, so the peer's bytes wait unseen and nothing
// is counted.
func (q *silence) tick(reading bool, heard uint64) int {
	if !reading || heard != q.heard {
		q.heard, q.ticks = heard, 0
	} else {
		q.ticks++
	}
	return q.ticks
}

// Watch checks the connection until done is closed, and reports true once it has been silent for limit (false: done).
// idle, when set, is called at every check that found it silent, with the number of such checks in a row.
func (a *Activity) Watch(done <-chan struct{}, limit time.Duration, idle func(ticks int)) bool {
	t := time.NewTicker(limit / Ticks)
	defer t.Stop()
	var q silence
	for {
		select {
		case <-done:
			return false
		case <-t.C:
		}
		switch n := q.tick(a.reading.Load(), a.heard.Load()); {
		case n >= Ticks:
			return true
		case n > 0 && idle != nil:
			idle(n)
		}
	}
}
