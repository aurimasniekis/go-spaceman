package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/artifacts"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/recording"
)

func probeChunk(runID string, seqs ...uint64) proto.RecordingChunk {
	c := proto.RecordingChunk{RunID: runID, SpaceID: "spc_a", Records: []json.RawMessage{}}
	for _, s := range seqs {
		b, _ := json.Marshal(recording.Record{Seq: s, Kind: recording.KindOut, Data: []byte("x")})
		c.Records = append(c.Records, b)
	}
	return c
}

// hungList is an archive store whose listing of the runs under hang does not return until release is closed. It ignores
// its context, as a read of a hung disk does.
type hungList struct {
	artifacts.Store
	mu      sync.Mutex
	hang    map[string]bool
	started chan string
	release chan struct{}
	// after makes a hung listing list first and hang then, so that what it returns is as old as the question.
	after bool
}

func newHungList(t *testing.T, hang ...string) *hungList {
	h := &hungList{Store: artifacts.NewLocal(map[string]string{artifacts.NSRecordings: t.TempDir()}), hang: map[string]bool{},
		started: make(chan string, 64), release: make(chan struct{})}
	for _, id := range hang {
		h.hang[artifacts.RecordingPrefix(id)] = true
	}
	t.Cleanup(func() { close(h.release) })
	return h
}

func (h *hungList) List(ctx context.Context, prefix string) ([]artifacts.Info, error) {
	h.mu.Lock()
	hang, after := h.hang[prefix], h.after
	h.mu.Unlock()
	var objs []artifacts.Info
	var err error
	if hang && after {
		objs, err = h.Store.List(ctx, prefix)
	}
	if hang {
		h.started <- prefix
		<-h.release
		if after {
			return objs, err
		}
	}
	return h.Store.List(ctx, prefix)
}

func asked(t *testing.T, r *Recordings, runID string) (uint64, bool) {
	t.Helper()
	ch := make(chan uint64, 1)
	if !r.askEnded("nod_a", runID, func(seq uint64) { ch <- seq }) {
		t.Fatal("the question was not taken")
	}
	select {
	case seq := <-ch:
		return seq, true
	case <-time.After(2 * time.Second):
		return 0, false
	}
}

// A node asking what central stores of an ended run opens no writer, and asking again reads nothing. An open recording
// is answered by applyRun, and records that arrive for the ended run are stored.
func TestProbeOfEndedRunKeepsNoWriter(t *testing.T) {
	for _, archive := range []bool{false, true} {
		t.Run(fmt.Sprintf("archive=%t", archive), func(t *testing.T) {
			dir := t.TempDir()
			var store artifacts.Store
			if archive {
				store = newHungList(t)
			}
			r := newRecordings(dir, store, nil, time.Now)
			t.Cleanup(r.Close)
			const run = "run_00000000000000000000000001"
			apply := func(c proto.RecordingChunk, want uint64) {
				t.Helper()
				if seq, _, err := r.applyRun(1, c, false); err != nil || seq != want {
					t.Fatalf("seq %d (%v), want %d", seq, err, want)
				}
			}
			check := func(want uint64) {
				t.Helper()
				seq, ok := asked(t, r, run)
				r.mu.Lock()
				defer r.mu.Unlock()
				if !ok || seq != want || len(r.w) != 0 || r.ends[run] != want {
					t.Fatalf("answered %d (%t), %d writers, cached %v; want %d", seq, ok, len(r.w), r.ends, want)
				}
			}
			check(0)
			apply(probeChunk(run, 1, 2), 2)
			if r.askEnded("nod_a", run, func(uint64) {}) {
				t.Fatal("an open recording was not left to applyRun")
			}
			r.RunEnded(run)
			r.wg.Wait() // archived
			check(2)
			check(2)
			apply(probeChunk(run, 3), 3)
			if _, ok := r.ends[run]; ok {
				t.Fatal("the cache outlived the records that arrived")
			}
		})
	}
}

// Records that arrive while the answer is being read are stored once, by the one writer of the run, and the answer
// that follows says so.
func TestRecordsArriveWhileAnEndedRunIsRead(t *testing.T) {
	const run = "run_00000000000000000000000001"
	store := newHungList(t, run)
	r := newRecordings(t.TempDir(), store, nil, time.Now)
	t.Cleanup(r.Close)
	answered := make(chan uint64, 1)
	if !r.askEnded("nod_a", run, func(seq uint64) { answered <- seq }) {
		t.Fatal("the question was not taken")
	}
	<-store.started
	store.mu.Lock()
	clear(store.hang) // opening the writer lists the archive too
	store.mu.Unlock()
	for _, c := range []proto.RecordingChunk{probeChunk(run, 1, 2), probeChunk(run, 2, 3)} {
		if _, _, err := r.applyRun(1, c, false); err != nil {
			t.Fatal(err)
		}
	}
	store.release <- struct{}{}
	select {
	case seq := <-answered:
		if seq != 3 {
			t.Fatalf("answered %d, want 3", seq)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("not answered")
	}
	res, err := r.Read(context.Background(), run, 0)
	if err != nil || len(res.Records) != 3 || res.Gaps != 0 {
		t.Fatalf("stored %d records, %d gaps (%v), want 1-3", len(res.Records), res.Gaps, err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.w) != 1 || len(r.ends) != 0 {
		t.Fatalf("%d writers, cached %v", len(r.w), r.ends)
	}
}

// A read that does not return is given up: the question goes unanswered and can be asked again.
func TestHungReadOfAnEndedRunIsGivenUp(t *testing.T) {
	old := probeReadTimeout
	probeReadTimeout = 50 * time.Millisecond
	t.Cleanup(func() { probeReadTimeout = old })
	const run = "run_00000000000000000000000001"
	store := newHungList(t, run)
	r := newRecordings(t.TempDir(), store, nil, time.Now)
	t.Cleanup(r.Close)
	r.askEnded("nod_a", run, func(uint64) { t.Error("answered a hung read") })
	<-store.started
	waitUntil(t, "the read is given up", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return len(r.probing) == 0 && len(r.ends) == 0
	})
}

// A node that asks about many ended runs, one of whose recordings can't be read, has its heartbeat handled meanwhile,
// and the other questions are answered.
func TestHeartbeatPassesRecordingQuestions(t *testing.T) {
	e := newNodeEnv(t)
	const hung = "run_00000000000000000000000001"
	runs := []string{hung}
	for i := 2; i <= 40; i++ {
		runs = append(runs, fmt.Sprintf("run_%026d", i))
	}
	for _, id := range runs {
		e.run(id, "spc_a", e.id, "exited", e.us(-time.Hour))
	}
	store := newHungList(t, hung)
	dir := t.TempDir()
	e.svc.opts.RecordingsDir = dir
	e.svc.rec = newRecordings(dir, store, nil, e.clk.Now)
	t.Cleanup(e.svc.rec.cancel)

	conn := dialNode(t, e.url, e.cred)
	if err := sendHello(t, conn); err != nil {
		t.Fatal(err)
	}
	for _, id := range runs {
		writeNode(t, conn, proto.TypeRecording, probeChunk(id))
	}
	// Central answers the unheld lease the heartbeat claims with a revoke, which shows that it was handled.
	writeNode(t, conn, proto.TypeHeartbeat, proto.Heartbeat{Leases: []proto.LeaseState{{SpaceID: strings.Repeat("x", 30), Generation: 1}}})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	handled, answers := false, 0
	for !handled || answers < len(runs)-1 {
		_, b, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("heartbeat handled %t, %d of %d answers: %v", handled, answers, len(runs)-1, err)
		}
		env, err := proto.Decode(b)
		if err != nil {
			t.Fatal(err)
		}
		switch env.Type {
		case proto.TypeLeaseRevoke:
			handled = true
		case proto.TypeRecordingAck:
			answers++
		}
	}
}

// What was read of a run is dropped when its recording was opened again or deleted meanwhile: it may be out of date.
func TestStaleReadOfAnEndedRunIsDropped(t *testing.T) {
	const run = "run_00000000000000000000000001"
	for name, change := range map[string]func(*testing.T, *Recordings){
		"opened and closed": func(t *testing.T, r *Recordings) {
			if _, _, err := r.applyRun(1, probeChunk(run, 1, 2), false); err != nil {
				t.Fatal(err)
			}
			r.RunEnded(run)
		},
		"deleted": func(t *testing.T, r *Recordings) {
			if err := r.Delete(context.Background(), run); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			store := newHungList(t, run)
			store.after = true
			r := newRecordings(t.TempDir(), store, nil, time.Now)
			t.Cleanup(r.Close)
			r.askEnded("nod_a", run, func(seq uint64) { t.Errorf("answered %d from before the change", seq) })
			<-store.started
			store.mu.Lock()
			clear(store.hang)
			store.mu.Unlock()
			change(t, r)
			store.release <- struct{}{}
			waitUntil(t, "the read has ended", func() bool { return len(r.reads) == 0 })
			time.Sleep(50 * time.Millisecond) // and what follows it
			r.mu.Lock()
			defer r.mu.Unlock()
			if len(r.ends) != 0 {
				t.Errorf("cached %v", r.ends)
			}
		})
	}
}

// A question about a run that is being archived is answered once the upload has ended.
func TestQuestionWaitsForTheArchiveUpload(t *testing.T) {
	const run = "run_00000000000000000000000001"
	r := newRecordings(t.TempDir(), newHungList(t), nil, time.Now)
	t.Cleanup(r.Close)
	uploading := make(chan struct{})
	r.mu.Lock()
	r.archiving[run] = uploading
	r.mu.Unlock()
	answered := make(chan uint64, 1)
	r.askEnded("nod_a", run, func(seq uint64) { answered <- seq })
	select {
	case seq := <-answered:
		t.Fatalf("answered %d during the upload", seq)
	case <-time.After(200 * time.Millisecond):
	}
	r.mu.Lock()
	delete(r.archiving, run)
	r.mu.Unlock()
	close(uploading)
	select {
	case <-answered:
	case <-time.After(5 * time.Second):
		t.Fatal("not answered after the upload")
	}
}

// Reads that never return take no more places than one node may have, and all nodes together no more than there are.
func TestHungReadsAreBounded(t *testing.T) {
	old := probeReadTimeout
	probeReadTimeout = 500 * time.Millisecond
	t.Cleanup(func() { probeReadTimeout = old })
	var runs []string
	for i := range 20 {
		runs = append(runs, fmt.Sprintf("run_%026d", i+1))
	}
	store := newHungList(t, runs...)
	r := newRecordings(t.TempDir(), store, nil, time.Now)
	t.Cleanup(r.Close)
	started := func(want int) {
		t.Helper()
		waitUntil(t, "the reads have begun", func() bool { return len(store.started) >= want })
		time.Sleep(100 * time.Millisecond)
		if n := len(store.started); n != want {
			t.Fatalf("%d reads begun, want %d", n, want)
		}
	}
	for _, id := range runs[:8] {
		r.askEnded("nod_a", id, func(uint64) {})
	}
	started(maxNodeProbeReads)
	// Another node's question is still answered.
	answered := make(chan uint64, 1)
	r.askEnded("nod_b", "run_00000000000000000000000099", func(seq uint64) { answered <- seq })
	select {
	case <-answered:
	case <-time.After(5 * time.Second):
		t.Fatal("one node's hung reads left no place for another's")
	}
	for i, id := range runs[8:] {
		r.askEnded(fmt.Sprintf("nod_%d", i), id, func(uint64) {})
	}
	started(maxProbeReads)
}

// cutObjects is an archive store whose objects fail to read after their first bytes.
type cutObjects struct{ artifacts.Store }

func (c cutObjects) Open(ctx context.Context, key string) (artifacts.Object, error) {
	o, err := c.Store.Open(ctx, key)
	if err != nil {
		return nil, err
	}
	return &cutObject{Object: o}, nil
}

type cutObject struct {
	artifacts.Object
	read bool
}

func (c *cutObject) Read(p []byte) (int, error) {
	if c.read {
		return 0, errors.New("connection reset")
	}
	c.read = true
	return c.Object.Read(p[:min(len(p), 8)])
}

// An archived segment that can't be read to its end says nothing about what is stored: the question is not answered.
func TestFailedArchiveReadIsNotAnswered(t *testing.T) {
	const run = "run_00000000000000000000000001"
	dir := t.TempDir()
	store := newHungList(t)
	r := newRecordings(dir, store, nil, time.Now)
	t.Cleanup(r.Close)
	if _, _, err := r.applyRun(1, probeChunk(run, 1, 2, 3), false); err != nil {
		t.Fatal(err)
	}
	r.RunEnded(run)
	r.wg.Wait() // archived
	r.store = cutObjects{store}
	r.askEnded("nod_a", run, func(seq uint64) { t.Errorf("answered %d from a read that failed", seq) })
	waitUntil(t, "the read has ended", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return len(r.probing) == 0
	})
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.ends) != 0 {
		t.Errorf("cached %v", r.ends)
	}
}
