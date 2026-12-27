package agent

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// liveCentral welcomes every connection and, when the heartbeat interval is short, renews ccSpace's lease on each
// heartbeat, as central does. It reads all the time, so the websocket library answers pings, as every released central
// does.
type liveCentral struct {
	url       string
	heartbeat time.Duration
	leaseTTL  time.Duration
	// after, when set, runs on each connection after the welcome.
	after func(ctx context.Context, conn *websocket.Conn)
	conns atomic.Int32
}

func newLiveCentral(t *testing.T, c *liveCentral) *liveCentral {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{proto.Subprotocol}})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		conn.SetReadLimit(proto.MaxMessage)
		send := func(typ string, body any) {
			b, err := proto.Encode("msg_c", typ, time.Now(), body)
			if err == nil {
				_ = conn.Write(r.Context(), websocket.MessageText, b)
			}
		}
		grant := func() {
			if c.leaseTTL > 0 {
				send(proto.TypeLeaseGrant, proto.LeaseGrant{SpaceID: ccSpace, Generation: 1, ExpiresAt: time.Now().Add(c.leaseTTL), Workdir: "cc"})
			}
		}
		for {
			_, b, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			env, err := proto.Decode(b)
			if err != nil {
				return
			}
			switch env.Type {
			case proto.TypeHello:
				c.conns.Add(1)
				send(proto.TypeWelcome, proto.Welcome{NodeID: "nod_test", Minor: proto.MaxMinor, HeartbeatInterval: c.heartbeat})
				grant()
				if c.after != nil {
					go c.after(r.Context(), conn)
				}
			case proto.TypeHeartbeat:
				grant()
			}
		}
	}))
	t.Cleanup(srv.Close)
	c.url = srv.URL
	return c
}

// flakyLink is a TCP proxy to a server. freeze makes the connections open now go silent without closing, as after a cut
// network: nothing more passes in either direction, and new connections work.
type flakyLink struct {
	url string
	// slow, when set (before the first connection), passes what the server sends in 1 KiB pieces 40 ms apart.
	slow bool
	mu   sync.Mutex
	cut  []*atomic.Bool
}

func newFlakyLink(t *testing.T, serverURL string, slow bool) *flakyLink {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &flakyLink{url: "http://" + l.Addr().String(), slow: slow}
	var open []net.Conn
	t.Cleanup(func() {
		_ = l.Close()
		p.mu.Lock()
		defer p.mu.Unlock()
		for _, c := range open {
			_ = c.Close()
		}
	})
	pipe := func(dst, src net.Conn, silent *atomic.Bool, size int, pause time.Duration) {
		b := make([]byte, size)
		for {
			n, err := src.Read(b)
			if silent.Load() {
				return // nothing is closed: the other side just hears no more
			}
			if n > 0 {
				if _, werr := dst.Write(b[:n]); werr != nil {
					return
				}
				time.Sleep(pause)
			}
			if err != nil {
				_ = dst.Close()
				return
			}
		}
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			s, err := net.Dial("tcp", strings.TrimPrefix(serverURL, "http://"))
			if err != nil {
				_ = c.Close()
				return
			}
			silent := &atomic.Bool{}
			p.mu.Lock()
			open, p.cut = append(open, c, s), append(p.cut, silent)
			p.mu.Unlock()
			size, pause := 32<<10, time.Duration(0)
			if p.slow {
				size, pause = 1<<10, 40*time.Millisecond
			}
			go pipe(s, c, silent, 32<<10, 0)
			go pipe(c, s, silent, size, pause)
		}
	}()
	return p
}

func (p *flakyLink) freeze() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.cut {
		c.Store(true)
	}
}

func (a *Agent) connectedToCentral() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.connected
}

// runLiveAgent runs an agent against url with the silence limit until the test ends.
func runLiveAgent(t *testing.T, url string, limit time.Duration, handling func(string)) *Agent {
	t.Helper()
	a, _ := ccAgent(t, t.TempDir(), nil, func(o *Options) {
		o.CentralURL, o.CentralSilenceLimit, o.ReconnectMax = url, limit, 20*time.Millisecond
	})
	a.handling = handling
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	return a
}

// A connection that goes silent without closing is given up after the silence limit, and the agent is back at central
// before the lease it holds runs out: its runs go on.
func TestSilentCentralConnectionReconnects(t *testing.T) {
	const limit, ttl = time.Second, 4 * time.Second
	c := newLiveCentral(t, &liveCentral{heartbeat: 100 * time.Millisecond, leaseTTL: ttl})
	link := newFlakyLink(t, c.url, false)
	a := runLiveAgent(t, link.url, limit, nil)
	waitFor(t, "connected", a.connectedToCentral)
	const run = "run_01m7000000000000000000live"
	ccLaunch(a, run)
	waitFor(t, "the run", func() bool { return getRun(t, a, run).State == proto.RunRunning })

	frozen := time.Now()
	link.freeze()
	waitFor(t, "the reconnect", func() bool { return c.conns.Load() == 2 && a.connectedToCentral() })
	if took := time.Since(frozen); took > 2*limit+time.Second {
		t.Fatalf("reconnected after %s with a silence limit of %s", took, limit)
	}
	// Past the expiry of every lease granted before the cut.
	time.Sleep(time.Until(frozen.Add(ttl + 2*time.Second)))
	if r := getRun(t, a, run); r.State != proto.RunRunning || r.Desired == "stopped" {
		t.Fatalf("run %s (desired %s): it lost its lease", r.State, r.Desired)
	}
}

// A connection that brings nothing but answers is kept, however long the heartbeat interval is: the agent's pings are
// answered by a central of any release.
func TestQuietCentralConnectionStays(t *testing.T) {
	const limit = time.Second
	c := newLiveCentral(t, &liveCentral{heartbeat: time.Hour})
	a := runLiveAgent(t, c.url, limit, nil)
	waitFor(t, "connected", a.connectedToCentral)
	time.Sleep(3 * limit)
	if n := c.conns.Load(); n != 1 || !a.connectedToCentral() {
		t.Fatalf("%d connections: the quiet one was given up", n)
	}
}

// A message that takes longer than the limit to arrive keeps the connection while its bytes keep coming.
func TestSlowCentralMessageKeepsConnection(t *testing.T) {
	const limit = time.Second
	c := newLiveCentral(t, &liveCentral{heartbeat: time.Hour})
	c.after = func(ctx context.Context, conn *websocket.Conn) {
		b, err := proto.Encode("msg_big", "test.big", time.Now(), map[string]string{"x": strings.Repeat("x", 96<<10)})
		if err == nil {
			_ = conn.Write(ctx, websocket.MessageText, b)
		}
	}
	link := newFlakyLink(t, c.url, true)
	var got atomic.Int64
	start := time.Now()
	runLiveAgent(t, link.url, limit, func(typ string) {
		if typ == "test.big" {
			got.Store(int64(time.Since(start)))
		}
	})
	waitFor(t, "the large message", func() bool { return got.Load() != 0 })
	if took := time.Duration(got.Load()); took < limit*3/2 {
		t.Fatalf("the message arrived in %s, too fast to test a limit of %s", took, limit)
	}
	if n := c.conns.Load(); n != 1 {
		t.Fatalf("%d connections: the slow one was given up", n)
	}
}

// While the agent handles a message it reads nothing, and that time is not counted as central's silence.
func TestSlowHandlingKeepsConnection(t *testing.T) {
	const limit = 500 * time.Millisecond
	c := newLiveCentral(t, &liveCentral{heartbeat: time.Hour})
	c.after = func(ctx context.Context, conn *websocket.Conn) {
		b, err := proto.Encode("msg_slow", "test.slow", time.Now(), struct{}{})
		if err == nil {
			_ = conn.Write(ctx, websocket.MessageText, b)
		}
	}
	var handled atomic.Bool
	a := runLiveAgent(t, c.url, limit, func(typ string) {
		if typ == "test.slow" {
			time.Sleep(3 * limit)
			handled.Store(true)
		}
	})
	waitFor(t, "the message handled", handled.Load)
	time.Sleep(limit / 2)
	if n := c.conns.Load(); n != 1 || !a.connectedToCentral() {
		t.Fatalf("%d connections: handling a message was taken for central's silence", n)
	}
}
