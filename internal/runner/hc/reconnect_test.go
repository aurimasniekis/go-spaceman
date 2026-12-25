package hc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/runner"
)

// restartCore is a fake core that can go away and come back on the same socket, as herdr-core does in a restart: stop
// ends the listener and every connection, start listens again. It answers terminal.get, terminal.attach and
// events.subscribe for one live terminal, and never answers terminal.run.
type restartCore struct {
	t     *testing.T
	sock  string
	dials atomic.Int64
	asked chan string // methods, as they arrive

	mu    sync.Mutex
	ln    net.Listener
	conns []net.Conn
}

func newRestartCore(t *testing.T) *restartCore {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "smhcr-") // a short path (S-0)
	if err != nil {
		t.Fatal(err)
	}
	rc := &restartCore{t: t, sock: filepath.Join(dir, "s.sock"), asked: make(chan string, 64)}
	t.Cleanup(func() { rc.stop(); _ = os.RemoveAll(dir) })
	return rc
}

func (rc *restartCore) start(coreID, version string) {
	rc.t.Helper()
	ln, err := net.Listen("unix", rc.sock)
	if err != nil {
		rc.t.Fatal(err)
	}
	rc.mu.Lock()
	rc.ln = ln
	rc.mu.Unlock()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			rc.dials.Add(1)
			rc.mu.Lock()
			if rc.ln != ln {
				rc.mu.Unlock()
				_ = conn.Close()
				return
			}
			rc.conns = append(rc.conns, conn)
			rc.mu.Unlock()
			fc := &fakeCore{t: rc.t, credits: make(chan uint32, 64), resizes: make(chan [2]uint16, 8), inputs: make(chan []byte, 8)}
			go fc.serve(conn, coreID, version, rc.handle)
		}
	}()
}

func (rc *restartCore) handle(_ *fakeCore, w io.Writer, req map[string]any) {
	term := map[string]any{"address": "t1", "name": "run-a", "state": "live", "created_ms": 1000, "cols": 200, "rows": 120}
	method, _ := req["method"].(string)
	switch method {
	case "terminal.get":
		reply(w, req["id"], term)
	case "terminal.attach":
		reply(w, req["id"], map[string]any{"channel": 7, "terminal": term})
	case "events.subscribe":
		reply(w, req["id"], map[string]any{"channel": 9, "seq": 1, "terminals": []any{term}})
	}
	rc.asked <- method
}

func (rc *restartCore) stop() {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if rc.ln != nil {
		_ = rc.ln.Close()
		rc.ln = nil
	}
	for _, c := range rc.conns {
		_ = c.Close()
	}
	rc.conns = nil
}

func reconnecting(t *testing.T, ctx context.Context, rc *restartCore, o ReconnectOptions) *Runner { //nolint:revive // t first, as everywhere in tests
	t.Helper()
	c, err := Dial(ctx, rc.sock)
	if err != nil {
		t.Fatal(err)
	}
	if o.MinBackoff == 0 {
		o.MinBackoff, o.MaxBackoff = time.Millisecond, 10*time.Millisecond
	}
	r := NewReconnecting(ctx, c, o)
	t.Cleanup(func() { _ = r.Close() })
	return r
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// ADR-0127: the core goes away under a live agent and comes back. Streams and subscriptions end, calls meanwhile fail as
// unavailable (never as "not found", which would make a live run look lost), and the same Runner then works again: a call, a
// new subscription with its snapshot, and a new attach. The version follows the new core.
func TestReconnectAfterCoreRestart(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	rc := newRestartCore(t)
	rc.start("core1", "0.1.17")
	r := reconnecting(t, ctx, rc, ReconnectOptions{})
	evs, err := r.Subscribe(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if ev := <-evs; ev.Kind != "snapshot" {
		t.Fatalf("first event %+v", ev)
	}
	st, _, err := r.Attach(ctx, "t1", true, 0, 0)
	if err != nil {
		t.Fatal(err)
	}

	for round := range 3 {
		rc.stop()
		if _, closed, err := st.Next(ctx); err == nil || closed != nil || ctx.Err() != nil {
			t.Fatalf("stream after the core went away: closed %+v, err %v", closed, err)
		}
		if _, ok := <-evs; ok {
			t.Fatal("the subscription survived its connection")
		}
		_, err = r.Get(ctx, "t1")
		if !errors.Is(err, runner.ErrUnavailable) || errors.Is(err, runner.ErrNotFound) || errors.Is(err, runner.ErrUncertain) {
			t.Fatalf("get while away = %v, want unavailable and never sent", err)
		}

		version := fmt.Sprintf("0.2.%d", round)
		rc.start("core1", version)
		eventually(t, "the runner reconnects", func() bool { p, err := r.Get(ctx, "t1"); return err == nil && p.CoreID == "core1" })
		if r.Version() != version {
			t.Fatalf("version %s, want %s", r.Version(), version)
		}
		if evs, err = r.Subscribe(ctx, nil); err != nil {
			t.Fatal(err)
		}
		if ev := <-evs; ev.Kind != "snapshot" || len(ev.Snapshot) != 1 || ev.Snapshot[0].ID != "t1" {
			t.Fatalf("snapshot after the restart %+v", ev)
		}
		if st, _, err = r.Attach(ctx, "t1", true, 0, 0); err != nil {
			t.Fatal(err)
		}
	}
}

// A call that was sent when the connection ended may have taken effect: the caller is told so, and must not take it for a
// call that never left.
func TestLostCallIsUncertain(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	rc := newRestartCore(t)
	rc.start("core1", "0.1.17")
	r := reconnecting(t, ctx, rc, ReconnectOptions{})
	done := make(chan error, 1)
	go func() {
		_, err := r.Start(ctx, runner.Spec{Name: "run-a", Argv: []string{"true"}})
		done <- err
	}()
	if m := <-rc.asked; m != "terminal.run" {
		t.Fatalf("method %s", m)
	}
	rc.stop()
	if err := <-done; !errors.Is(err, runner.ErrUnavailable) || !errors.Is(err, runner.ErrUncertain) {
		t.Fatalf("start lost in flight = %v, want unavailable and uncertain", err)
	}
}

// Another core on the socket is never used: "t1" there is a different program.
func TestReconnectRefusesAnotherCore(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	rc := newRestartCore(t)
	rc.start("core1", "0.1.17")
	changed := make(chan error, 2)
	r := reconnecting(t, ctx, rc, ReconnectOptions{CoreChanged: func(err error) { changed <- err }})
	rc.stop()
	rc.start("core2", "0.1.17")
	if err := <-changed; !errors.Is(err, ErrCoreChanged) {
		t.Fatalf("reported %v", err)
	}
	if _, err := r.Get(ctx, "t1"); !errors.Is(err, runner.ErrUnavailable) {
		t.Fatalf("get = %v, want unavailable", err)
	}
	dials := rc.dials.Load()
	time.Sleep(50 * time.Millisecond)
	if n := rc.dials.Load(); n != dials {
		t.Fatalf("still dialing the other core: %d dials, then %d", dials, n)
	}
}

// An agent that owns its core starts it again, but only once it stayed away for StartAfter: a restart that brings the
// core back by itself is not interfered with.
func TestReconnectStartsAnOwnedCoreLate(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	rc := newRestartCore(t)
	rc.start("core1", "0.1.17")
	var starts atomic.Int64
	const after = 150 * time.Millisecond
	var lost atomic.Int64
	var early atomic.Bool
	r := reconnecting(t, ctx, rc, ReconnectOptions{StartAfter: after, Start: func(ctx context.Context) (*Client, error) {
		if time.Since(time.Unix(0, lost.Load())) < after {
			early.Store(true)
		}
		if starts.Add(1) == 1 {
			return nil, errors.New("the core did not start") // tried again
		}
		rc.start("core1", "0.1.17")
		return Dial(ctx, rc.sock)
	}})
	lost.Store(time.Now().UnixNano()) // before the outage, which is what makes Start run
	rc.stop()
	eventually(t, "the core is started again", func() bool { _, err := r.Get(ctx, "t1"); return err == nil })
	if starts.Load() != 2 || early.Load() {
		t.Fatalf("%d starts, early %v; want 2, none before StartAfter", starts.Load(), early.Load())
	}
}

// Shutdown ends the reconnecting: neither a closed Runner nor one whose context ended dials or starts a core again.
func TestReconnectStopsWithTheAgent(t *testing.T) {
	for _, how := range []string{"close", "context"} {
		t.Run(how, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			rc := newRestartCore(t)
			rc.start("core1", "0.1.17")
			var starts atomic.Int64
			rctx, stop := context.WithCancel(ctx)
			defer stop()
			r := reconnecting(t, rctx, rc, ReconnectOptions{Start: func(context.Context) (*Client, error) {
				starts.Add(1)
				return nil, errors.New("no")
			}})
			if how == "close" {
				_ = r.Close()
			} else {
				stop()
				if _, err := r.Get(ctx, "t1"); err != nil {
					t.Fatalf("the open connection must serve the shutdown: %v", err)
				}
			}
			dials := rc.dials.Load()
			rc.stop()
			time.Sleep(50 * time.Millisecond)
			if starts.Load() != 0 || rc.dials.Load() != dials {
				t.Fatalf("%d starts, %d new dials after the shutdown", starts.Load(), rc.dials.Load()-dials)
			}
		})
	}
}

// A connection that ends right after an attach or subscribe was answered leaves a channel nobody will ever feed. Its
// consumer must see the loss: waiting forever, the monitor would never subscribe again.
func TestChannelOfALostConnectionFails(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	rc := newRestartCore(t)
	rc.start("core1", "0.1.17")
	c, err := Dial(ctx, rc.sock)
	if err != nil {
		t.Fatal(err)
	}
	rc.stop()
	<-c.Done()
	if _, err := c.takeChannel(7).next(ctx); err == nil || ctx.Err() != nil {
		t.Fatalf("next on a dead connection's channel = %v, want its loss at once", err)
	}
}

// The problem is asked of the connection the Runner has now, and a replaced connection is signalled, so the agent reports
// its capabilities again.
func TestReconnectChecksTheNewCoreForProblems(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	rc := newRestartCore(t)
	rc.start("core1", "0.1.17")
	r := reconnecting(t, ctx, rc, ReconnectOptions{Problem: func(_ context.Context, c *Client) string { return "core " + c.hello.Version }})
	if got := r.Problem(ctx); got != "core 0.1.17" {
		t.Fatalf("problem %q", got)
	}
	select {
	case <-r.Reconnected():
		t.Fatal("signalled without a reconnect")
	default:
	}
	rc.stop()
	rc.start("core1", "0.1.23")
	select {
	case <-r.Reconnected():
	case <-ctx.Done():
		t.Fatal("the reconnect was not signalled")
	}
	if got := r.Problem(ctx); got != "core 0.1.23" {
		t.Fatalf("problem after the reconnect %q", got)
	}
}
