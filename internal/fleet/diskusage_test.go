package fleet

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// ADR-0121: a disk.usage report reaches the hook with the node that sent it, only from a session that negotiated
// minor 20, and only when it is well formed.
func TestDiskUsageReportDispatch(t *testing.T) {
	e := ulEnv(t)
	got := make(chan proto.DiskUsageReport, 4)
	e.svc.hub.DiskUsage = func(_ context.Context, nodeID string, rep proto.DiskUsageReport) {
		if nodeID != "nod_1" {
			t.Errorf("node %s", nodeID)
		}
		got <- rep
	}
	rep := proto.DiskUsageReport{ScanID: "s1", StartedAt: e.t0.Add(-time.Minute), FinishedAt: e.t0, Complete: true, IntervalNS: int64(time.Hour),
		Node: map[string]proto.DiskFigure{proto.DiskJournal: {Bytes: 1, Files: 1, Complete: true}}}
	send := func(rep proto.DiskUsageReport, minor int) error {
		t.Helper()
		b, err := proto.Encode(ids.New(ids.Message), proto.TypeDiskUsage, e.t0, rep)
		if err != nil {
			t.Fatal(err)
		}
		env, err := proto.Decode(b)
		if err != nil {
			t.Fatal(err)
		}
		return e.svc.hub.handle(e.ctx, &session{nodeID: "nod_1", seq: 1, minor: minor, log: slog.New(slog.DiscardHandler)}, env)
	}
	if err := send(rep, proto.MinorDiskUsage-1); err == nil {
		t.Error("a report below minor 20 accepted")
	}
	bad := rep
	bad.ScanID = ""
	if err := send(bad, proto.MinorDiskUsage); err == nil {
		t.Error("a malformed report accepted")
	}
	select {
	case r := <-got:
		t.Fatalf("a refused report reached the hook: %+v", r)
	case <-time.After(100 * time.Millisecond):
	}
	if err := send(rep, proto.MinorDiskUsage); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-got:
		if r.ScanID != "s1" || r.Node[proto.DiskJournal].Bytes != 1 {
			t.Fatalf("got %+v", r)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the report did not reach the hook")
	}
}

// ADR-0121 §5: purging a space deletes its disk usage rows and daily totals, and keeps other spaces' and node-level rows.
func TestPurgeSpaceDeletesDiskUsage(t *testing.T) {
	e := newGWEnv(t)
	e.exec(`UPDATE spaces SET state = 'archived' WHERE id = 'spc_a'`)
	e.exec(`INSERT INTO disk_usage (node_id, space_id, category, bytes, files, complete) VALUES ('nod_1', 'spc_a', 'work', 1, 1, 1), ('nod_1', 'spc_b', 'work', 2, 1, 1), ('nod_1', '', 'journal', 3, 1, 1)`)
	e.exec(`INSERT INTO disk_usage_daily (node_id, space_id, day, bytes) VALUES ('nod_1', 'spc_a', 0, 1), ('nod_1', 'spc_b', 0, 2)`)
	if err := e.svc.PurgeSpace(context.Background(), audit.System, "spc_a"); err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT count(*) FROM disk_usage WHERE space_id = 'spc_a'`) + e.count(`SELECT count(*) FROM disk_usage_daily WHERE space_id = 'spc_a'`); n != 0 {
		t.Errorf("purge kept %d rows of the space", n)
	}
	if n := e.count(`SELECT count(*) FROM disk_usage`); n != 2 {
		t.Errorf("purge removed other rows: %d left", n)
	}
	if n := e.count(`SELECT count(*) FROM disk_usage_daily`); n != 1 {
		t.Errorf("daily rows left: %d", n)
	}
}

// What the hook deletes in batches goes before the purge's own transaction; a failure of it keeps the space.
func TestPurgeSpaceCallsBeforeSpacePurge(t *testing.T) {
	e := newGWEnv(t)
	e.exec(`UPDATE spaces SET state = 'archived' WHERE id = 'spc_a'`)
	failed := errors.New("drain failed")
	var asked []string
	e.svc.opts.BeforeSpacePurge = func(_ context.Context, actor audit.Actor, spaceID string) error {
		if actor != audit.System {
			t.Errorf("hook actor %+v", actor)
		}
		asked = append(asked, spaceID)
		return failed
	}
	if err := e.svc.PurgeSpace(context.Background(), audit.System, "spc_a"); !errors.Is(err, failed) {
		t.Fatalf("purge: %v", err)
	}
	if n := e.count(`SELECT count(*) FROM spaces WHERE id = 'spc_a'`); n != 1 || len(asked) != 1 || asked[0] != "spc_a" {
		t.Fatalf("space %d, hook calls %v", n, asked)
	}
	failed = nil
	if err := e.svc.PurgeSpace(context.Background(), audit.System, "spc_a"); err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT count(*) FROM spaces WHERE id = 'spc_a'`); n != 0 || len(asked) != 2 {
		t.Fatalf("space %d, hook calls %v", n, asked)
	}
}

func diskEnvelope(t *testing.T, e *staleEnv, scan string) proto.Envelope {
	t.Helper()
	rep := proto.DiskUsageReport{ScanID: scan, StartedAt: e.t0.Add(-time.Minute), FinishedAt: e.t0, IntervalNS: int64(time.Hour)}
	b, err := proto.Encode(ids.New(ids.Message), proto.TypeDiskUsage, e.t0, rep)
	if err != nil {
		t.Fatal(err)
	}
	env, err := proto.Decode(b)
	if err != nil {
		t.Fatal(err)
	}
	return env
}

// A node that floods reports gets one in flight and one pending per session; the newest pending report replaces the
// older ones.
func TestDiskUsageFloodKeepsOneInFlightAndNewest(t *testing.T) {
	e := ulEnv(t)
	e.svc.hub.diskUsageMinGap = -1 // no gap: this test is about the in-flight bound
	var mu sync.Mutex
	var seen []string
	entered, release := make(chan struct{}, 8), make(chan struct{})
	e.svc.hub.DiskUsage = func(_ context.Context, _ string, rep proto.DiskUsageReport) {
		mu.Lock()
		seen = append(seen, rep.ScanID)
		mu.Unlock()
		entered <- struct{}{}
		<-release
	}
	s := &session{nodeID: "nod_1", seq: 1, minor: proto.MinorDiskUsage, log: slog.New(slog.DiscardHandler)}
	if err := e.svc.hub.handle(e.ctx, s, diskEnvelope(t, e, "scan-0")); err != nil {
		t.Fatal(err)
	}
	<-entered // scan-0 is in flight
	for i := 1; i <= 50; i++ {
		if err := e.svc.hub.handle(e.ctx, s, diskEnvelope(t, e, fmt.Sprintf("scan-%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	close(release)
	e.svc.hub.work.Wait()
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 || seen[0] != "scan-0" || seen[1] != "scan-50" {
		t.Fatalf("handled %v, want the first and the newest only", seen)
	}
}

// Reports closer than the minimum gap to the last accepted one are dropped and counted; a later one is accepted.
func TestDiskUsageMinGap(t *testing.T) {
	e := ulEnv(t)
	var mu sync.Mutex
	var seen []string
	e.svc.hub.DiskUsage = func(_ context.Context, _ string, rep proto.DiskUsageReport) {
		mu.Lock()
		seen = append(seen, rep.ScanID)
		mu.Unlock()
	}
	s := &session{nodeID: "nod_1", seq: 1, minor: proto.MinorDiskUsage, log: slog.New(slog.DiscardHandler)}
	send := func(scan string) {
		t.Helper()
		if err := e.svc.hub.handle(e.ctx, s, diskEnvelope(t, e, scan)); err != nil {
			t.Fatal(err)
		}
		e.svc.hub.work.Wait()
	}
	send("a")
	e.clk.Advance(DiskUsageMinGap - time.Second)
	send("b")
	if n := e.svc.hub.diskUsageDropped.Load(); n != 1 {
		t.Errorf("dropped %d, want 1", n)
	}
	e.clk.Advance(time.Second)
	send("c")
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 || seen[0] != "a" || seen[1] != "c" {
		t.Fatalf("handled %v", seen)
	}
}
