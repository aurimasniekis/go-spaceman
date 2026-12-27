package agent

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/runner"
)

// A central that lost records while the agent stayed up (restored from a backup) is noticed at the reconnect, for ended
// runs too, which send nothing more: the node asks what central holds, and takes a lower answer than the earlier
// connection's as a loss to re-ship.
func TestReconnectReshipsWhatCentralLost(t *testing.T) {
	e := newShipEnv(t)
	for _, id := range []string{"run_0", "run_1"} {
		e.run(id)
		e.add(id, 600)
		e.endRun(id)
	}
	var cut atomic.Bool
	e.drop = func(proto.Envelope) bool { return cut.CompareAndSwap(true, false) }
	e.base = map[string]uint64{}
	e.connect()
	e.whole("run_0", 1, 600)
	e.whole("run_1", 1, 600)
	e.idle()

	// Central comes back with less of run_0.
	e.stored["run_0"], e.base["run_0"] = nil, 300
	cut.Store(true)
	_ = e.a.send(context.Background(), proto.TypeHeartbeat, proto.Heartbeat{})
	e.drain("run_0", 300)
	if s := e.stored["run_0"]; s[0] != 301 || s[len(s)-1] != 600 {
		t.Fatalf("run_0 re-shipped %d..%d, want 301..600", s[0], s[len(s)-1])
	}
	e.idle()
	if n := len(e.stored["run_1"]); n != 600 {
		t.Fatalf("central holds %d records of run_1", n)
	}
}

// reconnect cuts the connection and returns once the agent is connected again.
func (e *shipEnv) reconnect(cut *atomic.Bool) {
	e.t.Helper()
	e.a.mu.Lock()
	seq := e.a.connSeq
	e.a.mu.Unlock()
	cut.Store(true)
	_ = e.a.send(context.Background(), proto.TypeHeartbeat, proto.Heartbeat{})
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		e.a.mu.Lock()
		up := e.a.connected && e.a.connSeq > seq
		e.a.mu.Unlock()
		if up {
			return
		}
		if time.Now().After(deadline) {
			e.t.Fatal("not reconnected")
		}
	}
}

// liveRun is run with a program in the runner, so that the run stays live across connections.
func (e *shipEnv) liveRun(id string) {
	e.t.Helper()
	e.run(id)
	p, err := e.a.o.Runner.Start(context.Background(), runner.Spec{Name: RunName(id), Argv: []string{"/bin/true"},
		Labels: map[string]string{"spaceman.managed": "1", "spaceman.run": id}})
	if err != nil {
		e.t.Fatal(err)
	}
	row, err := e.a.j.getRun(context.Background(), id)
	if err == nil {
		row.State, row.Desired, row.TerminalID = proto.RunRunning, "running", p.ID
		err = e.a.j.updateRun(context.Background(), row)
	}
	if err != nil {
		e.t.Fatal(err)
	}
}

// A live run that writes on after the reconnect does not hide what central lost: its output waits until central said
// what it holds.
func TestLiveRunDoesNotHideWhatCentralLost(t *testing.T) {
	e := newShipEnv(t)
	e.liveRun("run_r")
	e.add("run_r", 600)
	var cut atomic.Bool
	e.drop = func(proto.Envelope) bool { return cut.CompareAndSwap(true, false) }
	e.connect()
	e.whole("run_r", 1, 600)
	e.idle()

	e.stored["run_r"], e.base = nil, map[string]uint64{"run_r": 300}
	e.reconnect(&cut)
	e.live("run_r", e.add("run_r", 1))
	e.drain("run_r", 301)
	e.idle()
	want := make([]uint64, 0, 301)
	for s := uint64(301); s <= 601; s++ {
		want = append(want, s)
	}
	if s := e.stored["run_r"]; !slices.Equal(s, want) {
		t.Fatalf("central stored %d records, %v…, want 301..601", len(s), s[:min(3, len(s))])
	}
}

// A central that does not answer what it holds does not keep a live run's output back for good.
func TestUnansweredQuestionLetsLiveOutputGo(t *testing.T) {
	old := seqKnownWait
	seqKnownWait = 200 * time.Millisecond
	t.Cleanup(func() { seqKnownWait = old })
	e := newShipEnv(t)
	e.liveRun("run_r")
	e.add("run_r", 10)
	var cut, mute atomic.Bool
	e.drop = func(proto.Envelope) bool { return cut.CompareAndSwap(true, false) }
	e.lose = func(c proto.RecordingChunk) bool { return mute.Load() && len(c.Records) == 0 }
	e.connect()
	e.whole("run_r", 1, 10)
	e.idle()

	mute.Store(true)
	e.reconnect(&cut)
	e.live("run_r", e.add("run_r", 1))
	e.whole("run_r", 1, 11)
}

// After a reconnect the node asks about one ended run at a time: the next question waits for the answer.
func TestRecordingQuestionsWaitForTheirAnswer(t *testing.T) {
	old := seqProbeEvery
	t.Cleanup(func() { seqProbeEvery = old })
	e := newShipEnv(t)
	seqProbeEvery = time.Hour // no question is repeated
	for _, id := range []string{"run_0", "run_1", "run_2"} {
		e.run(id)
		e.add(id, 1)
		e.endRun(id)
	}
	var cut, mute atomic.Bool
	e.drop = func(proto.Envelope) bool { return cut.CompareAndSwap(true, false) }
	e.connect()
	for _, id := range []string{"run_0", "run_1", "run_2"} {
		e.whole(id, 1, 1)
	}
	e.idle()

	asked := map[string]int{}
	mute.Store(true)
	e.lose = func(c proto.RecordingChunk) bool { asked[c.RunID]++; return mute.Load() }
	e.reconnect(&cut)
	for wait := time.After(300 * time.Millisecond); ; {
		select {
		case env := <-e.fc.msgs:
			e.apply(env)
			continue
		case <-wait:
		}
		break
	}
	if len(asked) != 1 {
		t.Fatalf("asked %v without an answer, want one run", asked)
	}
	mute.Store(false)
	for id := range asked {
		e.a.recordingAck(proto.RecordingAck{RunID: id, Seq: 1})
	}
	for deadline := time.After(10 * time.Second); len(asked) < 3; {
		select {
		case env := <-e.fc.msgs:
			e.apply(env)
		case <-deadline:
			t.Fatalf("asked %v", asked)
		}
	}
}
