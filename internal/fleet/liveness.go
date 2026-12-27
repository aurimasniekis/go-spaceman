package fleet

import (
	"context"
	"io"
	"log/slog"
	"time"

	"github.com/coder/websocket"
)

// A node whose host vanishes without closing its connection (power loss, a cut network) sends nothing, and nothing else
// would end the connection before TCP keepalive or a proxy does. Central therefore closes a connection on which it has
// waited NodeSilenceLimit for bytes and received none. Agents send a heartbeat at the interval the welcome names (every
// released agent does), so a live one is heard at least that often.
const (
	// nodeSilenceHeartbeats is how many heartbeat intervals of silence close a connection.
	nodeSilenceHeartbeats = 6
	// nodeSilenceFloor keeps a short heartbeat interval from closing a node that is only busy or on a poor network.
	nodeSilenceFloor = 90 * time.Second
	// nodeSilenceTicks is how many times in NodeSilenceLimit the connection is checked.
	nodeSilenceTicks = 18
	// nodeReadChunk bounds one read of a message, so a large message on a slow link counts as heard while it arrives.
	nodeReadChunk = 4 << 10
)

// nodeSilenceLimit is how long a node's connection may stay silent with the given heartbeat interval.
func nodeSilenceLimit(heartbeat time.Duration) time.Duration {
	return max(nodeSilenceHeartbeats*heartbeat, nodeSilenceFloor)
}

// readMessage reads one message, counting every part of it that arrives as a sign of life.
func (s *session) readMessage(ctx context.Context) (websocket.MessageType, []byte, error) {
	s.reading.Store(true)
	defer s.reading.Store(false)
	typ, r, err := s.conn.Reader(ctx)
	if err != nil {
		return 0, nil, err
	}
	s.heard.Add(1)
	data, err := io.ReadAll(&heardReader{r: r, s: s})
	return typ, data, err
}

type heardReader struct {
	r io.Reader
	s *session
}

func (h *heardReader) Read(p []byte) (int, error) {
	// The library fills the whole slice before it returns.
	n, err := h.r.Read(p[:min(len(p), nodeReadChunk)])
	if n > 0 {
		h.s.heard.Add(1)
	}
	return n, err
}

// silence counts the checks in a row that found central waiting for the node with nothing received since the last one.
// It counts checks, not elapsed time: a central that was itself stalled gets one check for the whole stall, and does not
// take its own pause for the node's silence.
type silence struct {
	heard uint64
	ticks int
}

// tick records one check. While central handles a message it is not reading, so the node's bytes wait unseen and nothing
// is counted.
func (q *silence) tick(reading bool, heard uint64) int {
	if !reading || heard != q.heard {
		q.heard, q.ticks = heard, 0
	} else {
		q.ticks++
	}
	return q.ticks
}

// watchSilence closes the connection once it has been silent for NodeSilenceLimit.
func (h *Hub) watchSilence(s *session) {
	limit := h.svc.opts.NodeSilenceLimit
	t := time.NewTicker(limit / nodeSilenceTicks)
	defer t.Stop()
	var q silence
	for {
		select {
		case <-s.done:
			return
		case <-t.C:
		}
		if q.tick(s.reading.Load(), s.heard.Load()) >= nodeSilenceTicks {
			s.log.Info("nothing received from the node; closing the connection", slog.Duration("silent_for", limit))
			s.drop()
			return
		}
	}
}

// drop closes the connection without a closing handshake, which a silent peer would not answer.
func (s *session) drop() {
	s.once.Do(func() {
		close(s.done)
		_ = s.conn.CloseNow()
	})
}
