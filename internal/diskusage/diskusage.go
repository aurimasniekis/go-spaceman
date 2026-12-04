// Package diskusage stores the node agents' disk usage reports and serves them (ADR-0121). A node reports the size of
// its data directory by space and category after each scan; the report replaces the node's previous figures. Central
// keeps the latest scan per node and one daily total per node and space for the trend line.
package diskusage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// DailyDays is how long the daily totals are kept (ADR-0121 §9 Q3).
const DailyDays = 90

// StaleFactor: a scan older than StaleFactor times the node's interval is stale.
const StaleFactor = 3

const day = 24 * time.Hour

// Options configure the service.
type Options struct {
	Clock clock.Clock
	Log   *slog.Logger
}

// Service stores and reads disk usage.
type Service struct {
	s *store.Store
	o Options
}

// New returns the service.
func New(s *store.Store, o Options) *Service {
	if o.Clock == nil {
		o.Clock = clock.System{}
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	return &Service{s: s, o: o}
}

// Result is the outcome of Report.
type Result struct {
	// Stored is false when the report was ignored because central holds a scan that finished at or after it.
	Stored bool
	// Dropped counts the entries central dropped: categories it did not know (or that were not allowed at their level), and
	// invalid entries (a bad workdir, space ID or figure). The rest of the report is stored.
	Dropped int
	// Unattributed counts the space entries central could not attribute to a space.
	Unattributed int
}

type key struct{ space, category string }

type figure struct {
	bytes, files int64
	complete     bool
}

// add merges f into g, saturating at proto.DiskMaxValue; the merged figure is complete only if both are.
func (g *figure) add(f figure) {
	g.bytes, g.files = satAdd(g.bytes, f.bytes), satAdd(g.files, f.files)
	g.complete = g.complete && f.complete
}

func satAdd(a, b int64) int64 {
	if a >= proto.DiskMaxValue-b { // both are at most DiskMaxValue, so DiskMaxValue-b cannot overflow
		return proto.DiskMaxValue
	}
	return a + b
}

// Report stores a node's report (ADR-0121 §5): one write transaction replaces the node's figures, unless central holds
// a scan that finished at or after this one. Invalid entries and categories outside the allowlist are dropped and
// counted; a space entry whose ID is not a space known on the reporting node and whose workdir central cannot resolve
// goes to the node's "unattributed" category.
func (svc *Service) Report(ctx context.Context, nodeID string, rep proto.DiskUsageReport) (Result, error) {
	var res Result
	if err := rep.Validate(); err != nil {
		return res, fmt.Errorf("diskusage: %w", err)
	}
	rep, sanitized := rep.Sanitize()
	now := svc.o.Clock.Now().UTC()
	// A node whose clock is ahead must not pin a future time that makes every later report look old.
	finished, started := rep.FinishedAt.UTC(), rep.StartedAt.UTC()
	if finished.After(now) {
		finished = now
	}
	if started.After(finished) {
		started = finished
	}
	err := svc.s.W().TxNamed(ctx, "diskusage.report", func(tx *store.Tx) error {
		res = Result{}
		res.Dropped = sanitized
		prev, err := tx.Q.GetDiskUsageScan(ctx, nodeID)
		if err == nil && finished.UnixMicro() <= prev.FinishedAt {
			return nil
		} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		figs := map[key]*figure{}
		put := func(space, cat string, f proto.DiskFigure) {
			k := key{space, cat}
			nf := figure{f.Bytes, f.Files, f.Complete}
			if g, ok := figs[k]; ok {
				g.add(nf)
			} else {
				figs[k] = &nf
			}
		}
		for _, sp := range rep.Spaces {
			id, err := svc.resolve(ctx, tx, nodeID, sp)
			if err != nil {
				return err
			}
			for cat, f := range sp.Categories {
				switch {
				case !proto.IsDiskSpaceCategory(cat):
					res.Dropped++
				case id == "":
					put("", proto.DiskUnattributed, f)
				default:
					put(id, cat, f)
				}
			}
			if id == "" {
				res.Unattributed++
			}
		}
		for cat, f := range rep.Node {
			if !proto.IsDiskNodeCategory(cat) {
				res.Dropped++
				continue
			}
			put("", cat, f)
		}
		if err := tx.Q.DeleteDiskUsageForNode(ctx, nodeID); err != nil {
			return err
		}
		keys := make([]key, 0, len(figs))
		for k := range figs {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			if keys[i].space != keys[j].space {
				return keys[i].space < keys[j].space
			}
			return keys[i].category < keys[j].category
		})
		totals := map[string]int64{}
		for _, k := range keys {
			f := figs[k]
			if err := tx.Q.InsertDiskUsage(ctx, db.InsertDiskUsageParams{NodeID: nodeID, SpaceID: k.space, Category: k.category,
				Bytes: f.bytes, Files: f.files, Complete: b2i(f.complete)}); err != nil {
				return err
			}
			if k.space != "" {
				totals[k.space] = satAdd(totals[k.space], f.bytes)
			}
		}
		if err := tx.Q.UpsertDiskUsageScan(ctx, db.UpsertDiskUsageScanParams{NodeID: nodeID, ScanID: rep.ScanID, StartedAt: started.UnixMicro(),
			FinishedAt: finished.UnixMicro(), ReportedAt: now.UnixMicro(), Complete: b2i(rep.Complete), IntervalUs: rep.IntervalNS / 1000,
			FsTotal: rep.FS.TotalBytes, FsFree: rep.FS.FreeBytes, Entries: rep.Entries, SkippedMounts: rep.SkippedMounts, Dropped: int64(res.Dropped)}); err != nil {
			return err
		}
		today := now.Truncate(day).UnixMicro()
		// The day's total is the latest report's: a space missing from it keeps no earlier total of the day.
		if err := tx.Q.DeleteDiskUsageDailyForNodeDay(ctx, db.DeleteDiskUsageDailyForNodeDayParams{NodeID: nodeID, Day: today}); err != nil {
			return err
		}
		for space, total := range totals {
			if err := tx.Q.UpsertDiskUsageDaily(ctx, db.UpsertDiskUsageDailyParams{NodeID: nodeID, SpaceID: space, Day: today, Bytes: total}); err != nil {
				return err
			}
		}
		res.Stored = true
		return nil
	})
	if err != nil {
		return Result{}, err
	}
	if res.Dropped > 0 {
		svc.o.Log.Warn("disk usage report dropped invalid entries", slog.String("node.id", nodeID), slog.Int("dropped", res.Dropped))
	}
	return res, nil
}

// OnReport is the hub's disk.usage hook: it stores the report and logs a failure (the next scan replaces a lost report).
func (svc *Service) OnReport(ctx context.Context, nodeID string, rep proto.DiskUsageReport) {
	if _, err := svc.Report(ctx, nodeID, rep); err != nil {
		svc.o.Log.Warn("disk usage report not stored", slog.String("node.id", nodeID), slog.Any("error", err))
	}
}

// resolve returns the space an entry belongs to, or "" when central knows none: the reported ID if the space is known on
// the reporting node (placed there, moving there, with a run there or with repositories it reported), else the space
// with the reported workdir on this node.
func (svc *Service) resolve(ctx context.Context, tx *store.Tx, nodeID string, sp proto.DiskSpace) (string, error) {
	if sp.SpaceID != "" {
		n, err := tx.Q.DiskUsageSpaceOnNode(ctx, db.DiskUsageSpaceOnNodeParams{SpaceID: sp.SpaceID, NodeID: nodeID})
		if err != nil {
			return "", err
		}
		if n > 0 {
			return sp.SpaceID, nil
		}
	}
	if sp.Workdir == "" {
		return "", nil
	}
	id, err := tx.Q.ResolveDiskUsageWorkdir(ctx, db.ResolveDiskUsageWorkdirParams{NodeID: nodeID, Workdir: sp.Workdir})
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

func b2i(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// Category is one category's figure.
type Category struct {
	Name     string
	Bytes    int64
	Files    int64
	Complete bool
}

// Scan is a node's scan header.
type Scan struct {
	NodeID        string
	ScanID        string
	StartedAt     time.Time
	FinishedAt    time.Time
	ReportedAt    time.Time
	Complete      bool
	Interval      time.Duration // 0: the measurement is off on the node
	FSTotal       int64
	FSFree        int64
	Entries       int64
	SkippedMounts int64
	Dropped       int64
	// Stale: the scan finished more than StaleFactor intervals ago (never set when the measurement is off).
	Stale bool
}

// SpaceUsage is one space's figures on one node.
type SpaceUsage struct {
	SpaceID    string
	NodeID     string
	Categories []Category
	Total      int64
	// Complete is false when the scan or any of the space's categories is incomplete.
	Complete bool
	Scan     Scan
}

// NodeUsage is a node's scan with its node-level categories and the per-space totals.
type NodeUsage struct {
	Scan       Scan
	Categories []Category
	Spaces     []SpaceTotal
}

// SpaceTotal is a space's total on a node, with the space's name as a label.
type SpaceTotal struct {
	SpaceID  string
	Name     string
	Total    int64
	Complete bool
}

// DailyTotal is one space's total on one node on one UTC day.
type DailyTotal struct {
	NodeID string
	Day    time.Time
	Bytes  int64
}

func (svc *Service) scan(r db.DiskUsageScan) Scan {
	sc := Scan{NodeID: r.NodeID, ScanID: r.ScanID, StartedAt: time.UnixMicro(r.StartedAt).UTC(), FinishedAt: time.UnixMicro(r.FinishedAt).UTC(),
		ReportedAt: time.UnixMicro(r.ReportedAt).UTC(), Complete: r.Complete != 0, Interval: time.Duration(r.IntervalUs) * time.Microsecond,
		FSTotal: r.FsTotal, FSFree: r.FsFree, Entries: r.Entries, SkippedMounts: r.SkippedMounts, Dropped: r.Dropped}
	sc.Stale = sc.Interval > 0 && svc.o.Clock.Now().Sub(sc.FinishedAt) > StaleFactor*sc.Interval
	return sc
}

// groupSpaces builds one SpaceUsage per (space, node) from rows ordered by space, node and category.
func (svc *Service) groupSpaces(rows []db.DiskUsage, scans map[string]Scan) []SpaceUsage {
	var out []SpaceUsage
	for _, r := range rows {
		if n := len(out); n == 0 || out[n-1].SpaceID != r.SpaceID || out[n-1].NodeID != r.NodeID {
			sc := scans[r.NodeID]
			out = append(out, SpaceUsage{SpaceID: r.SpaceID, NodeID: r.NodeID, Complete: sc.Complete, Scan: sc})
		}
		u := &out[len(out)-1]
		u.Categories = append(u.Categories, Category{r.Category, r.Bytes, r.Files, r.Complete != 0})
		u.Total = satAdd(u.Total, r.Bytes)
		u.Complete = u.Complete && r.Complete != 0
	}
	sortCategories(out, proto.DiskSpaceCategories)
	return out
}

func sortCategories(us []SpaceUsage, order []string) {
	rank := map[string]int{}
	for i, c := range order {
		rank[c] = i
	}
	for _, u := range us {
		c := u.Categories
		sort.SliceStable(c, func(i, j int) bool { return rank[c[i].Name] < rank[c[j].Name] })
	}
}

func (svc *Service) scanMap(ctx context.Context, nodeID string) (map[string]Scan, []Scan, error) {
	rows, err := svc.s.R().ListDiskUsageScans(ctx, nodeID)
	if err != nil {
		return nil, nil, err
	}
	m, list := map[string]Scan{}, make([]Scan, 0, len(rows))
	for _, r := range rows {
		sc := svc.scan(r)
		m[r.NodeID] = sc
		list = append(list, sc)
	}
	return m, list, nil
}

// ForSpace returns the space's figures on every node that reported it (the nodes' latest scans), ordered by node. Without
// nodeLevel (node:read) the scans carry no node-level fields.
func (svc *Service) ForSpace(ctx context.Context, spaceID string, nodeLevel bool) ([]SpaceUsage, error) {
	rows, err := svc.s.R().ListDiskUsageSpaceRows(ctx, db.ListDiskUsageSpaceRowsParams{NodeID: "", SpaceID: spaceID})
	if err != nil {
		return nil, err
	}
	scans, _, err := svc.scanMap(ctx, "")
	if err != nil {
		return nil, err
	}
	return stripNodeLevel(svc.groupSpaces(rows, scans), nodeLevel), nil
}

// stripNodeLevel clears the scan fields that describe the node rather than the space (the file system, the entry count,
// the skipped mounts and the dropped count) unless the caller may read node-level figures.
func stripNodeLevel(us []SpaceUsage, nodeLevel bool) []SpaceUsage {
	if nodeLevel {
		return us
	}
	for i := range us {
		us[i].Scan.FSTotal, us[i].Scan.FSFree, us[i].Scan.Entries, us[i].Scan.SkippedMounts, us[i].Scan.Dropped = 0, 0, 0, 0, 0
	}
	return us
}

// ErrNoScan means the node has not reported disk usage.
var ErrNoScan = errors.New("diskusage: the node has not reported disk usage")

// ForNode returns a node's scan header, its node-level categories and the per-space totals. ErrNoScan when the node
// never reported.
func (svc *Service) ForNode(ctx context.Context, nodeID string) (NodeUsage, error) {
	r := svc.s.R()
	sr, err := r.GetDiskUsageScan(ctx, nodeID)
	if errors.Is(err, sql.ErrNoRows) {
		return NodeUsage{}, ErrNoScan
	} else if err != nil {
		return NodeUsage{}, err
	}
	out := NodeUsage{Scan: svc.scan(sr), Categories: []Category{}, Spaces: []SpaceTotal{}}
	nodeRows, err := r.ListDiskUsageNodeRows(ctx, nodeID)
	if err != nil {
		return NodeUsage{}, err
	}
	for _, nr := range nodeRows {
		out.Categories = append(out.Categories, Category{nr.Category, nr.Bytes, nr.Files, nr.Complete != 0})
	}
	rank := map[string]int{}
	for i, c := range proto.DiskNodeCategories {
		rank[c] = i
	}
	sort.SliceStable(out.Categories, func(i, j int) bool { return rank[out.Categories[i].Name] < rank[out.Categories[j].Name] })
	spaceRows, err := r.ListDiskUsageSpaceRows(ctx, db.ListDiskUsageSpaceRowsParams{NodeID: nodeID, SpaceID: ""})
	if err != nil {
		return NodeUsage{}, err
	}
	names, err := r.ListDiskUsageSpaceNames(ctx)
	if err != nil {
		return NodeUsage{}, err
	}
	label := map[string]string{}
	for _, n := range names {
		label[n.ID] = n.Name
	}
	for _, u := range svc.groupSpaces(spaceRows, map[string]Scan{nodeID: out.Scan}) {
		out.Spaces = append(out.Spaces, SpaceTotal{SpaceID: u.SpaceID, Name: label[u.SpaceID], Total: u.Total, Complete: u.Complete})
	}
	sort.SliceStable(out.Spaces, func(i, j int) bool { return out.Spaces[i].Total > out.Spaces[j].Total })
	return out, nil
}

// Scope says what a caller may see and asks for. Callers (the API) fill the permission fields from the authorization
// engine; the service only applies them.
type Scope struct {
	// AllSpaces lets the caller see every space; otherwise only the spaces in Spaces.
	AllSpaces bool
	Spaces    map[string]bool
	// NodeLevel adds the node-level figures and scan headers (node:read).
	NodeLevel bool
	// NodeID and SpaceID narrow the listing (empty: no filter).
	NodeID, SpaceID string
}

// Listing is the result of List.
type Listing struct {
	// Spaces has one entry per (space, node), ordered by space then node.
	Spaces []SpaceUsage
	// Nodes is set only with Scope.NodeLevel: one entry per node that reported (the node's totals per space are left out).
	Nodes []NodeUsage
}

// List returns the figures the scope allows.
func (svc *Service) List(ctx context.Context, sc Scope) (Listing, error) {
	r := svc.s.R()
	rows, err := r.ListDiskUsageSpaceRows(ctx, db.ListDiskUsageSpaceRowsParams{NodeID: sc.NodeID, SpaceID: sc.SpaceID})
	if err != nil {
		return Listing{}, err
	}
	scans, scanList, err := svc.scanMap(ctx, sc.NodeID)
	if err != nil {
		return Listing{}, err
	}
	allowed := rows[:0:0]
	for _, row := range rows {
		if sc.AllSpaces || sc.Spaces[row.SpaceID] {
			allowed = append(allowed, row)
		}
	}
	out := Listing{Spaces: stripNodeLevel(svc.groupSpaces(allowed, scans), sc.NodeLevel)}
	if out.Spaces == nil {
		out.Spaces = []SpaceUsage{}
	}
	if sc.NodeLevel {
		nodeRows, err := r.ListDiskUsageNodeRows(ctx, sc.NodeID)
		if err != nil {
			return Listing{}, err
		}
		out.Nodes = make([]NodeUsage, 0, len(scanList))
		idx := map[string]int{}
		for _, s := range scanList {
			idx[s.NodeID] = len(out.Nodes)
			out.Nodes = append(out.Nodes, NodeUsage{Scan: s, Categories: []Category{}})
		}
		for _, nr := range nodeRows {
			if i, ok := idx[nr.NodeID]; ok {
				out.Nodes[i].Categories = append(out.Nodes[i].Categories, Category{nr.Category, nr.Bytes, nr.Files, nr.Complete != 0})
			}
		}
	}
	return out, nil
}

// History returns the space's daily totals of the last days days (at most DailyDays), oldest first.
func (svc *Service) History(ctx context.Context, spaceID string, days int) ([]DailyTotal, error) {
	if days <= 0 || days > DailyDays {
		days = DailyDays
	}
	since := svc.o.Clock.Now().UTC().Truncate(day).Add(-time.Duration(days-1) * day)
	rows, err := svc.s.R().ListDiskUsageDaily(ctx, db.ListDiskUsageDailyParams{SpaceID: spaceID, Day: since.UnixMicro()})
	if err != nil {
		return nil, err
	}
	out := make([]DailyTotal, 0, len(rows))
	for _, r := range rows {
		out = append(out, DailyTotal{NodeID: r.NodeID, Day: time.UnixMicro(r.Day).UTC(), Bytes: r.Bytes})
	}
	return out, nil
}
