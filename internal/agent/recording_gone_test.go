package agent

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// endShipRun marks a shipEnv run ended in the journal.
func endShipRun(t *testing.T, a *Agent, id string) {
	t.Helper()
	ctx := context.Background()
	r, err := a.j.getRun(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	r.State, r.Desired = proto.RunExited, "stopped"
	if err := a.j.updateRun(ctx, r); err != nil {
		t.Fatal(err)
	}
}

// applyFor applies the recording messages central receives for d.
func (e *shipEnv) applyFor(d time.Duration) {
	deadline := time.After(d)
	for {
		select {
		case env := <-e.fc.msgs:
			e.apply(env)
		case <-deadline:
			return
		}
	}
}

// ADR-0114: central (minor 19) answers a run it will never store a recording of (not this node's, or no such run) with
// a gone recording.ack. The run stops being probed, leaves the catch-up (the pass ends), the live run's output ships at
// once, and the refused run's recording is no longer pending, so the prune may remove it.
func TestRefusedRunLeavesTheCatchUp(t *testing.T) {
	shortSeqWait(t, 200*time.Millisecond)
	e := newShipEnv(t)
	e.run("run_gone")
	e.add("run_gone", 50)
	endShipRun(t, e.a, "run_gone")
	e.run("run_l")
	e.add("run_l", 3)
	e.gone = map[string]string{"run_gone": proto.RecordingRefused}
	e.connect()
	e.idle() // the pass ends: the refused run is not kept marked for another sweep
	e.whole("run_l", 1, 3)
	e.live("run_l", e.add("run_l", 2))
	e.whole("run_l", 1, 5)
	probes := e.got["run_gone"]
	if probes == 0 || probes > 2 {
		t.Fatalf("central got %d messages of the refused run, want its probe (and at most one more)", probes)
	}
	e.applyFor(500 * time.Millisecond)
	if n := e.got["run_gone"]; n != probes {
		t.Fatalf("the refused run was probed again after central said it is gone: %d messages, then %d", probes, n)
	}
	if n := e.gotRecs["run_gone"]; n != 0 {
		t.Fatalf("%d records of the refused run were shipped after central said it is gone", n)
	}
	if e.a.recordingPending("run_gone") {
		t.Fatal("the refused run's recording is still pending: the prune would keep it for ever")
	}
	e.a.mu.Lock()
	marked, held := e.a.unshipped["run_gone"], e.a.held["run_gone"]
	e.a.mu.Unlock()
	if marked || held != nil {
		t.Fatal("the refused run is still marked for the catch-up")
	}
}

// The gone answers of many old runs make one info line with their number; the line of each run is at debug.
func TestGoneRunsAreSummedUpInOneLine(t *testing.T) {
	quiet := goneSummaryQuiet
	goneSummaryQuiet = 200 * time.Millisecond
	t.Cleanup(func() { goneSummaryQuiet = quiet })
	e := newShipEnv(t)
	logs := &syncBuffer{}
	e.a.log = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	for _, id := range []string{"run_a", "run_b", "run_c", "run_a"} { // a repeated answer counts once
		e.a.recordingAck(proto.RecordingAck{RunID: id, Gone: proto.RecordingDeleted})
	}
	count := func(level, msg string) int {
		n := 0
		for line := range strings.SplitSeq(logs.String(), "\n") {
			if strings.Contains(line, "level="+level) && strings.Contains(line, msg) {
				n++
			}
		}
		return n
	}
	for deadline := time.Now().Add(10 * time.Second); count("INFO", "central will not store") == 0 && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if count("INFO", "central will not store") != 1 || count("INFO", "runs=3") != 1 || count("DEBUG", "this run's recording") != 3 {
		t.Fatalf("logs:\n%s", logs.String())
	}
}

// A run whose recording central will never store (deleted or refused, ADR-0114) must not block a clean relocation: it
// is not listed as a pending upload, while a run central simply has not acknowledged still is.
func TestGoneRunDoesNotBlockRelocation(t *testing.T) {
	for _, reason := range []string{proto.RecordingDeleted, proto.RecordingRefused} {
		t.Run(reason, func(t *testing.T) {
			e := newShipEnv(t)
			e.run("run_g")
			e.add("run_g", 3)
			endShipRun(t, e.a, "run_g")
			e.run("run_p")
			e.add("run_p", 3)
			endShipRun(t, e.a, "run_p")
			recs, _ := e.a.pendingUploadsOf(context.Background(), ccSpace)
			if len(recs) != 2 {
				t.Fatalf("before central's answer both runs are pending, got %v", recs)
			}
			e.a.mu.Lock()
			e.a.recordingGoneLocked("run_g")
			e.a.mu.Unlock()
			recs, _ = e.a.pendingUploadsOf(context.Background(), ccSpace)
			if len(recs) != 1 || recs[0] != "run_p" {
				t.Fatalf("a gone run (%s) must not be pending for a relocation, got %v", reason, recs)
			}
		})
	}
}

// Central's gone answer can come while the run's catch-up ships its history (a deleted recording of a run whose sequence
// is known): the catch-up stops reading, sending and pacing the run's history at once.
func TestGoneDuringTheCatchUpStopsIt(t *testing.T) {
	e := newShipEnv(t)
	e.run("run_g")
	e.add("run_g", 1024) // four batches
	endShipRun(t, e.a, "run_g")
	batches := 0
	shipBatchHook = func(id string, batch int) {
		if id != "run_g" {
			return
		}
		batches = batch
		if batch == 1 {
			e.a.recordingAck(proto.RecordingAck{RunID: id, Gone: proto.RecordingDeleted})
		}
	}
	e.connect()
	e.idle()
	// The pass can end before central has read the batch it sent (the socket write returns first, and idle stops
	// applying as soon as the pass ends): keep applying until the batch is in, then a while longer, so a second batch
	// sent despite the gone mark would show.
	for deadline := time.Now().Add(10 * time.Second); e.gotRecs["run_g"] < 256 && time.Now().Before(deadline); {
		e.applyFor(5 * time.Millisecond)
	}
	e.applyFor(200 * time.Millisecond)
	if batches != 1 || e.gotRecs["run_g"] != 256 {
		t.Fatalf("%d batches and %d records of the run after central said it is gone, want the first batch only", batches, e.gotRecs["run_g"])
	}
	if e.a.recordingPending("run_g") {
		t.Fatal("the gone run's recording is still pending")
	}
}

// A failed send of a catch-up puts what it could not send back (putBack); for a run central said is gone nothing is
// kept, or the run's recording would stay pending for as long as the process lives.
func TestPutBackKeepsNothingForAGoneRun(t *testing.T) {
	e := newShipEnv(t)
	e.run("run_g")
	recs := e.add("run_g", 3)
	e.a.recordingAck(proto.RecordingAck{RunID: "run_g", Gone: proto.RecordingDeleted})
	e.a.putBack("run_g", recs, 0, true)
	e.a.mu.Lock()
	held := e.a.held["run_g"]
	e.a.mu.Unlock()
	if held != nil {
		t.Fatal("records of a gone run were kept back")
	}
}

// Mixed fleet: a central below minor 19 never answers a refused run. The new agent keeps asking with its backoff, as
// before, and the live run's output is not held back by it.
func TestRefusedRunWithAnOlderCentralDoesNotHoldLiveOutput(t *testing.T) {
	shortSeqWait(t, 200*time.Millisecond)
	e := newShipEnv(t)
	e.run("run_gone")
	e.add("run_gone", 50)
	endShipRun(t, e.a, "run_gone")
	e.run("run_l")
	e.add("run_l", 3)
	e.refused = map[string]bool{"run_gone": true}
	e.connect()
	e.whole("run_l", 1, 3)
	e.applyFor(500 * time.Millisecond) // the refused run is being probed and skipped meanwhile
	e.live("run_l", e.add("run_l", 2))
	sent := time.Now()
	e.whole("run_l", 1, 5)
	if d := time.Since(sent); d > time.Second {
		t.Fatalf("the live run's output waited %s for a run central never answers", d)
	}
	if !e.a.recordingPending("run_gone") {
		t.Fatal("without central's answer the refused run's recording must stay pending")
	}
}

// A run's recorder (a live, adopted run) probes central every seqProbeEvery while its sequence is unknown. Once central
// says the run's recording is gone, the probes stop.
func TestRefusedRecorderStopsProbing(t *testing.T) {
	shortSeqWait(t, 200*time.Millisecond)
	a, c, term := restartedRecorderEnvWith(t, "run_live", 10, 10, 10, []string{"run_refused"})
	c.gone = map[string]string{"run_refused": proto.RecordingRefused}
	writeUntil(t, a, c, term, "live output")
	c.until("the refused run's first probe", func() bool { return c.goneMsgs["run_refused"] > 0 })
	c.within(300*time.Millisecond, func() bool { return false })
	n := c.goneMsgs["run_refused"]
	c.within(time.Second, func() bool { return false }) // 50 probe intervals
	if m := c.goneMsgs["run_refused"]; m != n {
		t.Fatalf("the refused run's recorder kept probing: %d messages, then %d a second later", n, m)
	}
	c.until("the catch-up pass to end", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return !a.catching
	})
	a.mu.Lock()
	gone := a.recordingGone["run_refused"]
	a.mu.Unlock()
	if !gone {
		t.Fatal("central's gone answer was not taken: the run is still shipped")
	}
}

// A central that deleted runs' recordings answers each first probe with 0 (holds=0), below the acknowledgement the
// agent restored: each such run is caught up again from 0. That must not mark every other run not caught up: a live run
// the sweep already served would hold its output back until the sweep ends, and with runs central never answers (an
// older central refusing them) a sweep takes seqKnownWait per such run. In the field hundreds of both held live output
// back for 35-50 minutes. Here the live run's output ships at once while the sweep still waits on the unanswered runs.
func TestLoweredAcksDoNotStallLiveRuns(t *testing.T) {
	shortSeqWait(t, 300*time.Millisecond) // ten unanswered runs: about 3 s per sweep
	e := newShipEnv(t)
	var deleted, refused []string
	for i := range 5 {
		id := "run_c" + string(rune('0'+i)) // swept before the unanswered runs (the journal lists runs by ID)
		deleted = append(deleted, id)
		e.run(id)
		e.add(id, 20)
		endShipRun(t, e.a, id)
		e.a.saveAck(id, 20) // a previous agent process saw central store it whole
	}
	for i := range 10 {
		id := "run_r" + string(rune('0'+i))
		refused = append(refused, id)
		e.run(id)
		e.add(id, 5)
		endShipRun(t, e.a, id)
	}
	// The live run's third record is above its saved acknowledgement: the sweep catches it up (and so has served it)
	// before it reaches the deleted runs.
	e.run("run_l")
	e.add("run_l", 3)
	e.a.saveAck("run_l", 2)
	e.base = map[string]uint64{"run_l": 2}
	e.deleted, e.refused = map[string]bool{}, map[string]bool{}
	for _, id := range deleted {
		e.deleted[id] = true
	}
	for _, id := range refused {
		e.refused[id] = true
	}
	lowered := func() int {
		e.a.mu.Lock()
		defer e.a.mu.Unlock()
		return len(e.a.lowers)
	}
	e.connect()
	e.drain("run_l", 1)
	for deadline := time.Now().Add(10 * time.Second); lowered() < len(deleted); {
		e.applyFor(5 * time.Millisecond)
		if time.Now().After(deadline) {
			t.Fatal("central's 0 never lowered the deleted runs' acknowledgements")
		}
	}
	e.live("run_l", e.add("run_l", 1))
	sent := time.Now()
	e.whole("run_l", 3, 4)
	if d := time.Since(sent); d > time.Second {
		t.Fatalf("the live run's output waited %s behind the sweep", d)
	}
	for _, id := range deleted {
		for deadline := time.Now().Add(5 * time.Second); e.a.recordingPending(id); {
			e.applyFor(5 * time.Millisecond)
			if time.Now().After(deadline) {
				t.Fatalf("the deleted run %s was never caught up again", id)
			}
		}
	}
}
