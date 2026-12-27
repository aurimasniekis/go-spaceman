package fleet

import (
	"log/slog"
	"time"
)

// A node whose host vanishes without closing its connection (power loss, a cut network) sends nothing, and nothing else
// would end the connection before TCP keepalive or a proxy does. Central therefore closes a connection on which it has
// waited NodeSilenceLimit for bytes and received none (internal/wsalive). Agents send a heartbeat at the interval the
// welcome names (every released agent does), so a live one is heard at least that often.
const (
	// nodeSilenceHeartbeats is how many heartbeat intervals of silence close a connection.
	nodeSilenceHeartbeats = 6
	// nodeSilenceFloor keeps a short heartbeat interval from closing a node that is only busy or on a poor network.
	nodeSilenceFloor = 90 * time.Second
)

// nodeSilenceLimit is how long a node's connection may stay silent with the given heartbeat interval.
func nodeSilenceLimit(heartbeat time.Duration) time.Duration {
	return max(nodeSilenceHeartbeats*heartbeat, nodeSilenceFloor)
}

// watchSilence closes the connection once it has been silent for NodeSilenceLimit.
func (h *Hub) watchSilence(s *session) {
	limit := h.svc.opts.NodeSilenceLimit
	if s.alive.Watch(s.done, limit, nil) {
		s.log.Info("nothing received from the node; closing the connection", slog.Duration("silent_for", limit))
		s.drop()
	}
}

// drop closes the connection without a closing handshake, which a silent peer would not answer.
func (s *session) drop() {
	s.once.Do(func() {
		close(s.done)
		_ = s.conn.CloseNow()
	})
}
