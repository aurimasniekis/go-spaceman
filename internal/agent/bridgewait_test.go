package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/runner/runnertest"
)

const bridgeToken = "run-token-value"

// scriptedAgent listens on socket and gives each connection's request to answer; a nil response closes the connection
// without one. The returned channel holds the requests read.
func scriptedAgent(t *testing.T, socket string, answer func(n int) *bridgeResponse) <-chan bridgeRequest {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	got := make(chan bridgeRequest, 64)
	go func() {
		for n := 0; ; n++ {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			var req bridgeRequest
			line, _ := bufio.NewReader(c).ReadBytes('\n')
			_ = json.Unmarshal(line, &req)
			got <- req
			if res := answer(n); res != nil {
				_ = json.NewEncoder(c).Encode(res)
			}
			_ = c.Close()
		}
	}()
	return got
}

// shortSocket is a unix socket path short enough for every platform.
func shortSocket(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "br")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "b.sock")
}

func TestCallAgentWaitsForTheSocket(t *testing.T) {
	socket := shortSocket(t)
	type out struct {
		res bridgeResponse
		err error
	}
	done := make(chan out, 1)
	go func() {
		res, err := callAgent(context.Background(), socket, bridgeRequest{Tool: "whoami"}, 10*time.Second)
		done <- out{res, err}
	}()
	select {
	case o := <-done:
		t.Fatalf("answered without an agent: %+v %v", o.res, o.err)
	case <-time.After(300 * time.Millisecond):
	}
	got := scriptedAgent(t, socket, func(n int) *bridgeResponse {
		if n < 2 {
			return &restartingResponse
		}
		return &bridgeResponse{OK: true}
	})
	if o := <-done; o.err != nil || !o.res.OK {
		t.Fatalf("after the agent came back: %+v %v", o.res, o.err)
	}
	if len(got) != 3 {
		t.Fatalf("requests %d, want 3", len(got))
	}
}

func TestCallAgentGivesUp(t *testing.T) {
	socket := shortSocket(t)
	_, err := callAgent(context.Background(), socket, bridgeRequest{Tool: "whoami"}, 300*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "did not come back within 300ms, so the call was not made") {
		t.Fatalf("no agent: %v", err)
	}
	// Without a wait it fails at once, as before.
	if _, err := callAgent(context.Background(), socket, bridgeRequest{Tool: "whoami"}, 0); err == nil || !strings.Contains(err.Error(), "not reachable") {
		t.Fatalf("no wait: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := callAgent(ctx, socket, bridgeRequest{Tool: "whoami"}, time.Minute); err == nil || !strings.Contains(err.Error(), "canceled while waiting") {
		t.Fatalf("canceled: %v", err)
	}
}

func TestCallAgentDoesNotRepeatASentCall(t *testing.T) {
	socket := shortSocket(t)
	got := scriptedAgent(t, socket, func(int) *bridgeResponse { return nil })
	_, err := callAgent(context.Background(), socket, bridgeRequest{Tool: "spaceman_inbox_add"}, 10*time.Second)
	if err == nil || !strings.Contains(err.Error(), callMayHaveRun) {
		t.Fatalf("lost call: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("the call was sent %d times", len(got))
	}
}

// restartableAgent is an agent on the journal at dir, as a newly started agent process is.
func restartableAgent(t *testing.T, dir string) *Agent {
	t.Helper()
	j, err := OpenJournal(context.Background(), filepath.Join(dir, "journal"), nil, clock.System{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = j.Close() })
	return New(j, Options{DataDir: dir, Clock: clock.System{}})
}

// A call made while the agent is down is held until the next agent listens and central has welcomed it, and then
// answered by central (ADR-0127).
func TestToolCallWaitsForARestartingAgent(t *testing.T) {
	dir, runID := t.TempDir(), ids.New(ids.Run)
	first := restartableAgent(t, dir)
	if err := first.j.insertRun(context.Background(), runRow{RunID: runID, SpaceID: ids.New(ids.Space), Generation: 1,
		TerminalName: RunName(runID), InstanceID: ids.New(ids.Instance), Desired: "running", State: proto.RunRunning}); err != nil {
		t.Fatal(err)
	}
	if err := first.rememberRunToken(context.Background(), runID, bridgeToken); err != nil {
		t.Fatal(err)
	}
	if err := first.j.Close(); err != nil {
		t.Fatal(err)
	}
	socket := shortSocket(t)
	req := bridgeRequest{Run: runID, Token: bridgeToken, Tool: "spaceman_inbox_add"}

	// The agent is down, and central refuses the next one until it is up.
	done := make(chan bridgeResponse, 1)
	go func() {
		res, err := callAgent(context.Background(), socket, req, 30*time.Second)
		if err != nil {
			res = bridgeResponse{Error: err.Error()}
		}
		done <- res
	}()
	fc := newUFCentral(t, proto.MaxMinor)
	fc.refuse.Store(true)
	second := restartableAgent(t, dir)
	second.o.Runner = runnertest.New()
	second.launching = map[string]int{runID: 1} // the fake runner has no program: keep the reconcile off the run
	second.o.BridgeSocket, second.o.CentralURL, second.o.Credential = socket, fc.srv.URL, "spaceman_nd_test"
	second.o.ReconnectMax = 20 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { _ = second.Run(ctx); close(stopped) }()
	t.Cleanup(func() {
		cancel()
		<-stopped
	})
	select {
	case res := <-done:
		t.Fatalf("answered before central's welcome: %+v", res)
	case <-time.After(500 * time.Millisecond):
	}
	fc.refuse.Store(false)
	timeout := time.After(20 * time.Second)
	for {
		select {
		case env := <-fc.msgs:
			if env.Type != proto.TypeToolCall {
				continue
			}
			var call proto.ToolCall
			if err := env.Decode(&call); err != nil {
				t.Fatal(err)
			}
			fc.send(t, proto.TypeToolResult, proto.ToolResult{CallID: call.CallID, OK: true, Result: json.RawMessage(`{"id":"inb_x"}`)})
		case res := <-done:
			if !res.OK || string(res.Result) != `{"id":"inb_x"}` {
				t.Fatalf("after the restart: %+v", res)
			}
			return
		case <-timeout:
			t.Fatal("the call was not answered")
		}
	}
}

// Only a freshly started agent holds calls back: after a welcome, or long after the start, a call without central fails
// at once, and whoami never waits.
func TestBridgeAnswersRestarting(t *testing.T) {
	runID := ids.New(ids.Run)
	a := restartableAgent(t, t.TempDir())
	if err := a.j.insertRun(context.Background(), runRow{RunID: runID, SpaceID: ids.New(ids.Space), Generation: 1,
		TerminalName: RunName(runID), InstanceID: ids.New(ids.Instance), Desired: "running", State: proto.RunRunning}); err != nil {
		t.Fatal(err)
	}
	if err := a.rememberRunToken(context.Background(), runID, bridgeToken); err != nil {
		t.Fatal(err)
	}
	call := func(ctx context.Context, tool string) bridgeResponse {
		return a.bridgeCall(ctx, bridgeRequest{Run: runID, Token: bridgeToken, Tool: tool})
	}
	ctx := context.Background()
	a.bridgeSince = time.Now()
	for _, tool := range []string{"spaceman_inbox_add", proto.ToolCatalog, proto.ToolAttachmentSave, proto.ToolAttachmentUpload} {
		if res := call(ctx, tool); res.Code != codeRestarting {
			t.Fatalf("%s just after the start: %+v", tool, res)
		}
	}
	if res := call(ctx, "whoami"); !res.OK {
		t.Fatalf("whoami: %+v", res)
	}
	a.welcomed = true
	if res := call(ctx, "spaceman_inbox_add"); res.Code != "unavailable" {
		t.Fatalf("central lost after a welcome: %+v", res)
	}
	a.welcomed, a.bridgeSince = false, time.Now().Add(-bridgeRestartWait)
	if res := call(ctx, "spaceman_inbox_add"); res.Code != "unavailable" {
		t.Fatalf("central away long after the start: %+v", res)
	}
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	if res := call(stopped, "whoami"); res.Code != codeRestarting {
		t.Fatalf("stopping agent: %+v", res)
	}
}
