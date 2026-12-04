package diskusage

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/storetest"
)

const (
	spcA = "spc_" + "aaaaaaaaaaaaaaaaaaaaaaaaaa"
	spcB = "spc_" + "bbbbbbbbbbbbbbbbbbbbbbbbbb"
	spcC = "spc_" + "cccccccccccccccccccccccccc"
)

type fx struct {
	t   *testing.T
	ctx context.Context
	s   *store.Store
	clk *clock.Fake
	svc *Service
}

func newFx(t *testing.T) *fx {
	t.Helper()
	clk := clock.NewFake(time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC))
	s := storetest.Open(t, storetest.WithClock(clk))
	f := &fx{t: t, ctx: context.Background(), s: s, clk: clk, svc: New(s, Options{Clock: clk})}
	f.exec(`INSERT INTO nodes (id, name, state, capacity, created_at, created_by, updated_at) VALUES ('nod_1', 'n1', 'active', 4, 0, 't', 0), ('nod_2', 'n2', 'active', 4, 0, 't', 0)`,
		`INSERT INTO spaces (id, slug, name, node_id, state, workdir, created_at, created_by, updated_at) VALUES
		('`+spcA+`', 'aaa', 'Alpha', 'nod_1', 'active', 'aaa-aaaaaaaa', 0, 't', 0), ('`+spcB+`', 'bbb', 'Beta', 'nod_1', 'active', 'bbb-bbbbbbbb', 0, 't', 0)`)
	return f
}

func (f *fx) exec(qs ...string) {
	f.t.Helper()
	if err := f.s.W().TxNamed(f.ctx, "seed", func(tx *store.Tx) error {
		for _, q := range qs {
			if _, err := tx.SQL.ExecContext(f.ctx, q); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fx) count(q string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.s.ReadDB().QueryRowContext(f.ctx, q, args...).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func fig(b int64) proto.DiskFigure { return proto.DiskFigure{Bytes: b, Files: b / 10, Complete: true} }

// report builds a valid report that finished at the fixture's now plus age.
func (f *fx) report(scan string, age time.Duration, spaces []proto.DiskSpace, node map[string]proto.DiskFigure) proto.DiskUsageReport {
	fin := f.clk.Now().Add(age)
	return proto.DiskUsageReport{ScanID: scan, StartedAt: fin.Add(-time.Minute), FinishedAt: fin, Complete: true, IntervalNS: int64(time.Hour), Entries: 7,
		FS: proto.DiskFS{TotalBytes: 1000, FreeBytes: 400}, Spaces: spaces, Node: node}
}

func total(u SpaceUsage) map[string]int64 {
	m := map[string]int64{}
	for _, c := range u.Categories {
		m[c.Name] = c.Bytes
	}
	return m
}

// A scripted node's report is stored and read back through ForSpace, ForNode and List.
func TestReportStoresAndReadsBack(t *testing.T) {
	f := newFx(t)
	rep := f.report("s1", 0, []proto.DiskSpace{
		{SpaceID: spcA, Workdir: "aaa-aaaaaaaa", Categories: map[string]proto.DiskFigure{proto.DiskWorktrees: fig(500), proto.DiskRepositories: fig(100), proto.DiskRuns: {Bytes: 5, Files: 1}}},
		{Workdir: "bbb-bbbbbbbb", Categories: map[string]proto.DiskFigure{proto.DiskMemory: fig(30)}}, // resolved through the workdir
	}, map[string]proto.DiskFigure{proto.DiskJournal: fig(70), proto.DiskTmp: fig(10)})
	res, err := f.svc.Report(f.ctx, "nod_1", rep)
	if err != nil || !res.Stored || res.Dropped != 0 || res.Unattributed != 0 {
		t.Fatalf("report: %+v %v", res, err)
	}
	us, err := f.svc.ForSpace(f.ctx, spcA, true)
	if err != nil || len(us) != 1 {
		t.Fatalf("for space: %+v %v", us, err)
	}
	u := us[0]
	if u.NodeID != "nod_1" || u.Total != 605 || u.Complete {
		t.Errorf("space A: node %s total %d complete %v (runs is incomplete)", u.NodeID, u.Total, u.Complete)
	}
	if got := []string{u.Categories[0].Name, u.Categories[1].Name, u.Categories[2].Name}; strings.Join(got, ",") != "repositories,worktrees,runs" {
		t.Errorf("category order %v", got)
	}
	if b := f.mustFor(spcB); b.Total != 30 || !b.Complete || b.Scan.Stale || b.Scan.Interval != time.Hour || b.Scan.FSFree != 400 || b.Scan.Entries != 7 {
		t.Errorf("space B: %+v", b)
	}
	nu, err := f.svc.ForNode(f.ctx, "nod_1")
	if err != nil || len(nu.Categories) != 2 || nu.Categories[0].Name != proto.DiskJournal || len(nu.Spaces) != 2 ||
		nu.Spaces[0].SpaceID != spcA || nu.Spaces[0].Name != "Alpha" || nu.Spaces[0].Total != 605 || nu.Scan.ScanID != "s1" || !nu.Scan.FinishedAt.Equal(rep.FinishedAt) {
		t.Fatalf("for node: %+v %v", nu, err)
	}
	if _, err := f.svc.ForNode(f.ctx, "nod_2"); !errors.Is(err, ErrNoScan) {
		t.Errorf("node without a scan: %v", err)
	}
	if empty, err := f.svc.ForSpace(f.ctx, "spc_none", true); err != nil || len(empty) != 0 {
		t.Errorf("unknown space: %v %v", empty, err)
	}
}

func (f *fx) mustFor(space string) SpaceUsage {
	f.t.Helper()
	us, err := f.svc.ForSpace(f.ctx, space, true)
	if err != nil || len(us) != 1 {
		f.t.Fatalf("for space %s: %v %v", space, us, err)
	}
	return us[0]
}

// A report replaces the node's previous figures; categories and spaces that are gone disappear.
func TestReportReplaces(t *testing.T) {
	f := newFx(t)
	_, err := f.svc.Report(f.ctx, "nod_1", f.report("s1", 0, []proto.DiskSpace{
		{SpaceID: spcA, Categories: map[string]proto.DiskFigure{proto.DiskWorktrees: fig(500), proto.DiskWork: fig(50)}},
		{SpaceID: spcB, Categories: map[string]proto.DiskFigure{proto.DiskWork: fig(40)}}},
		map[string]proto.DiskFigure{proto.DiskJournal: fig(70)}))
	if err != nil {
		t.Fatal(err)
	}
	f.clk.Advance(time.Hour)
	res, err := f.svc.Report(f.ctx, "nod_1", f.report("s2", 0, []proto.DiskSpace{
		{SpaceID: spcA, Categories: map[string]proto.DiskFigure{proto.DiskWorktrees: fig(20)}}},
		map[string]proto.DiskFigure{proto.DiskOther: fig(9)}))
	if err != nil || !res.Stored {
		t.Fatalf("%+v %v", res, err)
	}
	if got := total(f.mustFor(spcA)); len(got) != 1 || got[proto.DiskWorktrees] != 20 {
		t.Errorf("space A after replace: %v", got)
	}
	if us, _ := f.svc.ForSpace(f.ctx, spcB, true); len(us) != 0 {
		t.Errorf("space B kept: %+v", us)
	}
	if nu, _ := f.svc.ForNode(f.ctx, "nod_1"); len(nu.Categories) != 1 || nu.Categories[0].Name != proto.DiskOther || nu.Scan.ScanID != "s2" {
		t.Errorf("node after replace: %+v", nu)
	}
	// Another node's figures are untouched by nod_1's report.
	if _, err := f.svc.Report(f.ctx, "nod_2", f.report("n2", 0, nil, map[string]proto.DiskFigure{proto.DiskJournal: fig(1)})); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Report(f.ctx, "nod_1", f.report("s3", time.Minute, nil, nil)); err != nil {
		t.Fatal(err)
	}
	if nu, _ := f.svc.ForNode(f.ctx, "nod_2"); len(nu.Categories) != 1 {
		t.Errorf("nod_2 changed: %+v", nu)
	}
}

// A report that finished at or before the stored scan (a re-send, or a late older one) changes nothing.
func TestOlderReportIgnored(t *testing.T) {
	f := newFx(t)
	newer := f.report("new", 0, []proto.DiskSpace{{SpaceID: spcA, Categories: map[string]proto.DiskFigure{proto.DiskWork: fig(100)}}}, nil)
	if res, err := f.svc.Report(f.ctx, "nod_1", newer); err != nil || !res.Stored {
		t.Fatalf("%+v %v", res, err)
	}
	for name, rep := range map[string]proto.DiskUsageReport{
		"re-send": newer,
		"older":   f.report("old", -time.Hour, []proto.DiskSpace{{SpaceID: spcA, Categories: map[string]proto.DiskFigure{proto.DiskWork: fig(999)}}}, nil),
	} {
		res, err := f.svc.Report(f.ctx, "nod_1", rep)
		if err != nil || res.Stored {
			t.Errorf("%s: %+v %v", name, res, err)
		}
	}
	if u := f.mustFor(spcA); u.Total != 100 || u.Scan.ScanID != "new" {
		t.Errorf("figures changed: %+v", u)
	}
}

// A node whose clock runs ahead cannot pin a future scan time that blocks later reports.
func TestFutureFinishedAtClamped(t *testing.T) {
	f := newFx(t)
	if res, err := f.svc.Report(f.ctx, "nod_1", f.report("ahead", 48*time.Hour, nil, nil)); err != nil || !res.Stored {
		t.Fatalf("%+v %v", res, err)
	}
	f.clk.Advance(time.Hour)
	if res, err := f.svc.Report(f.ctx, "nod_1", f.report("later", 0, nil, nil)); err != nil || !res.Stored {
		t.Fatalf("a later report was refused: %+v %v", res, err)
	}
}

// Unknown categories (and categories at the wrong level) are dropped and counted, never stored.
func TestUnknownCategoriesDropped(t *testing.T) {
	f := newFx(t)
	res, err := f.svc.Report(f.ctx, "nod_1", f.report("s1", 0, []proto.DiskSpace{
		{SpaceID: spcA, Categories: map[string]proto.DiskFigure{proto.DiskWork: fig(10), "future_thing": fig(5), proto.DiskJournal: fig(7)}}},
		map[string]proto.DiskFigure{proto.DiskJournal: fig(1), "newer_node_thing": fig(2), proto.DiskWork: fig(3)}))
	if err != nil || !res.Stored || res.Dropped != 4 {
		t.Fatalf("%+v %v", res, err)
	}
	if got := total(f.mustFor(spcA)); len(got) != 1 || got[proto.DiskWork] != 10 {
		t.Errorf("space A: %v", got)
	}
	if f.count(`SELECT count(*) FROM disk_usage WHERE category IN ('future_thing', 'newer_node_thing')`) != 0 {
		t.Error("an unknown category was stored")
	}
	if nu, _ := f.svc.ForNode(f.ctx, "nod_1"); nu.Scan.Dropped != 4 || len(nu.Categories) != 1 {
		t.Errorf("node: %+v", nu)
	}
}

// A workdir central cannot resolve, a space ID that does not exist and a workdir of another node's space go to the
// node's "unattributed" category, summed.
func TestUnknownWorkdirGoesToUnattributed(t *testing.T) {
	f := newFx(t)
	f.exec(`INSERT INTO spaces (id, slug, name, node_id, state, workdir, created_at, created_by, updated_at) VALUES ('spc_other', 'ooo', 'O', 'nod_2', 'active', 'ooo-oooooooo', 0, 't', 0)`)
	res, err := f.svc.Report(f.ctx, "nod_1", f.report("s1", 0, []proto.DiskSpace{
		{Workdir: "ghost-12345678", Categories: map[string]proto.DiskFigure{proto.DiskWorktrees: fig(100), proto.DiskWork: fig(20)}},
		{SpaceID: "spc_" + strings.Repeat("z", 26), Categories: map[string]proto.DiskFigure{proto.DiskRepositories: fig(30)}},
		{Workdir: "ooo-oooooooo", Categories: map[string]proto.DiskFigure{proto.DiskWork: {Bytes: 1, Files: 1}}},
	}, map[string]proto.DiskFigure{proto.DiskUnattributed: fig(4)}))
	if err != nil || res.Unattributed != 3 || res.Dropped != 0 {
		t.Fatalf("%+v %v", res, err)
	}
	if f.count(`SELECT count(*) FROM disk_usage WHERE space_id <> ''`) != 0 {
		t.Error("figures were attributed to a space")
	}
	nu, err := f.svc.ForNode(f.ctx, "nod_1")
	if err != nil || len(nu.Categories) != 1 || nu.Categories[0].Name != proto.DiskUnattributed || nu.Categories[0].Bytes != 155 || nu.Categories[0].Complete {
		t.Fatalf("%+v %v", nu, err)
	}
}

// Sums saturate instead of overflowing.
func TestSumsSaturate(t *testing.T) {
	f := newFx(t)
	huge := proto.DiskFigure{Bytes: proto.DiskMaxValue, Files: proto.DiskMaxValue, Complete: true}
	if _, err := f.svc.Report(f.ctx, "nod_1", f.report("s1", 0, []proto.DiskSpace{
		{SpaceID: spcA, Categories: map[string]proto.DiskFigure{proto.DiskWork: huge, proto.DiskWorktrees: huge, proto.DiskRuns: huge}},
		{SpaceID: spcA, Categories: map[string]proto.DiskFigure{proto.DiskWork: huge}}}, nil)); err != nil {
		t.Fatal(err)
	}
	if u := f.mustFor(spcA); u.Total != proto.DiskMaxValue || total(u)[proto.DiskWork] != proto.DiskMaxValue {
		t.Errorf("total %d, work %d", u.Total, total(u)[proto.DiskWork])
	}
}

// An invalid report is refused and stores nothing.
func TestInvalidReportRefused(t *testing.T) {
	f := newFx(t)
	rep := f.report("", 0, nil, nil)
	if _, err := f.svc.Report(f.ctx, "nod_1", rep); err == nil {
		t.Error("invalid report accepted")
	}
	if f.count(`SELECT count(*) FROM disk_usage_scans`) != 0 {
		t.Error("scan stored")
	}
}

func TestStaleAndIncomplete(t *testing.T) {
	f := newFx(t)
	rep := f.report("s1", 0, []proto.DiskSpace{{SpaceID: spcA, Categories: map[string]proto.DiskFigure{proto.DiskWork: fig(10)}}}, nil)
	rep.Complete = false
	if _, err := f.svc.Report(f.ctx, "nod_1", rep); err != nil {
		t.Fatal(err)
	}
	u := f.mustFor(spcA)
	if u.Complete || u.Scan.Complete || u.Scan.Stale {
		t.Errorf("fresh incomplete scan: %+v", u)
	}
	f.clk.Advance(3*time.Hour + time.Minute)
	if !f.mustFor(spcA).Scan.Stale {
		t.Error("a scan older than three intervals is not stale")
	}
	// Interval 0: the measurement is off; never stale.
	off := f.report("s2", 4*time.Hour, nil, nil)
	off.IntervalNS = 0
	f.clk.Advance(5 * time.Hour)
	if _, err := f.svc.Report(f.ctx, "nod_1", off); err != nil {
		t.Fatal(err)
	}
	f.clk.Advance(1000 * time.Hour)
	if nu, _ := f.svc.ForNode(f.ctx, "nod_1"); nu.Scan.Stale || nu.Scan.Interval != 0 {
		t.Errorf("off scan: %+v", nu.Scan)
	}
}

func TestListScope(t *testing.T) {
	f := newFx(t)
	f.exec("INSERT INTO space_repository_reports (space_id, node_id) VALUES ('" + spcA + "', 'nod_2')")
	f.exec(`INSERT INTO spaces (id, slug, name, node_id, state, workdir, created_at, created_by, updated_at) VALUES ('` + spcC + `', 'ccc', 'C', 'nod_2', 'active', 'ccc', 0, 't', 0)`)
	for node, sp := range map[string][]proto.DiskSpace{
		"nod_1": {{SpaceID: spcA, Categories: map[string]proto.DiskFigure{proto.DiskWork: fig(10)}}, {SpaceID: spcB, Categories: map[string]proto.DiskFigure{proto.DiskWork: fig(20)}}},
		"nod_2": {{SpaceID: spcA, Categories: map[string]proto.DiskFigure{proto.DiskWork: fig(30)}}, {SpaceID: spcC, Categories: map[string]proto.DiskFigure{proto.DiskWork: fig(40)}}},
	} {
		if _, err := f.svc.Report(f.ctx, node, f.report("s-"+node, 0, sp, map[string]proto.DiskFigure{proto.DiskJournal: fig(5)})); err != nil {
			t.Fatal(err)
		}
	}
	ids := func(l Listing) string {
		var out []string
		for _, u := range l.Spaces {
			out = append(out, u.SpaceID[len(u.SpaceID)-2:]+"@"+u.NodeID)
		}
		return strings.Join(out, " ")
	}
	cases := []struct {
		name  string
		scope Scope
		want  string
		nodes int
	}{
		{"all", Scope{AllSpaces: true, NodeLevel: true}, "aa@nod_1 aa@nod_2 bb@nod_1 cc@nod_2", 2},
		{"member of A only", Scope{Spaces: map[string]bool{spcA: true}}, "aa@nod_1 aa@nod_2", -1},
		{"nothing", Scope{}, "", -1},
		{"node filter", Scope{AllSpaces: true, NodeID: "nod_2", NodeLevel: true}, "aa@nod_2 cc@nod_2", 1},
		{"space filter", Scope{AllSpaces: true, SpaceID: spcB}, "bb@nod_1", -1},
		{"filter outside scope", Scope{Spaces: map[string]bool{spcA: true}, SpaceID: spcB}, "", -1},
	}
	for _, c := range cases {
		l, err := f.svc.List(f.ctx, c.scope)
		if err != nil || ids(l) != c.want {
			t.Errorf("%s: %q %v, want %q", c.name, ids(l), err, c.want)
			continue
		}
		if c.nodes < 0 && l.Nodes != nil {
			t.Errorf("%s: node-level data without node:read: %+v", c.name, l.Nodes)
		}
		if c.nodes >= 0 && (len(l.Nodes) != c.nodes || len(l.Nodes[0].Categories) != 1) {
			t.Errorf("%s: nodes %+v", c.name, l.Nodes)
		}
	}
}

// One daily total per node and space, the last value of the day wins, and History reads them back oldest first.
func TestDailyTotalsAndHistory(t *testing.T) {
	f := newFx(t)
	scan := func(id string, b int64) {
		t.Helper()
		if _, err := f.svc.Report(f.ctx, "nod_1", f.report(id, 0, []proto.DiskSpace{{SpaceID: spcA, Categories: map[string]proto.DiskFigure{proto.DiskWork: fig(b), proto.DiskRuns: fig(1)}}}, nil)); err != nil {
			t.Fatal(err)
		}
	}
	scan("a", 100)
	f.clk.Advance(time.Hour)
	scan("b", 200) // same UTC day: replaces
	f.clk.Advance(24 * time.Hour)
	scan("c", 50)
	h, err := f.svc.History(f.ctx, spcA, 30)
	if err != nil || len(h) != 2 || h[0].Bytes != 201 || h[1].Bytes != 51 || !h[0].Day.Equal(time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)) || h[0].NodeID != "nod_1" {
		t.Fatalf("history %+v %v", h, err)
	}
	if h, _ := f.svc.History(f.ctx, spcA, 1); len(h) != 1 || h[0].Bytes != 51 {
		t.Errorf("one day: %+v", h)
	}
	if f.count(`SELECT count(*) FROM disk_usage_daily WHERE space_id = ''`) != 0 {
		t.Error("a node-level daily row")
	}
}

// Deleting a node removes its figures, scan and daily totals through the foreign keys.
func TestNodeDeleteCascades(t *testing.T) {
	f := newFx(t)
	f.exec("INSERT INTO space_repository_reports (space_id, node_id) VALUES ('" + spcA + "', 'nod_2')")
	if _, err := f.svc.Report(f.ctx, "nod_2", f.report("s", 0, []proto.DiskSpace{{SpaceID: spcA, Categories: map[string]proto.DiskFigure{proto.DiskWork: fig(10)}}}, map[string]proto.DiskFigure{proto.DiskJournal: fig(1)})); err != nil {
		t.Fatal(err)
	}
	if f.count(`SELECT count(*) FROM disk_usage`) != 2 || f.count(`SELECT count(*) FROM disk_usage_daily`) != 1 {
		t.Fatal("seed")
	}
	f.exec(`DELETE FROM nodes WHERE id = 'nod_2'`)
	for _, tb := range []string{"disk_usage", "disk_usage_scans", "disk_usage_daily"} {
		if n := f.count(`SELECT count(*) FROM ` + tb); n != 0 {
			t.Errorf("%s kept %d rows", tb, n)
		}
	}
}

// A report for a node central does not know is an error, not a stored orphan.
func TestUnknownNodeRefused(t *testing.T) {
	f := newFx(t)
	if _, err := f.svc.Report(f.ctx, "nod_none", f.report("s", 0, nil, nil)); err == nil {
		t.Error("a report for an unknown node was stored")
	}
}

// Without node:read the listing carries no node-level scan fields; with it they are there.
func TestListStripsNodeLevelFieldsWithoutNodeRead(t *testing.T) {
	f := newFx(t)
	rep := f.report("s1", 0, []proto.DiskSpace{{SpaceID: spcA, Categories: map[string]proto.DiskFigure{"future": fig(1), proto.DiskWork: fig(10)}}}, nil)
	rep.SkippedMounts = 3
	if _, err := f.svc.Report(f.ctx, "nod_1", rep); err != nil {
		t.Fatal(err)
	}
	for _, nodeLevel := range []bool{false, true} {
		l, err := f.svc.List(f.ctx, Scope{AllSpaces: true, NodeLevel: nodeLevel})
		if err != nil || len(l.Spaces) != 1 {
			t.Fatalf("%v %+v", err, l)
		}
		fs, err := f.svc.ForSpace(f.ctx, spcA, nodeLevel)
		if err != nil || len(fs) != 1 {
			t.Fatalf("%v %+v", err, fs)
		}
		for name, sc := range map[string]Scan{"list": l.Spaces[0].Scan, "for space": fs[0].Scan} {
			has := sc.FSTotal != 0 || sc.FSFree != 0 || sc.Entries != 0 || sc.Dropped != 0 || sc.SkippedMounts != 0
			if has != nodeLevel {
				t.Errorf("%s with nodeLevel=%v: %+v", name, nodeLevel, sc)
			}
			if sc.ScanID != "s1" || sc.Interval != time.Hour || !sc.FinishedAt.Equal(rep.FinishedAt) {
				t.Errorf("%s: the space-level scan fields were lost: %+v", name, sc)
			}
		}
	}
}

// A space ID is attributed only when the space is known on the reporting node: placed there, with a run there, or with
// repositories it reported. Anything else is counted as unattributed.
func TestSpaceIDScopedToReportingNode(t *testing.T) {
	f := newFx(t)
	f.exec("INSERT INTO spaces (id, slug, name, node_id, state, workdir, created_at, created_by, updated_at) VALUES ('"+spcC+"', 'ccc', 'C', 'nod_1', 'active', 'ccc-cccccccc', 0, 't', 0)",
		"INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, desired, observed, launch_json, created_at, created_by, updated_at, observed_at) VALUES ('run_1', '"+spcB+"', 'nod_2', 1, 'worker', 'implementor', 'claude-code', 'ins_1', 'running', 'running', '{}', 0, 't', 0, 0)",
		"INSERT INTO space_repository_reports (space_id, node_id) VALUES ('"+spcC+"', 'nod_2')")
	res, err := f.svc.Report(f.ctx, "nod_2", f.report("s1", 0, []proto.DiskSpace{
		{SpaceID: spcA, Categories: map[string]proto.DiskFigure{proto.DiskWork: fig(10)}},         // placed on nod_1 only
		{SpaceID: spcB, Categories: map[string]proto.DiskFigure{proto.DiskWork: fig(20)}},         // has a run on nod_2
		{SpaceID: spcC, Categories: map[string]proto.DiskFigure{proto.DiskRepositories: fig(30)}}, // reported repositories from nod_2
	}, nil))
	if err != nil || res.Unattributed != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	if us, _ := f.svc.ForSpace(f.ctx, spcA, true); len(us) != 0 {
		t.Errorf("space A attributed through another node: %+v", us)
	}
	if f.mustFor(spcB).Total != 20 || f.mustFor(spcC).Total != 30 {
		t.Error("spaces known on the node were not attributed")
	}
	if nu, _ := f.svc.ForNode(f.ctx, "nod_2"); len(nu.Categories) != 1 || nu.Categories[0].Name != proto.DiskUnattributed || nu.Categories[0].Bytes != 10 {
		t.Errorf("node: %+v", nu)
	}
}

// A space with a run and a repository report on nod_1 is not known on nod_2: bytes nod_2 reports for it are unattributed.
func TestSpaceRunAndReportsOnOtherNodeUnattributed(t *testing.T) {
	f := newFx(t)
	f.exec("INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, desired, observed, launch_json, created_at, created_by, updated_at, observed_at) VALUES ('run_a', '"+spcA+"', 'nod_1', 1, 'worker', 'implementor', 'claude-code', 'ins_a', 'running', 'running', '{}', 0, 't', 0, 0)",
		"INSERT INTO space_repository_reports (space_id, node_id) VALUES ('"+spcA+"', 'nod_1')")
	res, err := f.svc.Report(f.ctx, "nod_2", f.report("s1", 0, []proto.DiskSpace{
		{SpaceID: spcA, Categories: map[string]proto.DiskFigure{proto.DiskWork: fig(10), proto.DiskRepositories: fig(20)}}}, nil))
	if err != nil || !res.Stored || res.Unattributed != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	if us, _ := f.svc.ForSpace(f.ctx, spcA, true); len(us) != 0 {
		t.Errorf("space A attributed to nod_2 through its figures on nod_1: %+v", us)
	}
	if nu, err := f.svc.ForNode(f.ctx, "nod_2"); err != nil || len(nu.Categories) != 1 || nu.Categories[0].Name != proto.DiskUnattributed || nu.Categories[0].Bytes != 30 {
		t.Errorf("node nod_2: %+v %v", nu, err)
	}
}

// A space that is moving to nod_2 (desired_node_id) is known there: bytes nod_2 reports for it are attributed to it.
func TestSpaceMovingToReportingNodeAttributed(t *testing.T) {
	f := newFx(t)
	f.exec("UPDATE spaces SET desired_node_id = 'nod_2' WHERE id = '" + spcA + "'")
	res, err := f.svc.Report(f.ctx, "nod_2", f.report("s1", 0, []proto.DiskSpace{
		{SpaceID: spcA, Categories: map[string]proto.DiskFigure{proto.DiskWork: fig(10)}}}, nil))
	if err != nil || !res.Stored || res.Unattributed != 0 {
		t.Fatalf("%+v %v", res, err)
	}
	if u := f.mustFor(spcA); u.NodeID != "nod_2" || u.Total != 10 {
		t.Errorf("space A moving to nod_2: node %s total %d, want the bytes attributed to it", u.NodeID, u.Total)
	}
}

// One bad entry or category does not refuse the report: it is dropped and counted, and the rest is stored.
func TestBadEntryDroppedRestStored(t *testing.T) {
	f := newFx(t)
	res, err := f.svc.Report(f.ctx, "nod_1", f.report("s1", 0, []proto.DiskSpace{
		{SpaceID: spcA, Categories: map[string]proto.DiskFigure{proto.DiskWork: fig(10), "Bad Name": fig(1), proto.DiskRuns: {Bytes: -5}}},
		{Workdir: "../escape", Categories: map[string]proto.DiskFigure{proto.DiskWork: fig(99)}},
		{SpaceID: "spc_x", Categories: map[string]proto.DiskFigure{proto.DiskWork: fig(98)}},
		{Categories: map[string]proto.DiskFigure{proto.DiskWork: fig(97)}},
		{SpaceID: spcB, Categories: map[string]proto.DiskFigure{proto.DiskMemory: fig(20)}},
	}, map[string]proto.DiskFigure{proto.DiskJournal: fig(7), proto.DiskTmp: {Files: -1}}))
	if err != nil || !res.Stored || res.Dropped != 3+2+1 || res.Unattributed != 0 {
		t.Fatalf("%+v %v", res, err)
	}
	if got := total(f.mustFor(spcA)); len(got) != 1 || got[proto.DiskWork] != 10 {
		t.Errorf("space A: %v", got)
	}
	if f.mustFor(spcB).Total != 20 {
		t.Error("space B lost")
	}
	if nu, _ := f.svc.ForNode(f.ctx, "nod_1"); len(nu.Categories) != 1 || nu.Categories[0].Bytes != 7 || nu.Scan.Dropped != 6 {
		t.Errorf("node: %+v", nu)
	}
}

// The day's total is the latest report's: a space that a later report of the same day no longer carries keeps no daily row.
func TestDailyTotalDroppedWhenSpaceLeavesSameDay(t *testing.T) {
	f := newFx(t)
	both := []proto.DiskSpace{{SpaceID: spcA, Categories: map[string]proto.DiskFigure{proto.DiskWork: fig(10)}}, {SpaceID: spcB, Categories: map[string]proto.DiskFigure{proto.DiskWork: fig(20)}}}
	if _, err := f.svc.Report(f.ctx, "nod_1", f.report("a", 0, both, nil)); err != nil {
		t.Fatal(err)
	}
	f.clk.Advance(time.Hour)
	if _, err := f.svc.Report(f.ctx, "nod_1", f.report("b", 0, both[:1], nil)); err != nil {
		t.Fatal(err)
	}
	if h, _ := f.svc.History(f.ctx, spcB, 30); len(h) != 0 {
		t.Errorf("space B kept an earlier total of the day: %+v", h)
	}
	if h, _ := f.svc.History(f.ctx, spcA, 30); len(h) != 1 || h[0].Bytes != 10 {
		t.Errorf("space A: %+v", h)
	}
}
