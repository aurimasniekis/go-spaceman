package fleet

import (
	"context"
	"io"
	"net"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// A node whose host vanishes without closing the connection (power loss, a cut network) sends nothing more: central
// closes the connection, and the node goes offline as after any disconnect.
func TestSilentNodeConnectionIsClosed(t *testing.T) {
	e := newNodeEnv(t)
	e.svc.opts.NodeSilenceLimit = 300 * time.Millisecond
	e.svc.hub.mu.Lock()
	e.svc.hub.offlinePrimed = true // no first round after central's start in this test
	e.svc.hub.mu.Unlock()
	conn := dialNode(t, e.url, e.cred)
	if err := sendHello(t, conn); err != nil {
		t.Fatal(err)
	}
	// From here the test neither reads nor writes, and does not close.
	waitUntil(t, "connected", func() bool { return e.svc.hub.Connected(e.id) })
	s, _ := e.svc.hub.staleView(e.id)
	waitUntil(t, "the silent node is no longer connected", func() bool { return !e.svc.hub.Connected(e.id) })
	waitUntil(t, "the disconnect is recorded", func() bool {
		return e.count(`SELECT count(*) FROM nodes WHERE last_disconnect_at IS NOT NULL`) == 1
	})
	waitUntil(t, "the offline grace runs", e.waiting)
	e.clk.Advance(e.grace)
	e.due(1)
	// What waits for the connection's end (its writer, its dispatch loop) is told.
	select {
	case <-s.done:
	default:
		t.Fatal("the dropped session is not done")
	}
}

// While central handles a message it reads nothing from the node, and that time is not counted as the node's silence.
func TestSlowHandlingKeepsNodeConnection(t *testing.T) {
	e := newNodeEnv(t)
	const limit = 500 * time.Millisecond
	e.svc.opts.NodeSilenceLimit = limit
	handled := make(chan struct{})
	var once sync.Once
	e.svc.hub.handling = func(string) {
		once.Do(func() {
			time.Sleep(3 * limit)
			close(handled)
		})
	}
	conn := e.connect()
	seq := e.newestSeq()
	writeNode(t, conn, proto.TypeHeartbeat, proto.Heartbeat{Leases: []proto.LeaseState{}})
	<-handled
	time.Sleep(limit / 2)
	if !e.svc.hub.Connected(e.id) || e.endedConn(seq) {
		t.Fatal("central closed a node while it was handling its message")
	}
}

// A node that keeps sending its heartbeat stays connected well past the limit.
func TestLiveNodeConnectionStays(t *testing.T) {
	e := newNodeEnv(t)
	const limit = time.Second
	e.svc.opts.NodeSilenceLimit = limit
	conn := e.connect()
	seq := e.newestSeq()
	for end := time.Now().Add(2500 * time.Millisecond); time.Now().Before(end); time.Sleep(limit / 4) {
		writeNode(t, conn, proto.TypeHeartbeat, proto.Heartbeat{Leases: []proto.LeaseState{}})
	}
	if !e.svc.hub.Connected(e.id) || e.endedConn(seq) {
		t.Fatal("central closed a node that sends heartbeats")
	}
}

// A message that takes longer than the limit to arrive (a large transfer on a slow link, behind which the heartbeat
// waits) does not end the connection while its bytes keep coming.
func TestSlowLargeNodeMessageKeepsConnection(t *testing.T) {
	e := newNodeEnv(t)
	const limit = time.Second
	e.svc.opts.NodeSilenceLimit = limit
	u, err := url.Parse(e.url)
	if err != nil {
		t.Fatal(err)
	}
	u.Host = slowUplink(t, u.Host, 1<<10, 40*time.Millisecond)
	conn := dialNode(t, u.String(), e.cred)
	if err := sendHello(t, conn); err != nil {
		t.Fatal(err)
	}
	// One frame of 96 KiB at 1 KiB per 40 ms: about four seconds. Central answers the unheld lease it claims with a
	// revoke, which shows that the whole message arrived on this connection.
	space := strings.Repeat("x", 96<<10)
	start := time.Now()
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		writeNode(t, conn, proto.TypeHeartbeat, proto.Heartbeat{Leases: []proto.LeaseState{{SpaceID: space, Generation: 1}}})
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for {
		_, b, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("connection ended after %s: %v", time.Since(start), err)
		}
		if env, err := proto.Decode(b); err == nil && env.Type == proto.TypeLeaseRevoke {
			break
		}
	}
	<-sent
	if took := time.Since(start); took < limit*3/2 {
		t.Fatalf("the message arrived in %s, too fast to test a limit of %s", took, limit)
	}
}

// slowUplink forwards connections to addr, passing what the client sends on in pieces of size bytes with a pause after
// each. What the server sends is not delayed.
func slowUplink(t *testing.T, addr string, size int, pause time.Duration) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			s, err := net.Dial("tcp", addr)
			if err != nil {
				_ = c.Close()
				return
			}
			go func() {
				defer func() { _ = c.Close(); _ = s.Close() }()
				_, _ = io.Copy(c, s)
			}()
			go func() {
				defer func() { _ = c.Close(); _ = s.Close() }()
				b := make([]byte, size)
				for {
					n, err := c.Read(b)
					if n > 0 {
						if _, werr := s.Write(b[:n]); werr != nil {
							return
						}
						time.Sleep(pause)
					}
					if err != nil {
						return
					}
				}
			}()
		}
	}()
	return l.Addr().String()
}

func writeNode(t *testing.T, conn *websocket.Conn, typ string, body any) {
	t.Helper()
	b, err := proto.Encode("msg_test", typ, time.Now(), body)
	if err == nil {
		err = conn.Write(context.Background(), websocket.MessageText, b)
	}
	if err != nil {
		t.Error(err)
	}
}

// Agents of every release send their heartbeat at the interval central names in the welcome, so the limit is several of
// whatever is configured, with a floor for short intervals.
func TestNodeSilenceLimit(t *testing.T) {
	for heartbeat, want := range map[time.Duration]time.Duration{
		time.Second:      90 * time.Second,
		10 * time.Second: 90 * time.Second,
		15 * time.Second: 90 * time.Second,
		30 * time.Second: 3 * time.Minute,
		time.Minute:      6 * time.Minute,
	} {
		if got := nodeSilenceLimit(heartbeat); got != want {
			t.Errorf("heartbeat %s: limit %s, want %s", heartbeat, got, want)
		}
	}
}
