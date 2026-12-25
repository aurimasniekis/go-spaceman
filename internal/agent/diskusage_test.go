//go:build linux

package agent

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/sys/unix"

	"github.com/aurimasniekis/go-spaceman/internal/obs/metrics"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/runner/runnertest"
)

// diskAgent is an agent on a small data directory (dskTree) with the disk usage measurement on: the first scan 10 ms after
// the start. It holds alpha's lease as dskSpaceA.
func diskAgent(t *testing.T, edit func(*DiskUsageOptions)) (*Agent, string) {
	t.Helper()
	root := dskTree(t)
	// The journal refuses a folder others can read (dskTree's folders follow the umask).
	if err := os.Chmod(filepath.Join(root, "journal"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(root, "journal", "journal.db"), 0o600); err != nil {
		t.Fatal(err)
	}
	j, err := OpenJournal(context.Background(), filepath.Join(root, "journal"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = j.Close() })
	du := &DiskUsageOptions{Interval: time.Hour, Budget: time.Minute, FirstDelay: 10 * time.Millisecond}
	if edit != nil {
		edit(du)
	}
	a := New(j, Options{DataDir: root, Runner: runnertest.New(), Log: slog.New(slog.DiscardHandler), DiskUsage: du})
	a.leases[dskSpaceA] = leaseRow{SpaceID: dskSpaceA, Generation: 1, ExpiresAt: time.Now().Add(time.Hour), Workdir: "alpha"}
	t.Cleanup(func() { a.drain(10 * time.Second) })
	return a, root
}

// dropConn closes the agent's connection, as a network failure would; the agent reconnects.
func dropConn(a *Agent) {
	a.mu.Lock()
	c := a.conn
	a.mu.Unlock()
	if c != nil {
		_ = c.CloseNow()
	}
}

// nextDisk returns the next disk.usage report central receives.
func (fc *wsCentral) nextDisk(t *testing.T, within time.Duration) proto.DiskUsageReport {
	t.Helper()
	deadline := time.After(within)
	for {
		select {
		case env := <-fc.msgs:
			if env.Type != proto.TypeDiskUsage {
				continue
			}
			var rep proto.DiskUsageReport
			if err := env.Decode(&rep); err != nil {
				t.Fatal(err)
			}
			if err := rep.Validate(); err != nil {
				t.Fatalf("invalid report: %v", err)
			}
			return rep
		case <-deadline:
			t.Fatal("no disk.usage report")
		}
	}
}

// ADR-0121 §3: the scan's report goes to a minor-20 central when it ends, and again after each welcome while it is younger
// than the interval (not once it is older). Run folders are attributed through the journal.
func TestDiskUsageSentAndResentAfterWelcome(t *testing.T) {
	a, root := diskAgent(t, nil)
	if err := a.j.insertRun(context.Background(), runRow{RunID: "run_a1", SpaceID: dskSpaceA, Generation: 1, Desired: "running", State: proto.RunExited}); err != nil {
		t.Fatal(err)
	}
	fc := newWSCentral(t, proto.MinorDiskUsage)
	clk := runAgent(t, a, fc)
	rep := fc.nextDisk(t, 10*time.Second)
	if !rep.Complete || rep.IntervalNS != int64(time.Hour) || rep.FS.TotalBytes <= 0 {
		t.Fatalf("report %+v", rep)
	}
	var alpha *proto.DiskSpace
	for i, s := range rep.Spaces {
		if s.SpaceID == dskSpaceA {
			alpha = &rep.Spaces[i]
		}
	}
	if alpha == nil || alpha.Workdir != "alpha" {
		t.Fatalf("no entry for the leased space: %+v", rep.Spaces)
	}
	if got, want := alpha.Categories[proto.DiskRuns], du(t, filepath.Join(root, "runs", "run_a1")); got.Bytes < want.Bytes || got.Files < want.Files {
		t.Fatalf("runs %+v, want at least the journaled run's folder %+v", got, want)
	}
	// Reconnect: the same report again.
	dropConn(a)
	if again := fc.nextDisk(t, 10*time.Second); again.ScanID != rep.ScanID {
		t.Fatalf("resent %s, want %s", again.ScanID, rep.ScanID)
	}
	if n := a.disk.scans.Load(); n != 1 {
		t.Fatalf("%d scans, want 1 (a reconnect resends, it does not scan)", n)
	}
	// Older than the interval: not resent.
	clk.Advance(time.Hour)
	dropConn(a)
	fc.next(t, proto.TypeHello)
	fc.none(t, proto.TypeDiskUsage, 300*time.Millisecond)
}

// A central below minor 20 never gets disk.usage; the scan still runs and its report is kept for a newer one.
func TestDiskUsageNotSentBelowMinor20(t *testing.T) {
	a, _ := diskAgent(t, nil)
	fc := newWSCentral(t, proto.MinorDiskUsage-1)
	runAgent(t, a, fc)
	fc.next(t, proto.TypeHello)
	waitUntil(t, "a scan kept", func() bool {
		a.disk.mu.Lock()
		defer a.disk.mu.Unlock()
		return a.disk.report != nil
	})
	fc.none(t, proto.TypeDiskUsage, 300*time.Millisecond)
}

// Interval 0: no scan, and an empty report with interval 0 tells central the measurement is off.
func TestDiskUsageOff(t *testing.T) {
	a, _ := diskAgent(t, func(o *DiskUsageOptions) { o.Interval = 0 })
	fc := newWSCentral(t, proto.MinorDiskUsage)
	runAgent(t, a, fc)
	rep := fc.nextDisk(t, 10*time.Second)
	if rep.IntervalNS != 0 || len(rep.Spaces) != 0 || len(rep.Node) != 0 || a.disk.scans.Load() != 0 {
		t.Fatalf("off report %+v, %d scans", rep, a.disk.scans.Load())
	}
	dropConn(a)
	if again := fc.nextDisk(t, 10*time.Second); again.ScanID != rep.ScanID {
		t.Fatalf("off report not resent after the welcome")
	}
}

// No options: nothing at all (the agents of other tests).
func TestDiskUsageWithoutOptions(t *testing.T) {
	a, _ := diskAgent(t, nil)
	a.o.DiskUsage = nil
	fc := newWSCentral(t, proto.MinorDiskUsage)
	runAgent(t, a, fc)
	fc.next(t, proto.TypeHello)
	fc.none(t, proto.TypeDiskUsage, 300*time.Millisecond)
}

// Two reports on one connection are at least diskSendGap apart (central drops one within a minute of the last): a scan
// that ends right after the resend waits out the gap, then the newest report goes.
func TestDiskUsageSendGap(t *testing.T) {
	old := diskSendGap
	diskSendGap = 400 * time.Millisecond
	t.Cleanup(func() { diskSendGap = old })
	a, _ := diskAgent(t, nil)
	fc := newWSCentral(t, proto.MinorDiskUsage)
	runAgent(t, a, fc)
	first := fc.nextDisk(t, 10*time.Second)
	sentAt := time.Now()
	// The first scan sends its report before it clears its running flag.
	waitUntil(t, "the first scan ended", func() bool { return !a.disk.scanning.Load() })
	if !a.runDiskScan(context.Background()) {
		t.Fatal("scan skipped")
	}
	second := fc.nextDisk(t, 10*time.Second)
	if time.Since(sentAt) < 300*time.Millisecond || second.ScanID == first.ScanID {
		t.Fatalf("second report after %s (same scan %v)", time.Since(sentAt), second.ScanID == first.ScanID)
	}
}

// A newer report that is set while a write is in flight waits for it and then for the gap, counted from the end of the
// write: exactly two reports arrive, the second at least the gap after the first.
func TestDiskUsageSendGapHeldWrite(t *testing.T) {
	old := diskSendGap
	diskSendGap = 400 * time.Millisecond
	t.Cleanup(func() { diskSendGap = old })
	a, _ := diskAgent(t, func(o *DiskUsageOptions) { o.FirstDelay = time.Hour })
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	a.disk.beforeWrite = func() {
		once.Do(func() { close(entered); <-release })
	}
	fc := newWSCentral(t, proto.MinorDiskUsage)
	runAgent(t, a, fc)
	waitUntil(t, "connected", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.connected && a.minor >= proto.MinorDiskUsage
	})
	mk := func() proto.DiskUsageReport {
		now := time.Now()
		return proto.DiskUsageReport{ScanID: newScanID(), StartedAt: now, FinishedAt: now, Complete: true,
			Spaces: []proto.DiskSpace{}, Node: map[string]proto.DiskFigure{}}
	}
	r1, r2 := mk(), mk()
	done := make(chan struct{})
	go func() { a.setDiskReport(r1); close(done) }()
	<-entered
	go a.setDiskReport(r2) // the first write is in flight: this one waits (in its own goroutine: a mutant may block it)
	time.Sleep(250 * time.Millisecond)
	close(release)
	first := fc.nextDisk(t, 10*time.Second)
	firstAt := time.Now()
	<-done
	second := fc.nextDisk(t, 10*time.Second)
	if first.ScanID != r1.ScanID || second.ScanID != r2.ScanID {
		t.Fatalf("reports %s then %s, want %s then %s", first.ScanID, second.ScanID, r1.ScanID, r2.ScanID)
	}
	if d := time.Since(firstAt); d < diskSendGap-100*time.Millisecond {
		t.Fatalf("the newer report came %s after the first, want at least %s", d, diskSendGap)
	}
	fc.none(t, proto.TypeDiskUsage, diskSendGap+400*time.Millisecond) // a third one would be a stale resend
}

// A scan never starts while one runs (the timer's skip): a second start returns at once without scanning.
func TestDiskUsageNoOverlap(t *testing.T) {
	a, _ := diskAgent(t, func(o *DiskUsageOptions) { o.FirstDelay = time.Hour })
	release, inWalk := make(chan struct{}), make(chan struct{})
	a.disk.walkStarted = func() { close(inWalk); <-release }
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); a.runDiskScan(context.Background()) }()
	<-inWalk
	a.disk.walkStarted = nil
	for range 3 {
		if a.runDiskScan(context.Background()) {
			t.Fatal("a second scan started while one ran")
		}
	}
	close(release)
	wg.Wait()
	if n := a.disk.scans.Load(); n != 1 {
		t.Fatalf("%d scans", n)
	}
	if !a.runDiskScan(context.Background()) {
		t.Fatal("no scan after the first ended")
	}
}

// Shutdown cancels a running scan: it stops at its next check, keeps and sends nothing.
func TestDiskUsageShutdownCancels(t *testing.T) {
	old := diskCheckEvery
	diskCheckEvery = 1
	t.Cleanup(func() { diskCheckEvery = old })
	a, _ := diskAgent(t, func(o *DiskUsageOptions) { o.FirstDelay, o.MaxEntriesPerSecond = time.Hour, 2 }) // ~45 s for the tree
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.runDiskScan(ctx); close(done) }()
	time.Sleep(200 * time.Millisecond)
	start := time.Now()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the scan did not stop")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("stopped after %s", time.Since(start))
	}
	a.disk.mu.Lock()
	defer a.disk.mu.Unlock()
	if a.disk.report != nil {
		t.Fatal("a cancelled scan kept a report")
	}
}

// The scan is recorded in the metrics, without labels.
func TestDiskUsageMetrics(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := metrics.NewAgentDisk(reg)
	a, _ := diskAgent(t, func(o *DiskUsageOptions) { o.FirstDelay, o.Metrics = time.Hour, m })
	a.runDiskScan(context.Background())
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]float64{}
	for _, mf := range mfs {
		for _, mt := range mf.GetMetric() {
			if len(mt.GetLabel()) != 0 {
				t.Errorf("%s has labels", mf.GetName())
			}
			switch {
			case mt.GetCounter() != nil:
				got[mf.GetName()] = mt.GetCounter().GetValue()
			case mt.GetHistogram() != nil:
				got[mf.GetName()] = float64(mt.GetHistogram().GetSampleCount())
			}
		}
	}
	if got["spaceman_agent_disk_scan_seconds"] != 1 || got["spaceman_agent_disk_scan_entries_total"] < 50 || got["spaceman_agent_disk_scan_incomplete_total"] != 0 || len(got) != 3 {
		t.Fatalf("metrics %v", got)
	}
}

// threadNice reads a thread's nice value from /proc.
func threadNice(t *testing.T, tid int) int {
	t.Helper()
	b, err := os.ReadFile("/proc/self/task/" + strconv.Itoa(tid) + "/stat")
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	fields := strings.Fields(s[strings.LastIndexByte(s, ')')+2:]) // after "pid (comm) "
	n, err := strconv.Atoi(fields[16])                            // field 19: nice
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func threadIOClass(tid int) int {
	v, _, e := unix.Syscall(unix.SYS_IOPRIO_GET, ioprioWhoProcess, uintptr(tid), 0)
	if e != 0 {
		return -1
	}
	return int(v >> ioprioClassShift)
}

// The walk's thread runs at nice 19 in the idle I/O class; no other thread of the process takes that priority, not even
// threads the runtime starts while the walk's thread is locked, and the walk's thread does not outlive it.
func TestDiskWalkThreadPriority(t *testing.T) {
	a, _ := diskAgent(t, func(o *DiskUsageOptions) { o.FirstDelay = time.Hour })
	// A walk thread of an earlier test that was the main thread stays (Go parks a locked main thread instead of ending it,
	// and never runs anything on it again): such threads are left out.
	before := map[int]bool{}
	if tasks, err := os.ReadDir("/proc/self/task"); err == nil {
		for _, task := range tasks {
			tid, _ := strconv.Atoi(task.Name())
			before[tid] = threadNice(t, tid) != 0
		}
	}
	var walkTid, nice, class int
	a.disk.walkStarted = func() {
		walkTid = unix.Gettid()
		nice, class = threadNice(t, walkTid), threadIOClass(walkTid)
		// Make the runtime start threads now: goroutines blocked in system calls each hold one.
		var wg sync.WaitGroup
		for range 16 {
			wg.Add(1)
			go func() { defer wg.Done(); _ = unix.Nanosleep(&unix.Timespec{Nsec: 50e6}, nil) }()
		}
		wg.Wait()
	}
	a.runDiskScan(context.Background())
	if nice != 19 || class != ioprioClassIdle {
		t.Fatalf("walk thread nice %d I/O class %d, want 19 and %d", nice, class, ioprioClassIdle)
	}
	tasks, err := os.ReadDir("/proc/self/task")
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range tasks {
		tid, _ := strconv.Atoi(task.Name())
		if tid == walkTid || before[tid] {
			continue // still exiting, or a parked walk thread of an earlier test
		}
		if n := threadNice(t, tid); n != 0 {
			t.Errorf("thread %d has nice %d", tid, n)
		}
		if c := threadIOClass(tid); c == ioprioClassIdle {
			t.Errorf("thread %d is in the idle I/O class", tid)
		}
	}
	if walkTid == os.Getpid() {
		return // the main thread: Go parks it for good instead
	}
	waitUntil(t, "the walk's thread exited", func() bool {
		_, err := os.Stat("/proc/self/task/" + strconv.Itoa(walkTid))
		return os.IsNotExist(err)
	})
}
