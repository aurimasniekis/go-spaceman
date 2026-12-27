package agent

import (
	"context"
	"log/slog"
	"time"

	"github.com/coder/websocket"

	"github.com/aurimasniekis/go-spaceman/internal/wsalive"
)

// centralSilenceLimit is how long the agent waits on a connection that brings nothing before it reconnects. A connection
// that died silently (a cut network, a vanished proxy) would else count as connected until TCP gives up, about 15
// minutes, while the lease guard ends the runs after about three.
const centralSilenceLimit = time.Minute

// watchCentral closes conn once nothing has arrived on it for the silence limit while the agent was reading, which fails
// the read and reconnects. A connection quiet for a third of the limit is pinged: every central answers that while it
// reads, however long the heartbeat interval is. A busy one is left alone, so no ping queues behind a large message
// central is sending (an older central drops a connection it cannot answer a ping on within 5 s).
func (a *Agent) watchCentral(ctx context.Context, conn *websocket.Conn, alive *wsalive.Activity) {
	limit := a.o.CentralSilenceLimit
	ping := func(ticks int) {
		if ticks%(wsalive.Ticks/3) != 0 {
			return
		}
		a.goTrack(func() {
			pctx, cancel := context.WithTimeout(ctx, limit)
			defer cancel()
			// The pong is counted where it is read (OnPongReceived); a failed ping is the silence itself.
			_ = conn.Ping(pctx)
		})
	}
	if alive.Watch(ctx.Done(), limit, ping) {
		a.log.Warn("nothing received from central; reconnecting", slog.Duration("silent_for", limit))
		_ = conn.CloseNow()
	}
}
