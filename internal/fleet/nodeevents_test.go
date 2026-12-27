package fleet

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/outbox"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// nodeEnv is a hub served over HTTP with one enrolled node (labels site=lab) pinned to spc_a (active) and spc_z
// (archived), on a fake clock: the grace of the node connection events (ADR-0108) only moves with the clock.
type nodeEnv struct {
	*staleEnv
	url, cred, id string
	grace         time.Duration
	ended         map[uint64]bool // connections whose end the hub handled, by seq (guarded by staleEnv.mu)
}

// endedConn reports whether the hub finished handling the end of connection seq.
func (e *nodeEnv) endedConn(seq uint64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.ended[seq]
}

// newestSeq returns the sequence number of the node's newest connection.
func (e *nodeEnv) newestSeq() uint64 {
	h := e.svc.hub
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.newest[e.id]
}

func newNodeEnv(t *testing.T) *nodeEnv {
	t.Helper()
	e := &nodeEnv{staleEnv: newStaleEnv(t), grace: nodeOfflineGrace, ended: map[uint64]bool{}}
	e.svc.hub.disconnected = func(s *session) { e.mu.Lock(); e.ended[s.seq] = true; e.mu.Unlock() }
	srv := httptest.NewServer(e.svc.hub)
	t.Cleanup(srv.Close)
	en, err := e.svc.CreateNode(e.ctx, audit.System, CreateNodeInput{Name: "node-a", Labels: map[string]string{"site": "lab"}})
	if err != nil {
		t.Fatal(err)
	}
	res, err := e.svc.Enroll(e.ctx, en.Token, "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	e.url, e.cred, e.id = "ws"+strings.TrimPrefix(srv.URL, "http")+proto.ConnectPath, res.Credential, en.Node.ID
	e.exec(`INSERT INTO spaces (id, slug, name, node_id, state, workdir, created_at, created_by, updated_at) VALUES ('spc_a', 'alpha', 'Alpha', ?, 'active', 'a', 0, 't', 0)`, e.id)
	e.exec(`INSERT INTO spaces (id, slug, name, node_id, state, workdir, created_at, created_by, updated_at) VALUES ('spc_z', 'zulu', 'Zulu', ?, 'archived', 'z', 0, 't', 0)`, e.id)
	// The hub was built at e.t0, so the first round's waits (a central start) end at e.t0 + grace; the tests that
	// start from a connection get past that round first.
	return e
}

// waitUntil polls cond (the hub's asynchronous connection handling, never the grace) for up to 10 s.
func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting: %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// connect dials the node, sends its hello and waits until central registered the connection.
func (e *nodeEnv) connect() *websocket.Conn {
	e.t.Helper()
	conn := dialNode(e.t, e.url, e.cred)
	if err := sendHello(e.t, conn); err != nil {
		e.t.Fatal(err)
	}
	// Drain what central sends, so its writer never waits on this test.
	go func() {
		for {
			if _, _, err := conn.Read(context.Background()); err != nil {
				return
			}
		}
	}()
	waitUntil(e.t, "node registered", func() bool {
		h := e.svc.hub
		h.mu.Lock()
		defer h.mu.Unlock()
		s := h.sessions[e.id]
		return s != nil && s.seq == h.newest[e.id]
	})
	return conn
}

// drop closes the node's connection and waits until central recorded its end (the node's grace started).
func (e *nodeEnv) drop(conn *websocket.Conn) {
	e.t.Helper()
	_ = conn.CloseNow()
	// The end is recorded once the node waits out its grace, or (when a round ran meanwhile) was reported.
	waitUntil(e.t, "disconnect recorded", func() bool {
		return !e.svc.hub.Connected(e.id) && (e.waiting() || e.count(`SELECT count(*) FROM nodes WHERE id = ? AND offline_reported_at IS NOT NULL`, e.id) == 1)
	})
}

// waiting reports whether the node is waiting out its grace.
func (e *nodeEnv) waiting() bool {
	h := e.svc.hub
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.offline[e.id] != nil
}

// due runs the deadline round at the clock's time and checks how many nodes it reported.
func (e *nodeEnv) due(want int) {
	e.t.Helper()
	n, err := e.svc.NodeOfflineDue(e.ctx)
	if err != nil || n != want {
		e.t.Fatalf("round at %s: %d reported, %v (want %d)", e.clk.Now(), n, err, want)
	}
}

// nodeEvent is a node connection event in the outbox.
type nodeEvent struct {
	Subject, SpaceID string
	Data             map[string]json.RawMessage
}

func (e *nodeEnv) events() []nodeEvent {
	e.t.Helper()
	rows, err := e.s.ReadDB().QueryContext(e.ctx, `SELECT subject, space_id, payload_json FROM event_outbox WHERE subject LIKE 'evt.spaceman.fleet.node.%' ORDER BY id`)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	var out []nodeEvent
	for rows.Next() {
		var ev nodeEvent
		var p string
		if err := rows.Scan(&ev.Subject, &ev.SpaceID, &p); err != nil {
			e.t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(p), &ev.Data); err != nil {
			e.t.Fatal(err)
		}
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		e.t.Fatal(err)
	}
	return out
}

// subjects lists the node events' actions in order (disconnected, connected).
func (e *nodeEnv) subjects() string {
	var s []string
	for _, ev := range e.events() {
		s = append(s, strings.TrimPrefix(ev.Subject, "evt.spaceman.fleet.node."))
	}
	return strings.Join(s, ",")
}

// pastStart runs the first round (a central start's waits) and connects the node before they end.
func (e *nodeEnv) pastStart() *websocket.Conn {
	e.t.Helper()
	e.due(0)
	return e.connect()
}

// ADR-0108: a node disconnected past the grace is reported once with fleet.node.disconnected, carrying its ID, name,
// labels, last-seen time, when its connection ended and the active spaces pinned to it, as an installation-wide event;
// its next connection publishes fleet.node.connected and clears the report.
func TestNodeDisconnectedAfterGraceThenRecovered(t *testing.T) {
	e := newNodeEnv(t)
	conn := e.pastStart()
	e.clk.Advance(time.Hour)
	e.drop(conn)
	dropped := e.clk.Now()
	if at, err := e.svc.NextNodeOffline(e.ctx); err != nil || !at.Equal(dropped.Add(e.grace)) {
		t.Fatalf("next %s, %v; want %s", at, err, dropped.Add(e.grace))
	}
	e.clk.Advance(e.grace - time.Second)
	e.due(0)
	if got := e.subjects(); got != "" {
		t.Fatalf("published within the grace: %s", got)
	}
	e.clk.Advance(time.Second)
	e.due(1)
	e.clk.Advance(time.Hour)
	e.due(0) // once per outage
	evs := e.events()
	if len(evs) != 1 || evs[0].Subject != outbox.NodeDisconnectedName.Subject() || evs[0].SpaceID != "" {
		t.Fatalf("events %+v", evs)
	}
	d := evs[0].Data
	want := map[string]string{"node_id": `"` + e.id + `"`, "name": `"node-a"`, "labels": `{"site":"lab"}`,
		"spaces": `[{"space_id":"spc_a","slug":"alpha"}]`, "disconnected_at": `"` + dropped.Format(time.RFC3339) + `"`,
		"last_seen_at": `"` + e.t0.Format(time.RFC3339) + `"`}
	for k, v := range want {
		if string(d[k]) != v {
			t.Errorf("disconnected %s = %s, want %s", k, d[k], v)
		}
	}
	if len(d) != len(want) {
		t.Errorf("disconnected carries %d fields, want %d: %v", len(d), len(want), d)
	}
	if n := e.count(`SELECT count(*) FROM nodes WHERE offline_reported_at IS NOT NULL`); n != 1 {
		t.Fatal("the report was not recorded")
	}

	e.clk.Advance(time.Hour)
	back := e.clk.Now()
	conn = e.connect()
	evs = e.events()
	if len(evs) != 2 || evs[1].Subject != outbox.NodeConnectedName.Subject() || evs[1].SpaceID != "" {
		t.Fatalf("events after the reconnect %+v", evs)
	}
	c := evs[1].Data
	if string(c["connected_at"]) != `"`+back.Format(time.RFC3339)+`"` || string(c["disconnected_at"]) != want["disconnected_at"] ||
		string(c["last_seen_at"]) != want["last_seen_at"] || string(c["spaces"]) != want["spaces"] {
		t.Errorf("connected %v", c)
	}
	if n := e.count(`SELECT count(*) FROM nodes WHERE offline_reported_at IS NOT NULL`); n != 0 {
		t.Fatal("the recovery left the report")
	}
	// A routine reconnect afterwards publishes nothing.
	e.drop(conn)
	e.connect()
	e.clk.Advance(2 * e.grace)
	e.due(0)
	if got := e.subjects(); got != "disconnected,connected" {
		t.Fatalf("events %s", got)
	}
}

// ADR-0108: a reconnect within the grace (an agent upgrade, a blip) publishes nothing, then or after the grace.
func TestNodeReconnectWithinGracePublishesNothing(t *testing.T) {
	e := newNodeEnv(t)
	conn := e.pastStart()
	for range 3 {
		e.drop(conn)
		e.clk.Advance(e.grace - time.Millisecond)
		e.due(0)
		conn = e.connect()
		if e.waiting() {
			t.Fatal("the reconnect left the node waiting")
		}
	}
	e.clk.Advance(time.Hour)
	e.due(0)
	if at, err := e.svc.NextNodeOffline(e.ctx); err != nil || !at.IsZero() {
		t.Fatalf("next %s, %v; want none", at, err)
	}
	if got := e.subjects(); got != "" {
		t.Fatalf("events %s", got)
	}
}

// ADR-0108: the end of a connection a newer one replaced starts no grace, so it never reports the node, which is
// connected. Only the newest connection's end does.
func TestNodeReplacedSessionReportsNothing(t *testing.T) {
	e := newNodeEnv(t)
	first := e.pastStart()
	firstSeq := e.newestSeq()
	second := dialNode(t, e.url, e.cred)
	if err := sendHello(t, second); err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			if _, _, err := second.Read(context.Background()); err != nil {
				return
			}
		}
	}()
	// Central closes the first connection when the second registers.
	_ = first
	waitUntil(t, "the replaced connection's end handled", func() bool { return e.endedConn(firstSeq) })
	if !e.svc.hub.Connected(e.id) || e.newestSeq() == firstSeq {
		t.Fatal("the second connection is not the node's newest")
	}
	e.clk.Advance(2 * e.grace)
	e.due(0)
	if e.waiting() || e.subjects() != "" {
		t.Fatalf("the replaced connection started a wait (%v) or published %q", e.waiting(), e.subjects())
	}

	// The same with the hub's state set directly: s2 replaced s1, then s1 ended.
	h := e.svc.hub
	h.mu.Lock()
	newest := h.newest[e.id]
	h.mu.Unlock()
	h.onDisconnect(e.ctx, &session{nodeID: e.id, seq: newest - 1, counted: true})
	if e.waiting() {
		t.Fatal("an older connection's end started a wait")
	}
	// ...and the node stays up: only the current session's end sets its gauge to 0.
	if got := e.nodeGauge(); got != `spaceman_node_connected{node="`+e.id+`"} 1` {
		t.Fatalf("a replaced session's end changed the gauge: %q", got)
	}
	e.drop(second)
	e.clk.Advance(e.grace)
	e.due(1)
}

// ADR-0108: a report and a reconnect cannot interleave. A round that found the wait due before a reconnect began, but
// whose transaction runs after it, reports nothing; a report that committed first is followed by the recovery.
func TestNodeReportRacesReconnect(t *testing.T) {
	e := newNodeEnv(t)
	conn := e.pastStart()
	e.drop(conn)
	h := e.svc.hub
	h.mu.Lock()
	w := h.offline[e.id]
	h.mu.Unlock()
	e.clk.Advance(e.grace)
	conn = e.connect() // the reconnect's fleet.node_connect commits between the round's choice and its transaction
	if ok, err := e.svc.reportNodeOffline(e.ctx, e.id, w); err != nil || ok {
		t.Fatalf("stale wait reported: %v %v", ok, err)
	}
	if got := e.subjects(); got != "" {
		t.Fatalf("events %s", got)
	}
	// The same wait, put back as if the round ran first, is reported; the reconnect after it publishes the recovery.
	e.drop(conn)
	h.mu.Lock()
	w = h.offline[e.id]
	h.mu.Unlock()
	e.clk.Advance(e.grace)
	if ok, err := e.svc.reportNodeOffline(e.ctx, e.id, w); err != nil || !ok {
		t.Fatalf("due wait not reported: %v %v", ok, err)
	}
	e.connect()
	if got := e.subjects(); got != "disconnected,connected" {
		t.Fatalf("events %s", got)
	}
}

// ADR-0108: connections that come and go while deadline rounds run never publish out of order: the events alternate,
// starting with disconnected, and the stored report matches the last one.
func TestNodeEventsUnderConcurrentChurn(t *testing.T) {
	e := newNodeEnv(t)
	conn := e.pastStart()
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			e.clk.Advance(e.grace / 3)
			if _, err := e.svc.NodeOfflineDue(e.ctx); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	for range 15 {
		e.drop(conn)
		conn = e.connect()
	}
	close(stop)
	wg.Wait()
	e.drop(conn)
	e.clk.Advance(e.grace)
	e.due(1)
	evs := e.events()
	for i, ev := range evs {
		want := outbox.NodeDisconnectedName.Subject()
		if i%2 == 1 {
			want = outbox.NodeConnectedName.Subject()
		}
		if ev.Subject != want {
			t.Fatalf("event %d is %s, want %s (%s)", i, ev.Subject, want, e.subjects())
		}
	}
	if len(evs)%2 != 1 || e.count(`SELECT count(*) FROM nodes WHERE offline_reported_at IS NOT NULL`) != 1 {
		t.Fatalf("events %s; the node must end reported", e.subjects())
	}
}

// ADR-0108: after a central start, an enrolled node that does not connect within the grace is reported once; one
// reported before the restart is not reported again (its next connection publishes the recovery); one that connects in
// time, a pending node and a disabled node are never reported.
func TestNodeEventsAfterCentralStart(t *testing.T) {
	e := newNodeEnv(t)
	e.exec(`INSERT INTO nodes (id, name, state, created_at, created_by, updated_at) VALUES ('nod_rep', 'reported', 'active', 0, 't', 0)`)
	e.exec(`UPDATE nodes SET offline_reported_at = 1, last_disconnect_at = ? WHERE id = 'nod_rep'`, e.us(-time.Hour))
	e.exec(`INSERT INTO nodes (id, name, state, created_at, created_by, updated_at) VALUES ('nod_pen', 'pending', 'pending', 0, 't', 0)`)
	e.exec(`INSERT INTO nodes (id, name, state, created_at, created_by, updated_at) VALUES ('nod_off', 'disabled', 'disabled', 0, 't', 0)`)
	e.exec(`INSERT INTO nodes (id, name, state, created_at, created_by, updated_at, last_seen_at) VALUES ('nod_down', 'down', 'active', 0, 't', 0, ?)`, e.us(-time.Minute))
	if at, err := e.svc.NextNodeOffline(e.ctx); err != nil || !at.Equal(e.t0) {
		t.Fatalf("first next %s, %v; want now", at, err)
	}
	e.due(0)
	if at, err := e.svc.NextNodeOffline(e.ctx); err != nil || !at.Equal(e.t0.Add(e.grace)) {
		t.Fatalf("next %s, %v; want start + grace", at, err)
	}
	e.connect() // node-a connects in time
	e.clk.Advance(e.grace)
	e.due(1)
	e.clk.Advance(time.Hour)
	e.due(0)
	evs := e.events()
	if len(evs) != 1 || string(evs[0].Data["node_id"]) != `"nod_down"` || string(evs[0].Data["spaces"]) != `[]` ||
		string(evs[0].Data["disconnected_at"]) != `"`+e.t0.Add(-time.Minute).Format(time.RFC3339)+`"` {
		t.Fatalf("events %+v", evs)
	}
}

// ADR-0108: a node an operator disables while it waits out its grace is not reported.
func TestNodeDisabledDuringGraceReportsNothing(t *testing.T) {
	e := newNodeEnv(t)
	conn := e.pastStart()
	e.drop(conn)
	e.exec(`UPDATE nodes SET state = 'disabled' WHERE id = ?`, e.id)
	e.clk.Advance(e.grace)
	e.due(0)
	if e.waiting() || e.subjects() != "" {
		t.Fatalf("disabled node: waiting %v, events %q", e.waiting(), e.subjects())
	}
}

// ADR-0108: the grace of a central start counts from central's start, not from the first deadline round: a round
// that runs late (here half a grace after the start) does not push the report out, and one half a grace later is due.
func TestNodeGraceCountedFromCentralStart(t *testing.T) {
	e := newNodeEnv(t)
	e.exec(`INSERT INTO nodes (id, name, state, created_at, created_by, updated_at, last_seen_at) VALUES ('nod_down', 'down', 'active', 0, 't', 0, ?)`, e.us(-time.Minute))
	e.clk.Advance(e.grace / 2)
	e.due(0) // the first round: it primes the waits
	if at, err := e.svc.NextNodeOffline(e.ctx); err != nil || !at.Equal(e.t0.Add(e.grace)) {
		t.Fatalf("next %s, %v; want start + grace %s", at, err, e.t0.Add(e.grace))
	}
	e.clk.Advance(e.grace / 2)
	e.due(1)
	if got := e.subjects(); got != "disconnected" {
		t.Fatalf("events %q", got)
	}
}

// ADR-0108: a node already reported is not reported again, even if it waits out a grace (here the report was recorded
// by another path while it waited).
func TestNodeAlreadyReportedNotReportedAgain(t *testing.T) {
	e := newNodeEnv(t)
	conn := e.pastStart()
	e.drop(conn)
	e.exec(`UPDATE nodes SET offline_reported_at = 1 WHERE id = ?`, e.id)
	e.clk.Advance(e.grace)
	e.due(0)
	if e.waiting() || e.subjects() != "" {
		t.Fatalf("reported node: waiting %v, events %q", e.waiting(), e.subjects())
	}
}

// nodeGauge returns the exposition line of the node's per-node connected gauge ("" when it has no series).
func (e *nodeEnv) nodeGauge() string {
	rec := httptest.NewRecorder()
	e.m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	for _, l := range strings.Split(rec.Body.String(), "\n") {
		if strings.HasPrefix(l, "spaceman_node_connected{") && strings.Contains(l, e.id) {
			return l
		}
	}
	return ""
}

// The per-node connected gauge is 1 while the node's agent is connected, 0 after it disconnected (at once, not after
// the grace), 1 again on reconnect, and gone once the node is revoked while connected; the total gauge counts
// connections throughout.
func TestNodeConnectedGauge(t *testing.T) {
	e := newNodeEnv(t)
	line := `spaceman_node_connected{node="` + e.id + `"} `
	if got := e.nodeGauge(); got != "" {
		t.Fatalf("series before any connection: %q", got)
	}
	conn := e.pastStart()
	if got := e.nodeGauge(); got != line+"1" {
		t.Fatalf("connected: %q", got)
	}
	e.drop(conn)
	waitUntil(t, "gauge 0", func() bool { return e.nodeGauge() == line+"0" })
	conn = e.connect()
	waitUntil(t, "gauge 1", func() bool { return e.nodeGauge() == line+"1" })
	if _, err := e.svc.SetNodeState(e.ctx, audit.System, e.id, "revoked"); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "series gone", func() bool { return !e.svc.hub.Connected(e.id) && e.nodeGauge() == "" })
	_ = conn.CloseNow()
}

// A revoke, a disable or a re-enrollment between a connection's authentication and its registration finds no session to
// close: the connection is refused when it registers, with no welcome, and the per-node gauge doesn't stay at 1.
func TestNodeRevokedDuringHandshake(t *testing.T) {
	for state, gauge := range map[string]string{"revoked": "", "disabled": "0"} {
		t.Run(state, func(t *testing.T) {
			e := newNodeEnv(t)
			conn := dialNode(t, e.url, e.cred) // authenticated; central waits for the hello
			defer func() { _ = conn.CloseNow() }()
			if _, err := e.svc.SetNodeState(e.ctx, audit.System, e.id, state); err != nil {
				t.Fatal(err)
			}
			if err := sendHello(t, conn); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
			defer cancel()
			_, b, err := conn.Read(ctx)
			if websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
				t.Fatalf("read %q, %v; want the connection refused", b, err)
			}
			waitUntil(t, "handling done", func() bool { return e.svc.hub.working.Load() == 0 })
			want := ""
			if gauge != "" {
				want = `spaceman_node_connected{node="` + e.id + `"} ` + gauge
			}
			if got := e.nodeGauge(); got != want || e.svc.hub.Connected(e.id) {
				t.Fatalf("gauge %q (connected %v), want %q", got, e.svc.hub.Connected(e.id), want)
			}
		})
	}
}

// Revoking a node that is already disconnected removes its series too: no connection ends afterwards to do it.
func TestNodeRevokedWhileDisconnectedForgetsGauge(t *testing.T) {
	e := newNodeEnv(t)
	line := `spaceman_node_connected{node="` + e.id + `"} `
	conn := e.pastStart()
	e.drop(conn)
	waitUntil(t, "gauge 0", func() bool { return e.nodeGauge() == line+"0" })
	if _, err := e.svc.SetNodeState(e.ctx, audit.System, e.id, "revoked"); err != nil {
		t.Fatal(err)
	}
	if got := e.nodeGauge(); got != "" {
		t.Fatalf("series after revoking a disconnected node: %q", got)
	}
}

// ADR-0108: Hub.Shutdown drops every wait, and nothing starts or is reported after it: neither the end of the
// connections it closes nor a round past the grace (which no longer reads the store). The hub has no timers or
// goroutines of its own for the grace.
func TestNodeEventsStopAtHubShutdown(t *testing.T) {
	e := newNodeEnv(t)
	e.exec(`INSERT INTO nodes (id, name, state, created_at, created_by, updated_at) VALUES ('nod_down', 'down', 'active', 0, 't', 0)`)
	e.due(0) // nod_down waits from the start
	e.connect()
	e.svc.hub.Shutdown("test", time.Minute)
	waitUntil(t, "connection closed", func() bool { return !e.svc.hub.Connected(e.id) && e.svc.hub.working.Load() == 0 })
	h := e.svc.hub
	h.mu.Lock()
	left := len(h.offline)
	h.mu.Unlock()
	if left != 0 {
		t.Fatalf("%d waits left after shutdown", left)
	}
	if err := e.s.Close(); err != nil {
		t.Fatal(err)
	}
	e.clk.Advance(time.Hour)
	if n, err := e.svc.NodeOfflineDue(e.ctx); n != 0 || err != nil {
		t.Fatalf("round after shutdown: %d, %v", n, err)
	}
	if at, err := e.svc.NextNodeOffline(e.ctx); err != nil || !at.IsZero() {
		t.Fatalf("next after shutdown %s, %v", at, err)
	}
}
