package hc

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// The test binary is also a fake `hc` (SM_FAKE_HC=cli) and the core it starts (SM_FAKE_HC=core). Like the real one (S-10,
// S-11) `server start` detaches a core or finds the running one, and `server stop` without a core succeeds.
func TestMain(m *testing.M) {
	switch os.Getenv("SM_FAKE_HC") {
	case "cli":
		if err := fakeCLI(strings.Join(os.Args[1:], " ")); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	case "core":
		fakeCoreProcess()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func fakeCLI(args string) error {
	state, sock := os.Getenv("XDG_STATE_HOME"), os.Getenv("HC_SOCKET")
	f, err := os.OpenFile(filepath.Join(state, "calls"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	fmt.Fprintln(f, args)
	_ = f.Close()
	up := func() bool {
		c, err := net.Dial("unix", sock)
		if err == nil {
			_ = c.Close()
		}
		return err == nil
	}
	switch args {
	case "server start --json":
		if _, err := os.Stat(filepath.Join(state, "slow")); err == nil {
			time.Sleep(500 * time.Millisecond)
		}
		if up() {
			return nil
		}
		cmd := exec.Command(os.Args[0])
		cmd.Env = append(os.Environ(), "SM_FAKE_HC=core")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			return err
		}
	case "server stop":
		// The state file "sigterm" counts the stop commands to end as a unit's stop ends them.
		if b, err := os.ReadFile(filepath.Join(state, "sigterm")); err == nil {
			if n, _ := strconv.Atoi(string(b)); n > 0 {
				_ = os.WriteFile(filepath.Join(state, "sigterm"), []byte(strconv.Itoa(n-1)), 0o600)
				_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
				time.Sleep(10 * time.Second)
			}
		}
		if !up() {
			return nil
		}
		b, err := os.ReadFile(filepath.Join(state, "pid"))
		if errors.Is(err, os.ErrNotExist) {
			return nil // something listens, but no core of ours
		}
		if err != nil {
			return err
		}
		pid, _ := strconv.Atoi(string(b))
		return syscall.Kill(pid, syscall.SIGTERM)
	default:
		return fmt.Errorf("fake hc: %q", args)
	}
	for range 200 {
		if up() {
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return errors.New("fake hc: the core did not start")
}

func fakeCoreProcess() {
	state, sock := os.Getenv("XDG_STATE_HOME"), os.Getenv("HC_SOCKET")
	id := "core1"
	if b, err := os.ReadFile(filepath.Join(state, "id")); err == nil {
		id = string(b)
	}
	_ = os.WriteFile(filepath.Join(state, "pid"), []byte(strconv.Itoa(os.Getpid())), 0o600)
	_ = os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		return
	}
	time.AfterFunc(time.Minute, func() { os.Exit(1) }) // never outlives a broken test for long
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			br := bufio.NewReader(conn)
			if _, err := br.ReadBytes('\n'); err != nil {
				return
			}
			generation := Generation
			if b, err := os.ReadFile(filepath.Join(state, "generation")); err == nil {
				generation, _ = strconv.Atoi(string(b))
			}
			b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 0, "result": Hello{Generation: generation, Version: "0.0.1", Framed: true, Core: Core{ID: id}}})
			_, _ = conn.Write(append(b, '\n'))
			serveStatus(br, conn, state)
		}()
	}
}

// serveStatus answers server.status with the holder the state file "holder" names, none without it, and ignores the rest.
func serveStatus(r io.Reader, w io.Writer, state string) {
	for {
		var hdr [9]byte
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			return
		}
		body := make([]byte, binary.LittleEndian.Uint32(hdr[5:9]))
		if _, err := io.ReadFull(r, body); err != nil {
			return
		}
		var req struct {
			ID     int64  `json:"id"`
			Method string `json:"method"`
		}
		if json.Unmarshal(body, &req) != nil || req.Method != "server.status" {
			continue
		}
		var holder any
		if b, err := os.ReadFile(filepath.Join(state, "holder")); err == nil {
			pid, _ := strconv.Atoi(string(b))
			holder = map[string]any{"current": true, "pid": pid}
		}
		reply(w, req.ID, map[string]any{"holder": holder})
		_ = os.WriteFile(filepath.Join(state, "asked"), []byte("yes"), 0o600)
	}
}

type fakeHC struct {
	t *testing.T
	o CoreOptions
}

func newFakeHC(t *testing.T) *fakeHC {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "smhch-") // a short path (S-0)
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "hc")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nSM_FAKE_HC=cli exec '"+os.Args[0]+"' \"$@\"\n"), 0o700); err != nil { //nolint:gosec // executable
		t.Fatal(err)
	}
	f := &fakeHC{t: t, o: CoreOptions{Binary: bin, Session: "smtest", Socket: filepath.Join(dir, "s.sock"), Home: filepath.Join(dir, "home")}}
	t.Cleanup(func() { f.kill(); _ = os.RemoveAll(dir) })
	return f
}

func (f *fakeHC) state(name string) string {
	b, _ := os.ReadFile(filepath.Join(f.o.Home, "state", name))
	return string(b)
}

// kill ends the core without its CLI knowing: a crash.
func (f *fakeHC) kill() {
	if pid, err := strconv.Atoi(f.state("pid")); err == nil && f.listening() {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
}

func (f *fakeHC) up() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := Dial(ctx, f.o.Socket)
	if err == nil {
		_ = c.Close()
	}
	return err == nil
}

// listening reports whether anything accepts on the socket, whether or not the handshake works.
func (f *fakeHC) listening() bool {
	c, err := net.Dial("unix", f.o.Socket)
	if err == nil {
		_ = c.Close()
	}
	return err == nil
}

// set writes a state file the fake reads.
func (f *fakeHC) set(name, value string) {
	f.t.Helper()
	dir := filepath.Join(f.o.Home, "state")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

// host runs a runner host; ready is closed once it has its core. A test that crashes the core waits for it first: a crash
// during the start is a failed start.
func (f *fakeHC) host(ctx context.Context, startAfter time.Duration) (done <-chan error, ready <-chan struct{}) {
	d, r := make(chan error, 1), &readyLog{Handler: slog.DiscardHandler, ready: make(chan struct{})}
	go func() {
		d <- RunHost(ctx, HostOptions{Core: f.o, Version: "test", StartAfter: startAfter, StopTimeout: 10 * time.Second, Log: slog.New(r)})
	}()
	return d, r.ready
}

type readyLog struct {
	slog.Handler
	ready chan struct{}
	once  sync.Once
}

func (r *readyLog) Enabled(context.Context, slog.Level) bool { return true }

func (r *readyLog) Handle(_ context.Context, rec slog.Record) error {
	if rec.Message == "herdr-core is running" {
		r.once.Do(func() { close(r.ready) })
	}
	return nil
}

func wait(t *testing.T, ready <-chan struct{}) {
	t.Helper()
	select {
	case <-ready:
	case <-time.After(20 * time.Second):
		t.Fatal("the runner host did not start its core")
	}
}

const soon = 20 * time.Millisecond

func result(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(20 * time.Second):
		t.Fatal("the runner host did not end")
		return nil
	}
}

// ADR-0127: the runner host starts the core, brings a crashed one back, and stops it at the end. An external agent that was
// there first waits for the core, gets it back after the crash, and never starts one itself.
func TestRunHostSupervisesTheCore(t *testing.T) {
	f := newFakeHC(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	type dialed struct {
		c   *Client
		err error
	}
	agent := make(chan dialed, 1)
	go func() {
		c, err := WaitCore(ctx, f.o.Socket, nil)
		agent <- dialed{c, err}
	}()
	time.Sleep(100 * time.Millisecond) // several attempts
	if f.state("calls") != "" || f.up() {
		t.Fatalf("a waiting agent started a core: %q", f.state("calls"))
	}

	done, ready := f.host(ctx, soon)
	wait(t, ready)
	d := <-agent
	if d.err != nil {
		t.Fatal(d.err)
	}
	r := NewReconnecting(ctx, d.c, ReconnectOptions{MinBackoff: time.Millisecond, MaxBackoff: 10 * time.Millisecond})
	defer r.Close()
	if owner, err := ReadCoreOwner(f.o.Home); err != nil || owner == nil || owner.Owner != OwnerRunnerHost || owner.PID != os.Getpid() || owner.Version != "test" {
		t.Fatalf("owner %+v %v", owner, err)
	}

	first, before := f.state("pid"), r.client()
	f.kill()
	eventually(t, "the host brings the core back and the agent reconnects", func() bool {
		return f.state("pid") != first && r.client() != before && r.client().Err() == nil
	})
	if got := strings.Count(f.state("calls"), "server start"); got != 2 {
		t.Fatalf("%d starts, want the host's two: %q", got, f.state("calls"))
	}

	cancel()
	if err := result(t, done); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the core stops with its host", func() bool { return !f.up() })
	if !strings.HasSuffix(f.state("calls"), "server stop\n") {
		t.Fatalf("calls %q", f.state("calls"))
	}
	if owner, err := ReadCoreOwner(f.o.Home); err != nil || owner != nil {
		t.Fatalf("the lock outlives its host: %+v %v", owner, err)
	}
}

// Two hosts, or a host and an embedded agent, never run cores on one state directory. The refused one touches nothing.
func TestRunHostRefusesASecondOwner(t *testing.T) {
	f := newFakeHC(t)
	lock, err := LockCore(t.Context(), f.o.Home, CoreOwner{Owner: OwnerAgent, Version: "old"})
	if err != nil {
		t.Fatal(err)
	}
	refused, _ := f.host(t.Context(), soon)
	if err := result(t, refused); !errors.Is(err, ErrCoreOwned) || !strings.Contains(err.Error(), "agent old (pid "+strconv.Itoa(os.Getpid())+")") {
		t.Fatalf("err = %v", err)
	}
	if f.state("calls") != "" {
		t.Fatalf("the refused host ran hc: %q", f.state("calls"))
	}
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done, ready := f.host(ctx, soon) // the owner left
	wait(t, ready)
	cancel()
	if err := result(t, done); err != nil {
		t.Fatal(err)
	}
}

// A core with another ID lost the old one's state: the host can't manage the old programs any more, so it ends (and its unit
// or container ends them).
func TestRunHostEndsWhenTheCoreChanged(t *testing.T) {
	f := newFakeHC(t)
	done, ready := f.host(t.Context(), soon)
	wait(t, ready)
	if err := os.WriteFile(filepath.Join(f.o.Home, "state", "id"), []byte("core2"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.kill()
	if err := result(t, done); !errors.Is(err, ErrCoreChanged) {
		t.Fatalf("err = %v", err)
	}
}

// A core that died together with the host's stop signal is not started again: only the unit or container ends its programs.
func TestRunHostStopWithoutACore(t *testing.T) {
	f := newFakeHC(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done, ready := f.host(ctx, time.Minute)
	wait(t, ready)
	f.kill()
	eventually(t, "the core is gone", func() bool { return !f.up() })
	cancel()
	if err := result(t, done); err != nil {
		t.Fatal(err)
	}
	if got := f.state("calls"); got != "server start --json\nserver stop\n" {
		t.Fatalf("calls %q", got)
	}
}

// systemd signals every process of a stopping unit, also a stop command the host has just started: the host runs it
// again, so a core outside the unit, which got no signal, still stops.
func TestRunHostStopsAgainWhenTheStopCommandIsSignalled(t *testing.T) {
	f := newFakeHC(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done, ready := f.host(ctx, time.Minute)
	wait(t, ready)
	f.set("sigterm", "2")
	cancel()
	if err := result(t, done); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the core stops with its host", func() bool { return !f.listening() })
	if got := strings.Count(f.state("calls"), "server stop\n"); got != 3 {
		t.Fatalf("%d stops, want the two signalled ones and the third: %q", got, f.state("calls"))
	}
}

// A stop command that keeps being ended is not run for ever.
func TestStopCoreGivesUp(t *testing.T) {
	f := newFakeHC(t)
	if err := os.MkdirAll(filepath.Join(f.o.Home, "state"), 0o700); err != nil {
		t.Fatal(err)
	}
	f.set("sigterm", "100")
	err := StopCore(t.Context(), f.o)
	if err == nil || !terminated(err) || strings.Count(f.state("calls"), "server stop\n") != stopTries {
		t.Fatalf("err %v after calls %q", err, f.state("calls"))
	}
}

// A core that fails the handshake is still running (another protocol generation after an upgrade, say): the host stops it.
func TestRunHostStopsACoreItCannotTalkTo(t *testing.T) {
	f := newFakeHC(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done, ready := f.host(ctx, time.Minute)
	wait(t, ready)
	f.set("generation", strconv.Itoa(Generation+1))
	cancel()
	if err := result(t, done); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the core stops with its host", func() bool { return !f.listening() })
}

// A socket that accepts and never answers doesn't keep the host from its stop signal.
func TestRunHostStopDuringASilentProbe(t *testing.T) {
	f := newFakeHC(t)
	ln, err := net.Listen("unix", f.o.Socket)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 16)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			select {
			case accepted <- conn: // held open, never answered
			default:
				_ = conn.Close()
			}
		}
	}()
	if err := os.MkdirAll(filepath.Join(f.o.Home, "state"), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done, _ := f.host(ctx, soon)
	select {
	case conn := <-accepted:
		defer conn.Close()
	case <-time.After(20 * time.Second):
		t.Fatal("the runner host did not probe the socket")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(probeTimeout - time.Second): // the stop, not the probe's own limit
		t.Fatal("the runner host ignored its stop")
	}
	if got := f.state("calls"); got != "server stop\n" {
		t.Fatalf("calls %q", got)
	}
}

// A stop that arrives during a start lets the start finish, then stops the core: none is left half started.
func TestRunHostStopDuringAStart(t *testing.T) {
	f := newFakeHC(t)
	f.set("slow", "")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done, _ := f.host(ctx, soon)
	eventually(t, "the start begins", func() bool { return f.state("calls") != "" })
	cancel()
	if err := result(t, done); err != nil {
		t.Fatal(err)
	}
	if got := f.state("calls"); got != "server start --json\nserver stop\n" {
		t.Fatalf("calls %q", got)
	}
	eventually(t, "no core is left", func() bool { return !f.listening() })
}

func TestWaitCoreEndsWithItsContext(t *testing.T) {
	f := newFakeHC(t)
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if c, err := WaitCore(ctx, f.o.Socket, nil); c != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("%v %v", c, err)
	}
}
