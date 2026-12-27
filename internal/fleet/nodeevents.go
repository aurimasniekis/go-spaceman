package fleet

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/outbox"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// Node connection events (ADR-0108). A node whose agent stays disconnected for longer than Options.NodeOfflineGrace is
// reported once with fleet.node.disconnected; its next connection then publishes fleet.node.connected. A reconnect
// within the grace (an agent upgrade, a network blip) publishes nothing, and so does a routine reconnect that follows
// no report.
//
//   - Which connection counts. The grace starts in onDisconnect, only for the node's newest connection (the one whose
//     fleet.node_connect transaction ran last): a connection a newer one replaced starts nothing. Each wait remembers
//     that connection's sequence number, and the report's transaction checks that no newer connection has begun its
//     fleet.node_connect since (Hub.newest, which that transaction sets). Write transactions are serialized, so a
//     report and a reconnect cannot interleave: either the reconnect comes first (no report) or the report does (the
//     reconnect then publishes the recovery).
//   - Where it is kept. Waiting nodes are in memory (Hub.offline). Whether a node was reported is in the database
//     (nodes.offline_reported_at), set in the report's transaction with its outbox event and cleared with the
//     recovery's, so the pair stays consistent across a central restart.
//   - Central restart. The first deadline round after a start waits for every enrolled (active) node not yet reported,
//     as if it had disconnected at the start: one that does not connect within the grace is reported once. A node
//     reported before the restart is not reported again, and its next connection publishes the recovery. A node that does
//     not connect within that grace also has its runs marked unknown (SM-NODE-005), whether or not it is reported.
//   - Timing. There are no timers of the hub's own: the waits are one deadline of central's deadline loop
//     (NextNodeOffline and NodeOfflineDue), driven by Options.Clock. Hub.Shutdown drops the waits, a report never starts
//     after it, and a report in progress is connection work Shutdown waits for.
//   - Which nodes. Only active nodes are reported: a pending node never connected, and a disabled or revoked one was
//     taken out of service by an operator.
//
// The connection itself (the connected-nodes gauge) changes in Hub.run (fleet.node_connect, then registration) and in
// onDisconnect; these events only add the grace on top.

// nodeOfflineGrace is the default Options.NodeOfflineGrace.
const nodeOfflineGrace = 2 * time.Minute

// offlineWait is a node waiting out the grace: since when (the clock's reading), and the sequence number of the
// connection whose end started it (0: none of this process, a wait from central's start).
type offlineWait struct {
	since time.Time
	seq   uint64
}

// offlineStarted records that the node's newest connection (seq) ended and starts its grace. Called in onDisconnect's
// transaction, with h.mu held. Nothing starts once Shutdown began.
func (h *Hub) offlineStarted(nodeID string, seq uint64) {
	if h.stopped {
		return
	}
	h.offline[nodeID] = &offlineWait{since: h.svc.opts.Clock.Now(), seq: seq}
}

// offlineEnded stops the node's grace: a connection began its fleet.node_connect. Called with h.mu held.
func (h *Hub) offlineEnded(nodeID string) { delete(h.offline, nodeID) }

// nodeRecoveredTx publishes fleet.node.connected inside the node's fleet.node_connect transaction when the node was
// reported offline, and clears the report. prev is the node as it was before this connection was recorded.
func (svc *Service) nodeRecoveredTx(ctx context.Context, tx *store.Tx, prev db.Node) error {
	if !prev.OfflineReportedAt.Valid {
		return nil
	}
	if _, err := tx.Q.ClearNodeOfflineReported(ctx, prev.ID); err != nil {
		return err
	}
	if svc.opts.Outbox == nil {
		return nil
	}
	n, err := svc.outboxNode(ctx, tx.Q, prev)
	if err != nil {
		return err
	}
	_, err = svc.opts.Outbox.Enqueue(ctx, tx, outbox.Event{Payload: outbox.NodeConnected{Node: n, DisconnectedAt: offlineSince(prev),
		ConnectedAt: tx.Now.UTC()}, Correlation: prev.ID})
	return err
}

// NextNodeOffline returns when the earliest node wait ends (the zero time: none). Before the first round it is now:
// that round starts the waits of a central start.
func (svc *Service) NextNodeOffline(context.Context) (time.Time, error) {
	h := svc.hub
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stopped {
		return time.Time{}, nil
	}
	if !h.offlinePrimed {
		return svc.opts.Clock.Now(), nil
	}
	var next time.Time
	for _, w := range h.offline {
		if at := w.since.Add(svc.opts.NodeOfflineGrace); next.IsZero() || at.Before(next) {
			next = at
		}
	}
	return next, nil
}

// NodeOfflineDue reports the nodes whose wait ended and that are still disconnected, each in its own transaction, and
// returns how many it reported. Its first call starts the waits of a central start.
func (svc *Service) NodeOfflineDue(ctx context.Context) (int, error) {
	h := svc.hub
	h.mu.Lock()
	if h.stopped {
		h.mu.Unlock()
		return 0, nil
	}
	// The round is connection work: Shutdown waits for it before the store is closed. Added under h.mu while not
	// stopped, so it never races Shutdown's Wait.
	h.workAdd()
	primed := h.offlinePrimed
	h.mu.Unlock()
	defer h.workDone()
	if !primed {
		if err := svc.primeNodeOffline(ctx); err != nil {
			return 0, err
		}
	}
	now := svc.opts.Clock.Now()
	h.mu.Lock()
	due := map[string]*offlineWait{}
	for id, w := range h.offline {
		if !now.Before(w.since.Add(svc.opts.NodeOfflineGrace)) {
			due[id] = w
		}
	}
	h.mu.Unlock()
	n := 0
	var errs []error
	for id, w := range due {
		ok, err := svc.reportNodeOffline(ctx, id, w)
		if err != nil {
			errs = append(errs, err)
			continue // the wait stays: the next round tries again
		}
		if ok {
			n++
		}
	}
	return n, errors.Join(errs...)
}

// primeNodeOffline starts a wait for every node central waits for from its start (ListNodesAwaitedAtStart) that has had
// no connection in this process.
func (svc *Service) primeNodeOffline(ctx context.Context) error {
	ids, err := svc.s.R().ListNodesAwaitedAtStart(ctx)
	if err != nil {
		return err
	}
	h := svc.hub
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.offlinePrimed || h.stopped {
		return nil
	}
	for _, id := range ids {
		// A node that has begun a connection since the start has its own state (live, or a wait from its end).
		if _, seen := h.newest[id]; !seen && h.offline[id] == nil {
			h.offline[id] = &offlineWait{since: h.started, seq: 0}
		}
	}
	h.offlinePrimed = true
	return nil
}

// reportNodeOffline publishes fleet.node.disconnected for a node whose wait w ended, unless a newer connection began
// since, the node is no longer active or it was already reported. It reports whether it published. The wait is
// dropped once decided either way. A wait from central's start also marks the node's runs unknown, as the end of a
// connection does: central may have stopped without recording that end, and the node may never come back.
func (svc *Service) reportNodeOffline(ctx context.Context, nodeID string, w *offlineWait) (bool, error) {
	h := svc.hub
	published := false
	err := svc.s.W().TxNamed(ctx, "fleet.node_offline", func(tx *store.Tx) error {
		published = false
		h.mu.Lock()
		// Write transactions are serialized and fleet.node_connect sets newest in its own, so this agrees with it on
		// whether a newer connection began.
		current := h.offline[nodeID] == w && h.newest[nodeID] == w.seq && !h.stopped
		h.mu.Unlock()
		if !current {
			return nil
		}
		if w.seq == 0 {
			// Only the runs from before the start: one launched since waits for the node like any other.
			if _, err := tx.Q.MarkAbsentNodeRunsUnknown(ctx, db.MarkAbsentNodeRunsUnknownParams{Now: tx.NowMicros(), NodeID: nodeID,
				Started: h.started.UnixMicro()}); err != nil {
				return err
			}
		}
		node, err := tx.Q.GetNode(ctx, nodeID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		if node.State != "active" || node.OfflineReportedAt.Valid {
			return nil
		}
		if _, err := tx.Q.SetNodeOfflineReported(ctx, db.SetNodeOfflineReportedParams{Now: sql.NullInt64{Int64: tx.NowMicros(), Valid: true}, ID: nodeID}); err != nil {
			return err
		}
		published = true
		if svc.opts.Outbox == nil {
			return nil
		}
		n, err := svc.outboxNode(ctx, tx.Q, node)
		if err != nil {
			return err
		}
		_, err = svc.opts.Outbox.Enqueue(ctx, tx, outbox.Event{Payload: outbox.NodeDisconnected{Node: n, DisconnectedAt: offlineSince(node)}, Correlation: nodeID})
		return err
	})
	if err != nil {
		return false, err
	}
	h.mu.Lock()
	if h.offline[nodeID] == w {
		delete(h.offline, nodeID)
	}
	h.mu.Unlock()
	return published, nil
}

// outboxNode describes a node for its connection events: the spaces pinned to it, archived ones left out.
func (svc *Service) outboxNode(ctx context.Context, q *db.Queries, r db.Node) (outbox.Node, error) {
	n := outbox.Node{NodeID: r.ID, Name: r.Name, Labels: map[string]string{}, Spaces: []outbox.NodeSpace{}}
	_ = json.Unmarshal([]byte(r.LabelsJson), &n.Labels)
	if r.LastSeenAt.Valid {
		t := time.UnixMicro(r.LastSeenAt.Int64).UTC()
		n.LastSeenAt = &t
	}
	spaces, err := q.ListSpacesByNode(ctx, r.ID)
	if err != nil {
		return n, err
	}
	for _, sp := range spaces {
		if sp.State != "archived" {
			n.Spaces = append(n.Spaces, outbox.NodeSpace{SpaceID: sp.ID, Slug: sp.Slug})
		}
	}
	return n, nil
}

// offlineSince is when a node's outage began: the end of its last connection when central recorded one after that
// connection began, else (central stopped without recording the end) when it was last seen.
func offlineSince(r db.Node) time.Time {
	at := r.LastSeenAt
	if r.LastDisconnectAt.Valid && (!r.LastConnectAt.Valid || r.LastDisconnectAt.Int64 >= r.LastConnectAt.Int64) {
		at = r.LastDisconnectAt
	}
	if !at.Valid {
		return time.Time{}
	}
	return time.UnixMicro(at.Int64).UTC()
}
