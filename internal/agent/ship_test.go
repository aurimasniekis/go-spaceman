package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/recording"
	"github.com/aurimasniekis/go-spaceman/internal/runner"
)

func TestShipPartsStayInsideAMessage(t *testing.T) {
	raw := func(n int) json.RawMessage { return json.RawMessage(`"` + strings.Repeat("x", n-2) + `"`) }
	// 22 MB of output in one flush interval, as a burst of 64 KiB records: no message may pass MaxMessage.
	var raws []json.RawMessage
	for range 22 << 20 >> 16 {
		raws = append(raws, raw(64<<10*4/3))
	}
	parts := shipParts(raws, shipChunkBytes)
	n := 0
	for _, p := range parts {
		size := 0
		for _, r := range p {
			size += len(r)
		}
		if size > shipChunkBytes {
			t.Fatalf("part of %d bytes", size)
		}
		b, err := proto.Encode("msg_x", proto.TypeRecording, time.Now(), proto.RecordingChunk{RunID: "run_x", SpaceID: "spc_x", Records: p})
		if err != nil || len(b) > proto.MaxMessage {
			t.Fatalf("message of %d bytes: %v", len(b), err)
		}
		n += len(p)
	}
	if n != len(raws) || len(parts) < 20 {
		t.Fatalf("%d records in %d parts", n, len(parts))
	}
	// Order is kept, a record larger than the limit goes alone, and nothing gives no parts.
	parts = shipParts([]json.RawMessage{raw(10), raw(30), raw(10), raw(10)}, 20)
	if len(parts) != 3 || len(parts[0]) != 1 || len(parts[1]) != 1 || len(parts[2]) != 2 {
		t.Fatalf("parts %v", parts)
	}
	if shipParts(nil, 20) != nil {
		t.Fatal("parts of nothing")
	}
}

// The reconnect catch-up re-ships a recording in batches of 256 records; with large records a batch is far over
// proto.MaxMessage. A central that enforces the limit (as the real one does) receives every record, in order, in
// messages inside it.
func TestCatchUpShipsLargeRecordingInBoundedMessages(t *testing.T) {
	dir := t.TempDir()
	a, _ := ccAgent(t, dir, nil, nil)
	ctx := context.Background()
	row := runRow{RunID: "run_big", SpaceID: ccSpace, Generation: 1, Kind: "worker", Role: "implementor", Harness: "claude-code", TerminalName: RunName("run_big")}
	if err := a.j.insertRun(ctx, row); err != nil {
		t.Fatal(err)
	}
	row.State, row.Desired = proto.RunExited, "stopped"
	if err := a.j.updateRun(ctx, row); err != nil {
		t.Fatal(err)
	}
	w, err := recording.Open(recording.Options{Dir: a.RecordingDir("run_big")})
	if err != nil {
		t.Fatal(err)
	}
	const n = 400 // 48 KiB each: a 256-record batch is about 16 MiB of JSON
	for i := range n {
		if err := w.Add(recording.Record{Kind: recording.KindOut, Data: bytes.Repeat([]byte{byte('a' + i%26)}, 48<<10)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	fc := newWSCentral(t, proto.MaxMinor)
	runAgent(t, a, fc)
	var seqs []uint64
	// The test is about message bounds and ordering, not throughput, and 19 MiB of JSON takes a variable time under
	// -race on a loaded machine. So the bound is a stall: no chunk for 20 s fails it, however long the whole takes.
	const stall = 20 * time.Second
	timer := time.NewTimer(stall)
	defer timer.Stop()
	for len(seqs) < n {
		select {
		case env := <-fc.msgs:
			if env.Type == proto.TypeHello && len(seqs) > 0 {
				t.Fatal("the node reconnected: central closed the connection")
			}
			if env.Type != proto.TypeRecording {
				continue
			}
			var c proto.RecordingChunk
			if err := env.Decode(&c); err != nil {
				t.Fatal(err)
			}
			for _, raw := range c.Records {
				var r recording.Record
				if err := json.Unmarshal(raw, &r); err != nil {
					t.Fatal(err)
				}
				seqs = append(seqs, r.Seq)
			}
			// Central answers every message with what it holds, the catch-up's empty probe included.
			a.recordingAck(proto.RecordingAck{RunID: c.RunID, Seq: uint64(len(seqs))})
			timer.Reset(stall)
		case <-timer.C:
			t.Fatalf("central received %d of %d records, then nothing for %s", len(seqs), n, stall)
		}
	}
	for i, s := range seqs {
		if s != uint64(i+1) {
			t.Fatalf("record %d has seq %d", i, s)
		}
	}
}

// shipEnv is an agent connected to a fake central that keeps, per run, what central's writer keeps: records above the
// last sequence it stored, in arrival order (Writer.Append).
type shipEnv struct {
	t      *testing.T
	a      *Agent
	fc     *wsCentral
	stored map[string][]uint64
	// base is what central held of a run before this test's records (not in stored): the sequence it acknowledges
	// and applies above.
	base   map[string]uint64
	writer map[string]*recording.Writer
	// lose, when set, is asked about each recording message central receives: true loses it (not stored, not
	// acknowledged), as if it went with its connection.
	lose func(c proto.RecordingChunk) bool
	// gone answers each recording message of a listed run with a recording.ack carrying that reason (a central at
	// minor 19 or later that will never store the run's recording, ADR-0114); refused runs get no answer at all (an
	// older central refusing a run that is not the node's); deleted runs are acked up to the message's highest
	// sequence and nothing is stored (an older central whose copy of the run was deleted: a probe is answered 0).
	// got counts the recording messages central received per run.
	gone    map[string]string
	refused map[string]bool
	deleted map[string]bool
	got     map[string]int
	gotRecs map[string]int
	// drop, when set, closes the connection on a message, losing it (wsCentral.drop); skip loses it and keeps the
	// connection (wsCentral.skip).
	drop func(env proto.Envelope) bool
	skip func(env proto.Envelope) bool
}

func newShipEnv(t *testing.T) *shipEnv {
	a, _ := ccAgent(t, t.TempDir(), nil, nil)
	oldProbe := seqProbeEvery
	seqProbeEvery = 20 * time.Millisecond // the catch-up asks central for its sequence (an empty message) this often
	t.Cleanup(func() { sendRecordingHook, shipBatchHook, seqProbeEvery = nil, nil, oldProbe })
	return &shipEnv{t: t, a: a, stored: map[string][]uint64{}, writer: map[string]*recording.Writer{}}
}

// run journals a run (before connect, or during a pass: the agent journals a run before its program starts).
func (e *shipEnv) run(id string) {
	e.t.Helper()
	row := runRow{RunID: id, SpaceID: ccSpace, Generation: 1, Kind: "worker", Role: "implementor", Harness: "claude-code", TerminalName: RunName(id)}
	if err := e.a.j.insertRun(context.Background(), row); err != nil {
		e.t.Fatal(err)
	}
	w, err := recording.Open(recording.Options{Dir: e.a.RecordingDir(id)})
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = w.Close() })
	e.writer[id] = w
}

// add records n output records of a run locally, as its recorder does before shipping them.
func (e *shipEnv) add(id string, n int) []recording.Record { return e.addSized(id, n, 1) }

// addSized is add with records of size bytes each.
func (e *shipEnv) addSized(id string, n, size int) []recording.Record {
	e.t.Helper()
	var out []recording.Record
	for range n {
		r, err := e.writer[id].AddRecord(recording.Record{Kind: recording.KindOut, Data: bytes.Repeat([]byte("x"), size)})
		if err != nil {
			e.t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := e.writer[id].Flush(); err != nil {
		e.t.Fatal(err)
	}
	return out
}

func (e *shipEnv) live(id string, recs []recording.Record) {
	e.a.shipLive(context.Background(), id, ccSpace, recs)
}

// connect connects the agent and returns once central's welcome started the first pass.
func (e *shipEnv) connect() {
	e.t.Helper()
	e.fc = newWSCentral(e.t, proto.MaxMinor)
	e.fc.drop, e.fc.skip = e.drop, e.skip
	e.a.o.ReconnectMax = 10 * time.Millisecond
	runAgent(e.t, e.a, e.fc)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		e.a.mu.Lock()
		up := e.a.connected
		e.a.mu.Unlock()
		if up {
			return
		}
		if time.Now().After(deadline) {
			e.t.Fatal("not connected")
		}
	}
}

// isBatch is a recording message with records in it (an empty one is the catch-up's probe for central's sequence).
func isBatch(env proto.Envelope) bool {
	if env.Type != proto.TypeRecording {
		return false
	}
	var c proto.RecordingChunk
	return env.Decode(&c) == nil && len(c.Records) > 0
}

// apply stores what a recording message holds, as central's writer does, and acknowledges what it holds (a message
// lost by e.lose is neither).
func (e *shipEnv) apply(env proto.Envelope) {
	if env.Type != proto.TypeRecording {
		return
	}
	var c proto.RecordingChunk
	if err := env.Decode(&c); err != nil {
		e.t.Fatal(err)
	}
	if e.lose != nil && e.lose(c) {
		return
	}
	if e.got == nil {
		e.got = map[string]int{}
	}
	e.got[c.RunID]++
	if e.gotRecs == nil {
		e.gotRecs = map[string]int{}
	}
	e.gotRecs[c.RunID] += len(c.Records)
	switch {
	case e.gone[c.RunID] != "":
		e.a.recordingAck(proto.RecordingAck{RunID: c.RunID, Gone: e.gone[c.RunID]})
		return
	case e.refused[c.RunID]:
		return
	case e.deleted[c.RunID]:
		var high uint64
		for _, raw := range c.Records {
			var r recording.Record
			_ = json.Unmarshal(raw, &r)
			high = max(high, r.Seq)
		}
		e.a.recordingAck(proto.RecordingAck{RunID: c.RunID, Seq: high})
		return
	}
	for _, raw := range c.Records {
		var r recording.Record
		_ = json.Unmarshal(raw, &r)
		if r.Seq > e.top(c.RunID) {
			e.stored[c.RunID] = append(e.stored[c.RunID], r.Seq)
		}
	}
	// Central acknowledges what it stored (RecordingAck), as the real one does after applying a message, an
	// empty one (the catch-up's probe for central's sequence) included.
	e.a.recordingAck(proto.RecordingAck{RunID: c.RunID, Seq: e.top(c.RunID)})
}

// top is the highest sequence central holds of a run.
func (e *shipEnv) top(id string) uint64 {
	if s := e.stored[id]; len(s) > 0 {
		return s[len(s)-1]
	}
	return e.base[id]
}

// drain applies the recording messages central has received until it holds want records of the run, or fails.
func (e *shipEnv) drain(id string, want int) {
	e.t.Helper()
	deadline := time.After(10 * time.Second)
	for len(e.stored[id]) < want {
		select {
		case env := <-e.fc.msgs:
			e.apply(env)
		case <-deadline:
			e.t.Fatalf("central stored %d records of %s, want %d (last %v)", len(e.stored[id]), id, want, tailOf(e.stored[id]))
		}
	}
}

func tailOf(s []uint64) []uint64 { return s[max(0, len(s)-5):] }

// whole checks that central stored exactly from..to of a run, in order: nothing lost or out of order.
func (e *shipEnv) whole(id string, from, to uint64) {
	e.t.Helper()
	e.drain(id, int(to-from+1))
	for i, s := range e.stored[id] {
		if s != from+uint64(i) {
			e.t.Fatalf("central stored %s %v…, want %d-%d", id, e.stored[id][max(0, i-3):min(len(e.stored[id]), i+3)], from, to)
		}
	}
}

// idle waits until no catch-up pass runs.
func (e *shipEnv) idle() {
	e.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; {
		// Central keeps answering meanwhile: the pass asks it for its sequence and sends what it holds back.
		select {
		case env := <-e.fc.msgs:
			e.apply(env)
		case <-time.After(5 * time.Millisecond):
		}
		e.a.mu.Lock()
		busy := e.a.catching
		e.a.mu.Unlock()
		if !busy {
			return
		}
		if time.Now().After(deadline) {
			e.t.Fatal("the catch-up pass did not end")
		}
	}
}

// A live shipment between two batches of the run's catch-up waits: arriving first, it would make central drop the
// batches still to come.
func TestLiveShipmentWaitsForTheCatchUpBatches(t *testing.T) {
	e := newShipEnv(t)
	e.run("run_r")
	e.add("run_r", 600) // three batches
	once := false
	shipBatchHook = func(id string, batch int) {
		if batch == 1 && !once {
			once = true
			e.live(id, e.add(id, 1))
		}
	}
	e.connect()
	e.idle()
	e.whole("run_r", 1, 601)
}

// A run journaled during a pass whose first live shipment waited is caught up before the pass ends; its later
// shipments go straight to central (B1: its first records were lost).
func TestCatchUpOfARunStartedDuringThePass(t *testing.T) {
	e := newShipEnv(t)
	e.run("run_a")
	e.add("run_a", 600)
	started := false
	shipBatchHook = func(id string, batch int) {
		if id == "run_a" && batch == 1 && !started {
			started = true
			e.run("run_b")
			e.live("run_b", e.add("run_b", 3))
		}
	}
	e.connect()
	e.idle()
	e.live("run_b", e.add("run_b", 1))
	e.whole("run_b", 1, 4)
	e.whole("run_a", 1, 600)
}

// Another pass asked for (a relocation) while the pass ships a run neither marks the run caught up early nor lets
// its next live shipment overtake the batches still to come (B2).
func TestSecondPassRequestWhileARunIsShipped(t *testing.T) {
	e := newShipEnv(t)
	e.run("run_r")
	e.add("run_r", 600)
	asked := false
	shipBatchHook = func(id string, batch int) {
		if batch == 1 && !asked {
			asked = true
			e.a.startCatchUp()
			// One pass at a time: the running pass sweeps again instead of a second one starting beside it.
			e.a.mu.Lock()
			again := e.a.catchUpAgain
			e.a.mu.Unlock()
			if !again {
				t.Error("a second pass started beside the running one")
			}
			e.live(id, e.add(id, 1))
		}
	}
	e.connect()
	e.idle()
	e.whole("run_r", 1, 601)
}

// Records sent on a connection that then went away, and never acknowledged, are sent again on the next connection,
// before the run's next live shipment (S1).
func TestCatchUpResendsUnacknowledgedRecords(t *testing.T) {
	e := newShipEnv(t)
	e.run("run_r")
	e.add("run_r", 10)
	e.a.recordingAck(proto.RecordingAck{RunID: "run_r", Seq: 5})
	e.a.sentSeq = map[string]uint64{"run_r": 10} // 6-10 went out on the old connection and were lost
	e.connect()
	e.idle()
	e.live("run_r", e.add("run_r", 1))
	e.whole("run_r", 6, 11)
}

// A close record with no local copy (the local disk failed) that waited for the catch-up is sent after it (S3).
func TestCatchUpSendsRecordsWithoutLocalCopy(t *testing.T) {
	e := newShipEnv(t)
	e.run("run_r")
	e.add("run_r", 5)
	code := 0
	e.live("run_r", []recording.Record{{Seq: 6, Kind: recording.KindClose, ExitCode: &code, Reason: "exited"}}) // not connected yet
	e.connect()
	e.idle()
	e.whole("run_r", 1, 6)
}

// A failed send stops the run's catch-up: no later batch goes past the hole (central would keep it and drop the
// missing one). The pass tries again (here the connection is still there) from what central acknowledged.
func TestCatchUpStopsAtTheFirstFailedSend(t *testing.T) {
	e := newShipEnv(t)
	e.run("run_r")
	e.add("run_r", 800) // four batches
	var sends atomic.Int32
	sendRecordingHook = func(string) error {
		if sends.Add(1) == 2 {
			return errors.New("connection lost")
		}
		return nil
	}
	e.connect()
	e.drain("run_r", 256)
	select {
	case env := <-e.fc.msgs:
		if env.Type == proto.TypeRecording {
			t.Fatal("a batch was sent past the failed one")
		}
	case <-time.After(300 * time.Millisecond): // the retry waits a second
	}
	e.whole("run_r", 1, 800)
	e.idle()
}

// A pass still sweeping for the old connection must not mark a run caught up for the new connection's pass: here the
// run's only batch was lost with the old connection, and the run's next live record would otherwise go ahead of it
// (B1′, the reviewer's probe).
func TestCatchUpOfTheOldConnectionDoesNotCountForTheNewOne(t *testing.T) {
	e := newShipEnv(t)
	e.run("run_x")
	e.add("run_x", 10)
	lost := false
	e.lose = func(c proto.RecordingChunk) bool {
		if len(c.Records) == 0 {
			return false // the catch-up's probe for central's sequence
		}
		if !lost {
			lost = true
			return true
		}
		return false
	}
	reconnected := false
	shipBatchHook = func(string, int) {
		if !reconnected {
			reconnected = true
			e.a.mu.Lock()
			e.a.startCatchUpLocked() // what a new connection's welcome does
			e.a.mu.Unlock()
		}
	}
	e.connect()
	e.drain("run_x", 0)
	e.idle()
	e.live("run_x", e.add("run_x", 1))
	e.whole("run_x", 1, 11)
}

// A real reconnect in the middle of a pass: central drops the connection on the first batch (losing it); the old
// pass's next batch must not go out on the new connection, the new connection's pass sweeps again (catchUpAgain)
// from what central acknowledged, and the run ends up whole.
func TestCatchUpAcrossAReconnect(t *testing.T) {
	e := newShipEnv(t)
	e.run("run_x")
	e.add("run_x", 600) // three batches
	var dropped atomic.Bool
	e.drop = func(env proto.Envelope) bool {
		return isBatch(env) && dropped.CompareAndSwap(false, true)
	}
	var waited atomic.Bool
	shipBatchHook = func(string, int) {
		if !waited.CompareAndSwap(false, true) {
			return
		}
		// Hold the old pass until the new connection's welcome asked for a sweep on it.
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			e.a.mu.Lock()
			again := e.a.catchUpAgain
			e.a.mu.Unlock()
			if again {
				return
			}
		}
		t.Error("the agent did not reconnect")
	}
	e.connect()
	e.whole("run_x", 1, 600)
	e.idle()
	e.live("run_x", e.add("run_x", 1))
	e.whole("run_x", 1, 601)
}

// A run caught up on the old connection, whose last live record was lost with it, is caught up again on the new
// connection's pass before its next record (the caught-up marks start afresh for every pass).
func TestCatchUpAgainAfterAReconnect(t *testing.T) {
	e := newShipEnv(t)
	e.run("run_x")
	e.add("run_x", 10)
	e.connect()
	e.whole("run_x", 1, 10)
	e.idle()
	e.lose = func(c proto.RecordingChunk) bool { return true }
	e.live("run_x", e.add("run_x", 1))               // 11, lost with the connection
	for deadline := time.After(5 * time.Second); ; { // the lost message
		select {
		case env := <-e.fc.msgs:
			if env.Type != proto.TypeRecording {
				continue
			}
		case <-deadline:
			t.Fatal("record 11 was not sent")
		}
		break
	}
	e.lose = nil
	e.a.startCatchUp() // a new pass (a reconnect's welcome does the same)
	e.idle()
	e.live("run_x", e.add("run_x", 1))
	e.whole("run_x", 1, 12)
}

// More than heldMaxBytes of live output while the pass ships the run: what could not be kept back is read again from
// the local recording.
func TestCatchUpReadsAgainWhatCouldNotBeKeptBack(t *testing.T) {
	e := newShipEnv(t)
	e.run("run_x")
	e.add("run_x", 300) // two batches
	once := false
	shipBatchHook = func(id string, batch int) {
		if batch == 2 && !once {
			once = true
			e.live(id, e.addSized(id, 24, 64<<10)) // 1.5 MiB: past the bound
		}
	}
	e.connect()
	e.idle()
	e.live("run_x", e.add("run_x", 1))
	e.whole("run_x", 1, 325)
}

// A live send that fails keeps its records back, so a record with no local copy still reaches central after the
// catch-up (a close record after the local disk failed).
func TestFailedLiveShipmentKeepsRecordsWithoutLocalCopy(t *testing.T) {
	e := newShipEnv(t)
	e.run("run_x")
	e.add("run_x", 5)
	e.connect()
	e.whole("run_x", 1, 5)
	e.idle()
	sendRecordingHook = func(string) error { return errors.New("connection lost") }
	code := 0
	e.live("run_x", []recording.Record{{Seq: 6, Kind: recording.KindClose, ExitCode: &code, Reason: "exited"}})
	sendRecordingHook = nil
	e.a.startCatchUp()
	e.idle()
	e.whole("run_x", 1, 6)
}

// A live shipment of several messages that a reconnect interrupts: its later messages must not go out on the new
// connection, where they would arrive before the catch-up re-sends the message lost with the old one.
func TestLiveShipmentStaysOnItsConnection(t *testing.T) {
	e := newShipEnv(t)
	e.run("run_x")
	e.add("run_x", 10)
	var armed atomic.Bool
	e.drop = func(env proto.Envelope) bool {
		return isBatch(env) && armed.CompareAndSwap(true, false)
	}
	e.connect()
	e.whole("run_x", 1, 10)
	e.idle()

	e.a.mu.Lock()
	old := e.a.conn
	e.a.mu.Unlock()
	reconnected := func() bool {
		e.a.mu.Lock()
		defer e.a.mu.Unlock()
		return e.a.connected && e.a.conn != old
	}
	var calls atomic.Int32
	partTwoOut := make(chan struct{})
	sendRecordingHook = func(string) error {
		switch calls.Add(1) {
		case 1: // the live shipment's first message: central drops the connection on it
		case 2: // its second message: held until the agent has reconnected
			for deadline := time.Now().Add(10 * time.Second); !reconnected(); time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					t.Error("the agent did not reconnect")
					break
				}
			}
			time.AfterFunc(20*time.Millisecond, func() { close(partTwoOut) })
		default: // the new connection's catch-up waits until the second message has gone out (or failed)
			<-partTwoOut
		}
		return nil
	}
	armed.Store(true)
	e.live("run_x", e.addSized("run_x", 30, 64<<10)) // three messages
	e.idle()
	e.live("run_x", e.add("run_x", 1))
	e.whole("run_x", 1, 41)
}

// Records kept back that a catch-up could not send go back for the next pass: a close record with no local copy
// exists only there (B1″, the reviewer's probe).
func TestCatchUpKeepsBackWhatItCouldNotSend(t *testing.T) {
	e := newShipEnv(t)
	e.run("run_x")
	e.add("run_x", 300) // two batches
	code := 0
	once := false
	shipBatchHook = func(id string, batch int) {
		if batch == 1 && !once {
			once = true
			e.live(id, []recording.Record{{Seq: 301, Kind: recording.KindClose, ExitCode: &code, Reason: "exited"}}) // no local copy
		}
	}
	var sends atomic.Int32
	sendRecordingHook = func(string) error {
		if sends.Add(1) == 3 { // the send of what was kept back, once; the connection stays
			return errors.New("write failed")
		}
		return nil
	}
	e.connect()
	e.whole("run_x", 1, 301)
	e.idle()
}

// A send counts as sent before it is written: a pass asked for while it is on its way (a reconnect) must not take the
// run for clean, or the record, lost with the old connection, would be missing before the run's next one (S1″).
func TestLiveShipmentOnItsWayIsNotTakenForSent(t *testing.T) {
	e := newShipEnv(t)
	e.run("run_x")
	e.add("run_x", 10)
	var seen atomic.Int32 // recording messages central received
	var lose atomic.Bool
	e.skip = func(env proto.Envelope) bool {
		if !isBatch(env) {
			return false
		}
		seen.Add(1)
		return lose.CompareAndSwap(true, false)
	}
	e.connect()
	e.whole("run_x", 1, 10)
	e.idle()
	before := seen.Load()
	once := false
	sendRecordingHook = func(string) error {
		if once {
			return nil
		}
		once = true
		e.a.startCatchUp() // a reconnect's pass, while record 11 is on its way
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			e.a.mu.Lock()
			busy := e.a.catching
			e.a.mu.Unlock()
			if !busy {
				break
			}
		}
		// Let central receive what the pass sent (if anything), then lose the live message itself.
		for deadline := time.Now().Add(300 * time.Millisecond); seen.Load() == before && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		}
		lose.Store(true)
		return nil
	}
	e.live("run_x", e.add("run_x", 1))
	sendRecordingHook = nil
	e.live("run_x", e.add("run_x", 1))
	e.whole("run_x", 1, 12)
}

// The memory a run keeps back is bounded counting each record's overhead, not only its data: many small records
// overflow it (and are then read again from the local recording).
func TestLiveShipmentKeptBackIsBounded(t *testing.T) {
	e := newShipEnv(t)
	e.run("run_x")
	e.live("run_x", e.add("run_x", 20000)) // not connected: kept back; 20 KB of data, 1.3 MB with overhead
	e.a.mu.Lock()
	h := e.a.held["run_x"]
	e.a.mu.Unlock()
	if h == nil || !h.lost || h.bytes > heldMaxBytes || len(h.recs) >= 20000 {
		t.Fatalf("kept back %d records, %d bytes, lost %v", len(h.recs), h.bytes, h.lost)
	}
	e.connect()
	e.whole("run_x", 1, 20000)
}

// Across a reconnect: the old pass takes a kept-back close record (no local copy) and its send fails on the dead
// connection; the record goes out on the new connection after the run's local records.
func TestCatchUpPutBackAcrossAReconnect(t *testing.T) {
	e := newShipEnv(t)
	e.run("run_x")
	e.add("run_x", 300) // two batches: 256 and 44 records
	code := 0
	var dropped atomic.Bool
	e.drop = func(env proto.Envelope) bool {
		if env.Type != proto.TypeRecording {
			return false
		}
		var c proto.RecordingChunk
		_ = env.Decode(&c)
		return len(c.Records) == 44 && dropped.CompareAndSwap(false, true) // the second batch, lost with the connection
	}
	var held, waited atomic.Bool
	shipBatchHook = func(id string, batch int) {
		if batch == 1 && held.CompareAndSwap(false, true) {
			e.live(id, []recording.Record{{Seq: 301, Kind: recording.KindClose, ExitCode: &code, Reason: "exited"}})
			return
		}
		if batch == 2 && waited.CompareAndSwap(false, true) {
			for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
				e.a.mu.Lock()
				again := e.a.catchUpAgain
				e.a.mu.Unlock()
				if again {
					return
				}
			}
			t.Error("the agent did not reconnect")
		}
	}
	e.connect()
	e.whole("run_x", 1, 301)
	e.idle()
}

// The overflow path: records kept back past the bound (lost) and a close record; the send that re-reads the local
// recording fails, and the close record still reaches central.
func TestCatchUpPutBackOnTheOverflowPath(t *testing.T) {
	e := newShipEnv(t)
	e.run("run_x")
	e.add("run_x", 300)
	code := 0
	once := false
	shipBatchHook = func(id string, batch int) {
		if batch == 2 && !once {
			once = true
			recs := e.addSized(id, 24, 64<<10) // past the bound
			recs = append(recs, recording.Record{Seq: 325, Kind: recording.KindClose, ExitCode: &code, Reason: "exited"})
			e.live(id, recs)
		}
	}
	var sends atomic.Int32
	sendRecordingHook = func(string) error {
		if sends.Add(1) == 3 { // the first send of the re-read
			return errors.New("write failed")
		}
		return nil
	}
	e.connect()
	e.whole("run_x", 1, 325)
	e.idle()
}

// A put-back stays within the bound: each failed send of kept-back records, with more kept back meanwhile, must not
// add another heldMaxBytes; close and trunc records are always kept.
func TestCatchUpPutBackKeepsTheBound(t *testing.T) {
	a := &Agent{}
	mk := func(from, n int) []recording.Record {
		var out []recording.Record
		for i := range n {
			out = append(out, recording.Record{Seq: uint64(from + i), Kind: recording.KindOut, Data: make([]byte, 4096)})
		}
		return out
	}
	seq := 1
	for cycle := range 5 {
		a.mu.Lock()
		a.holdLocked("r", mk(seq, 300)) // about 1.2 MB offered
		seq += 300
		a.holdLocked("r", []recording.Record{{Seq: uint64(seq), Kind: recording.KindTrunc, Why: "disk"}})
		seq++
		h := a.held["r"]
		delete(a.held, "r")             // the pass takes them
		a.holdLocked("r", mk(seq, 300)) // kept back since
		seq += 300
		a.mu.Unlock()
		a.putBack("r", h.recs, 0, false) // the send failed before any record went out
		a.mu.Lock()
		got := a.held["r"]
		truncs := 0
		for _, r := range got.recs {
			if r.Kind == recording.KindTrunc {
				truncs++
			}
		}
		a.mu.Unlock()
		if got.bytes > heldMaxBytes || !got.lost || truncs != cycle+1 {
			t.Fatalf("cycle %d: %d bytes kept back (bound %d), lost %v, %d trunc records", cycle, got.bytes, heldMaxBytes, got.lost, truncs)
		}
	}
}

// Order: a put-back trunc record (no local copy) goes before a close record kept back while it was on its way.
func TestCatchUpPutBackKeepsTheOrder(t *testing.T) {
	e := newShipEnv(t)
	e.run("run_x")
	e.add("run_x", 300)
	code := 0
	once := false
	shipBatchHook = func(id string, batch int) {
		if batch == 1 && !once {
			once = true
			e.live(id, []recording.Record{{Seq: 301, Kind: recording.KindTrunc, Why: "disk"}})
		}
	}
	var sends atomic.Int32
	sendRecordingHook = func(id string) error {
		if sends.Add(1) == 3 {
			e.live(id, []recording.Record{{Seq: 302, Kind: recording.KindClose, ExitCode: &code, Reason: "exited"}})
			return errors.New("write failed")
		}
		return nil
	}
	e.connect()
	e.whole("run_x", 1, 302)
	e.idle()
}

// After an agent restart central's acknowledgements may be unknown (none stored yet, as after an upgrade), so the pass
// re-ships the recording of every journaled run, ended ones included. Live output must not wait behind that history
// (the terminals stayed blank until it had all gone out again): a run adopted across the restart is caught up before
// the ended runs, its recorder's live output follows at once, and a run whose live output starts waiting during the
// sweep (one launched after the restart) is caught up after the batch on its way, not after the run in progress.
func TestCatchUpServesLiveRunsBeforeTheEndedBacklog(t *testing.T) {
	a, rn := ccAgent(t, t.TempDir(), nil, nil)
	t.Cleanup(func() { sendRecordingHook, shipBatchHook = nil, nil })
	e := &shipEnv{t: t, a: a, stored: map[string][]uint64{}, writer: map[string]*recording.Writer{}}
	ctx := context.Background()
	for _, id := range []string{"run_0", "run_1", "run_2"} {
		e.run(id)
		e.add(id, 600)
		r, err := a.j.getRun(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		r.State, r.Desired = proto.RunExited, "stopped"
		if err := a.j.updateRun(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	// run_x ran under the previous agent process (its recording holds three records) and its program is still live:
	// the restarted agent adopts it and records it again. Its ID sorts after the ended runs.
	e.run("run_x")
	e.add("run_x", 3)
	_ = e.writer["run_x"].Close()
	r, err := a.j.getRun(ctx, "run_x")
	if err != nil {
		t.Fatal(err)
	}
	r.State = proto.RunRunning
	if err := a.j.updateRun(ctx, r); err != nil {
		t.Fatal(err)
	}
	p, err := rn.Start(ctx, runner.Spec{Name: RunName("run_x"), Argv: []string{"claude"}, Labels: map[string]string{"spaceman.managed": "1", "spaceman.run": "run_x"}})
	if err != nil {
		t.Fatal(err)
	}
	// The pass stops inside run_0's history until the test releases it: an ended run with a long backlog. Meanwhile
	// run_y is launched and its first output waits for the pass.
	release := make(chan struct{})
	var launched atomic.Bool
	shipBatchHook = func(id string, batch int) {
		if id == "run_0" && batch == 1 && !launched.Swap(true) {
			e.run("run_y")
			e.live("run_y", e.add("run_y", 2))
			<-release
		}
	}
	e.connect()
	// The adopted run's history (3) is caught up before the ended runs, and its recorder's output (the reattach gap
	// and what the program prints) reaches central while the pass is still busy with run_0.
	rn.Output(p.ID, "live after the restart\r\n")
	e.drain("run_x", 5)
	if !launched.Load() {
		t.Fatal("the pass never reached the ended runs")
	}
	close(release)
	// run_y waited only for the batch on its way, not for the rest of run_0's history or the other ended runs.
	e.drain("run_y", 2)
	if n, m := len(e.stored["run_0"]), len(e.stored["run_1"])+len(e.stored["run_2"]); n > 256 || m > 0 {
		t.Fatalf("the run launched during the pass waited for other runs' history: %d and %d records of them first", n, m)
	}
	e.idle()
	e.live("run_y", e.add("run_y", 1))
	e.whole("run_y", 1, 3)
	for _, id := range []string{"run_0", "run_1", "run_2"} {
		e.whole(id, 1, 600)
	}
	if s := e.stored["run_x"]; s[0] != 1 || s[2] != 3 {
		t.Fatalf("adopted run at central %v", s)
	}
}

// restartEnv is a second agent process on the first one's data directory and journal (a restart): it knows nothing
// from the first process's memory.
func restartEnv(t *testing.T, e *shipEnv) *shipEnv {
	t.Helper()
	o := e.a.o
	a := New(e.a.j, o)
	a.mem.base = context.Background()
	t.Cleanup(a.stopRecorders)
	t.Cleanup(func() { a.drain(10 * time.Second) })
	a.leases[ccSpace] = e.a.leases[ccSpace]
	return &shipEnv{t: t, a: a, stored: map[string][]uint64{}, writer: e.writer}
}

// Central's acknowledgements survive an agent restart (ADR-0097): the restarted agent's pass sends only what central
// has not acknowledged, so ended runs whose recording central stores whole are not re-shipped, and a run with records
// above its acknowledgement (written after it, or never sent) gets exactly those.
func TestCatchUpAfterRestartSkipsAcknowledged(t *testing.T) {
	first := newShipEnv(t)
	ctx := context.Background()
	for _, id := range []string{"run_0", "run_1", "run_2"} {
		first.run(id)
		first.add(id, 600)
	}
	// Central acknowledged run_0 and run_2 whole, run_1 up to 300 (the rest was lost with the connection).
	first.a.recordingAck(proto.RecordingAck{RunID: "run_0", Seq: 600})
	first.a.recordingAck(proto.RecordingAck{RunID: "run_1", Seq: 300})
	first.a.recordingAck(proto.RecordingAck{RunID: "run_2", Seq: 600})
	first.a.recordingAck(proto.RecordingAck{RunID: "run_2", Seq: 500}) // never backwards
	first.add("run_2", 2)                                              // written after the last acknowledgement
	for _, id := range []string{"run_0", "run_1", "run_2"} {
		r, err := first.a.j.getRun(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		r.State, r.Desired = proto.RunExited, "stopped"
		if err := first.a.j.updateRun(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	shipped := map[string]int{}
	shipBatchHook = func(id string, _ int) { shipped[id]++ }
	e := restartEnv(t, first)
	e.base = map[string]uint64{"run_0": 600, "run_1": 300, "run_2": 600} // what central acknowledged before the restart
	e.connect()
	e.idle()
	e.drain("run_2", 2)
	e.drain("run_1", 300)
	if s := e.stored["run_1"]; s[0] != 301 || s[len(s)-1] != 600 {
		t.Fatalf("run_1 re-shipped %d..%d, want 301..600", s[0], s[len(s)-1])
	}
	if s := e.stored["run_2"]; len(s) != 2 || s[0] != 601 {
		t.Fatalf("run_2 re-shipped %v, want [601 602]", s)
	}
	if n := len(e.stored["run_0"]) + shipped["run_0"]; n > 0 {
		t.Fatalf("run_0, acknowledged whole before the restart, was re-shipped (%d)", n)
	}
	// After the pass the acknowledgements central sent are what count, as before.
	e.a.mu.Lock()
	restored := len(e.a.restored)
	e.a.mu.Unlock()
	if restored != 0 {
		t.Fatalf("%d runs still marked restored after the pass", restored)
	}
}

// An ended run's history is re-shipped at endedCatchUpRate, and a live run's output does not wait for it.
func TestCatchUpPacesEndedRuns(t *testing.T) {
	old := endedCatchUpRate
	endedCatchUpRate = 100 << 10
	t.Cleanup(func() { endedCatchUpRate = old })
	e := newShipEnv(t)
	ctx := context.Background()
	e.run("run_0")
	e.addSized("run_0", 1024, 200-heldRecordOverhead) // 200 KiB counted: about 2 s at 100 KiB/s
	r, err := e.a.j.getRun(ctx, "run_0")
	if err != nil {
		t.Fatal(err)
	}
	r.State, r.Desired = proto.RunExited, "stopped"
	if err := e.a.j.updateRun(ctx, r); err != nil {
		t.Fatal(err)
	}
	e.run("run_l")
	start := time.Now()
	e.connect()
	e.drain("run_0", 256)
	e.live("run_l", e.add("run_l", 1))
	sent := time.Now()
	e.drain("run_l", 1)
	if d := time.Since(sent); d > time.Second {
		t.Fatalf("a live run's output waited %s for the paced history", d)
	}
	e.whole("run_0", 1, 1024)
	if d := time.Since(start); d < time.Second {
		t.Fatalf("200 KiB of ended history went out in %s at 100 KiB/s", d)
	}
}

// SM-REC-003 (ADR-0010 addendum): central fails to store a chunk, acks only what it stored before it and closes the
// connection; the next live chunk, already sent behind the lost one, is not stored past the hole either. The node is
// never acked past the hole, so the run's recording stays pending (not prunable), and after the reconnect its
// catch-up re-ships from the acknowledgement: central ends up with the whole recording, contiguous.
func TestStoreFailureAtCentralIsReshippedAfterTheConnectionCloses(t *testing.T) {
	e := newShipEnv(t)
	e.run("run_r")
	e.add("run_r", 2)
	e.connect()
	e.whole("run_r", 1, 2)
	e.idle()

	// Central's disk fails on the chunk holding 3; the live chunk 4-5 follows on the same connection.
	e.live("run_r", e.add("run_r", 1))
	e.live("run_r", e.add("run_r", 2))
	for got := 0; got < 2; {
		select {
		case env := <-e.fc.msgs:
			if env.Type != proto.TypeRecording {
				continue
			}
			got++
			// Stored nothing: central acks what it held before the hole.
			e.a.recordingAck(proto.RecordingAck{RunID: "run_r", Seq: 2})
		case <-time.After(10 * time.Second):
			t.Fatalf("central received %d of the 2 live chunks", got)
		}
	}
	if acked := e.a.ackedSeq("run_r"); acked != 2 {
		t.Fatalf("node acked at %d, want 2 (the hole is at 3)", acked)
	}
	if !e.a.recordingPending("run_r") {
		t.Fatal("the run's recording counts as shipped while central lacks 3-5: it could be pruned")
	}

	// Central closes the connection after the failure; the node reconnects and catches up.
	e.a.mu.Lock()
	conn := e.a.conn
	e.a.mu.Unlock()
	_ = conn.Close(websocket.StatusTryAgainLater, "recording not stored")
	e.whole("run_r", 1, 5)
	e.idle()
	if e.a.recordingPending("run_r") {
		t.Fatal("the run's recording is still pending after central acknowledged all of it")
	}
}
