package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/harness"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/runner"
	"github.com/aurimasniekis/go-spaceman/internal/runner/runnertest"
)

// stubbornRunner keeps its programs alive through an interrupt and a kill, as an idle program that ignores Esc does, and
// counts both.
type stubbornRunner struct {
	*runnertest.Fake
	mu         sync.Mutex
	interrupts int
	kills      int
}

func (s *stubbornRunner) Interrupt(context.Context, string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.interrupts++
	return "", nil
}

func (s *stubbornRunner) Kill(ctx context.Context, id string) (*runner.Process, error) {
	s.mu.Lock()
	s.kills++
	s.mu.Unlock()
	return s.Get(ctx, id)
}

func (s *stubbornRunner) counts() (interrupts, kills int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.interrupts, s.kills
}

// ackLog records the acks the node sends on its connection, in order.
type ackLog struct {
	mu   sync.Mutex
	acks []proto.Ack
}

// listenAcks collects the acks the node sends on fc from now on.
func listenAcks(fc *wsCentral) *ackLog {
	l := &ackLog{}
	go func() {
		for env := range fc.msgs {
			var a proto.Ack
			if env.Type == proto.TypeAck && env.Decode(&a) == nil {
				l.mu.Lock()
				l.acks = append(l.acks, a)
				l.mu.Unlock()
			}
		}
	}()
	return l
}

// results lists the results of the acks of one command, in the order the node sent them.
func (l *ackLog) results(cmd string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, a := range l.acks {
		if a.CommandID == cmd {
			out = append(out, a.Result)
		}
	}
	return out
}

// Review of PR #492: a second run.stop with its own idempotency key for a run that is still live is executed, not acked as a
// duplicate. The same command again (same ID and key) is the duplicate: the node acks it as one and runs nothing.
func TestRepeatStopWithNewKeyIsExecutedOnLiveRun(t *testing.T) {
	var sr *stubbornRunner
	a, _ := ccAgent(t, t.TempDir(), nil, func(o *Options) {
		sr = &stubbornRunner{Fake: runnertest.New()}
		o.Runner = sr
	})
	// The acks go over a connection: the node acks a repeat as a duplicate on the wire.
	fc := newWSCentral(t, proto.MinorDialog)
	startAgent(t, a, fc, clock.System{})
	fc.next(t, proto.TypeHello)
	waitFor(t, "connected", func() bool { return a.protocolAtLeast(proto.MinorDialog) })
	acks := listenAcks(fc)
	ctx := context.Background()
	// Commands are validated (proto.Command.Validate): the IDs take the real shapes.
	const space = "spc_abcdefghijklmnopqrstuvwxyz"
	runID := fmt.Sprintf("run_%026d", 1)
	a.mu.Lock()
	a.leases[space] = leaseRow{SpaceID: space, Generation: 1, ExpiresAt: time.Now().Add(time.Hour), Workdir: "cc"}
	a.mu.Unlock()
	a.launch(ctx, proto.Command{CommandID: fmt.Sprintf("cmd_%026d", 0), Kind: proto.CmdLaunch, SpaceID: space, RunID: runID, Generation: 1},
		proto.LaunchPayload{Harness: harness.KindClaude, Kind: "worker", Role: "implementor", InstanceID: "ins_cc", Prompt: "hello"})
	if getRun(t, a, runID).TerminalID == "" {
		t.Fatal("the run did not start")
	}
	cmd := func(n int) string { return fmt.Sprintf("cmd_%026d", n) }
	stop := func(n int, key string) proto.Command {
		payload, _ := json.Marshal(proto.StopPayload{Mode: "interrupt", Grace: 1, Reason: "again"})
		return proto.Command{CommandID: cmd(n), Kind: proto.CmdStop, SpaceID: space, RunID: runID, Generation: 1,
			IdempotencyKey: key, Payload: payload}
	}

	a.command(ctx, stop(1, "stop:"+runID+":interrupt:1"))
	waitFor(t, "the first interrupt", func() bool { i, _ := sr.counts(); return i == 1 })
	waitFor(t, "the first stop's kill fallback", func() bool { _, k := sr.counts(); return k == 1 })
	waitFor(t, "the first stop's ack", func() bool { return len(acks.results(cmd(1))) == 1 })

	// The same command again is a duplicate: acked as one, and nothing is executed. The ack is what the test asserts,
	// because the stop itself runs on a goroutine that a repeat would only reach later.
	a.command(ctx, stop(1, "stop:"+runID+":interrupt:1"))
	waitFor(t, "the repeat's ack", func() bool { return len(acks.results(cmd(1))) == 2 })
	if got := acks.results(cmd(1)); !slices.Equal(got, []string{proto.AckAccepted, proto.AckDuplicate}) {
		t.Fatalf("acks of the repeated command %v, want accepted then duplicate", got)
	}

	a.command(ctx, stop(2, "stop:"+runID+":interrupt:2"))
	waitFor(t, "the second interrupt", func() bool { i, _ := sr.counts(); return i == 2 })
	if p, err := sr.Get(ctx, getRun(t, a, runID).TerminalID); err != nil || p.State != runner.StateLive {
		t.Fatalf("the program should still be live after the stops: %+v, %v", p, err)
	}
}
