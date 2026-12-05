package api

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/aurimasniekis/go-spaceman/internal/authz"
	"github.com/aurimasniekis/go-spaceman/internal/diskusage"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
)

// DiskUsageRules are the authorization rules of the disk usage operations (ADR-0121, operator decision 5): a space's
// figures need space:read there, node-level figures need node:read. The cross-space list needs only a session and
// returns the spaces with space:read; its node-level part is added only with a node:read grant in "*".
var DiskUsageRules = map[string]Rule{
	"get-space-disk-usage":         InSpace(authz.SpaceRead),
	"get-space-disk-usage-history": InSpace(authz.SpaceRead),
	"list-disk-usage":              FilteredRead(),
	"get-node-disk-usage":          Global(authz.NodeRead),
}

// DiskCategory is one category's figure.
type DiskCategory struct {
	Name     string `json:"name" doc:"Category: repositories, worktrees, work, sessions, harness, attachments, memory or runs for a space; harness_versions, journal, retained, relocations, tmp, unattributed or other for a node"`
	Bytes    int64  `json:"bytes" doc:"Disk blocks in use (not the apparent size)"`
	Files    int64  `json:"files"`
	Complete bool   `json:"complete" doc:"False when the scan stopped or could not read part of the category: the figure is a lower bound"`
}

// DiskNodeLevel is the part of a scan that describes the node's file system; only readers with node:read get it.
type DiskNodeLevel struct {
	FSTotalBytes  int64 `json:"fs_total_bytes"`
	FSFreeBytes   int64 `json:"fs_free_bytes"`
	Entries       int64 `json:"entries" doc:"Directory entries the scan visited"`
	SkippedMounts int64 `json:"skipped_mounts"`
	Dropped       int64 `json:"dropped" doc:"Entries of the report that central dropped as invalid or unknown"`
}

// DiskScan is a node's latest scan.
type DiskScan struct {
	NodeID          string         `json:"node_id"`
	ScanID          string         `json:"scan_id"`
	StartedAt       time.Time      `json:"started_at"`
	FinishedAt      time.Time      `json:"finished_at" doc:"When the figures were measured"`
	ReportedAt      time.Time      `json:"reported_at"`
	Complete        bool           `json:"complete"`
	IntervalSeconds int64          `json:"interval_seconds" doc:"The node's scan interval; 0 means the measurement is off on this node"`
	Off             bool           `json:"off" doc:"The measurement is switched off on the node (interval 0)"`
	Stale           bool           `json:"stale" doc:"The scan finished more than three intervals ago, or the node is disconnected"`
	NodeLevel       *DiskNodeLevel `json:"node_level,omitempty" doc:"Present only with node:read"`
}

// SpaceDiskUsage is one space's figures on one node.
type SpaceDiskUsage struct {
	SpaceID    string         `json:"space_id"`
	NodeID     string         `json:"node_id"`
	TotalBytes int64          `json:"total_bytes"`
	Complete   bool           `json:"complete" doc:"False when the scan or any of the space's categories is incomplete"`
	Categories []DiskCategory `json:"categories"`
	Scan       DiskScan       `json:"scan"`
}

// NodeDiskUsage is a node's scan with its node-level categories.
type NodeDiskUsage struct {
	NodeID     string           `json:"node_id"`
	Reported   bool             `json:"reported" doc:"False when the node has not reported disk usage yet (no measurement, or an agent too old to report)"`
	Scan       *DiskScan        `json:"scan,omitempty"`
	Categories []DiskCategory   `json:"categories"`
	Spaces     []DiskSpaceTotal `json:"spaces,omitempty" doc:"Per-space totals with the space's name as a label"`
}

// DiskSpaceTotal is a space's total on a node.
type DiskSpaceTotal struct {
	SpaceID    string `json:"space_id"`
	Name       string `json:"name" doc:"Empty for a deleted space (its figures remain until the next scan) and for the 'other spaces' entry"`
	TotalBytes int64  `json:"total_bytes"`
	Complete   bool   `json:"complete"`
	Other      bool   `json:"other,omitempty" doc:"The entry folds the spaces the caller cannot read into one total, with no ID and no name"`
}

// DiskUsageList is the spaces' figures the caller may read, and the nodes' figures with node:read.
type DiskUsageList struct {
	Items []SpaceDiskUsage `json:"items" doc:"One entry per (space, node), spaces with space:read only"`
	Nodes []NodeDiskUsage  `json:"nodes,omitempty" doc:"Present only with node:read: one entry per node that reported"`
}

// SpaceDiskUsageList is a space's figures on every node that reported it.
type SpaceDiskUsageList struct {
	Items []SpaceDiskUsage `json:"items"`
}

// DiskUsageDay is one UTC day's total of a space on a node.
type DiskUsageDay struct {
	NodeID     string    `json:"node_id"`
	Day        time.Time `json:"day" doc:"Start of the UTC day"`
	TotalBytes int64     `json:"total_bytes"`
}

// DiskUsageHistory is a space's daily totals.
type DiskUsageHistory struct {
	Items []DiskUsageDay `json:"items" doc:"Oldest first"`
}

func diskCategories(cs []diskusage.Category) []DiskCategory {
	out := make([]DiskCategory, 0, len(cs))
	for _, c := range cs {
		out = append(out, DiskCategory{Name: c.Name, Bytes: c.Bytes, Files: c.Files, Complete: c.Complete})
	}
	return out
}

func diskScan(sc diskusage.Scan, nodeLevel, connected bool) DiskScan {
	out := DiskScan{NodeID: sc.NodeID, ScanID: sc.ScanID, StartedAt: sc.StartedAt, FinishedAt: sc.FinishedAt, ReportedAt: sc.ReportedAt,
		Complete: sc.Complete, IntervalSeconds: int64(sc.Interval / time.Second), Off: sc.Interval == 0, Stale: sc.Stale || (!connected && sc.Interval > 0)}
	if nodeLevel {
		out.NodeLevel = &DiskNodeLevel{FSTotalBytes: sc.FSTotal, FSFreeBytes: sc.FSFree, Entries: sc.Entries, SkippedMounts: sc.SkippedMounts, Dropped: sc.Dropped}
	}
	return out
}

// RegisterDiskUsage registers the disk usage operations (ADR-0121).
func RegisterDiskUsage(svc *diskusage.Service, f *fleet.Service) func(api huma.API, d *Deps) {
	return func(api huma.API, d *Deps) {
		tags := []string{"usage"}
		connected := func(nodeID string) bool {
			return f != nil && f.Hub() != nil && f.Hub().Connected(nodeID)
		}
		// nodeLevel is whether the caller may read node-level figures: node:read in "*".
		nodeLevel := func(ctx context.Context) bool {
			p := PrincipalFrom(ctx)
			return d.Authz != nil && p != nil && d.Authz.AllowedAll(p.Subjects(), authz.Global, authz.NodeRead)
		}
		spaces := func(ctx context.Context, us []diskusage.SpaceUsage, node bool) []SpaceDiskUsage {
			out := make([]SpaceDiskUsage, 0, len(us))
			for _, u := range us {
				out = append(out, SpaceDiskUsage{SpaceID: u.SpaceID, NodeID: u.NodeID, TotalBytes: u.Total, Complete: u.Complete,
					Categories: diskCategories(u.Categories), Scan: diskScan(u.Scan, node, connected(u.NodeID))})
			}
			return out
		}
		huma.Register(api, huma.Operation{OperationID: "get-space-disk-usage", Method: http.MethodGet, Path: "/spaces/{space_id}/disk-usage",
			Summary: "A space's disk usage on each node that reported it",
			Description: "Figures from each node's latest periodic scan (not live): bytes of disk blocks per category, when they were measured, " +
				"whether the measurement is complete and whether it is stale. The file system and scan counters of the node are included only with node:read.",
			Tags: tags},
			func(ctx context.Context, in *SpacePath) (*struct{ Body *SpaceDiskUsageList }, error) {
				node := nodeLevel(ctx)
				us, err := svc.ForSpace(ctx, in.SpaceID, node)
				if err != nil {
					return nil, d.fail(ctx, "diskusage.space", err)
				}
				return &struct{ Body *SpaceDiskUsageList }{Body: &SpaceDiskUsageList{Items: spaces(ctx, us, node)}}, nil
			})
		huma.Register(api, huma.Operation{OperationID: "get-space-disk-usage-history", Method: http.MethodGet, Path: "/spaces/{space_id}/disk-usage/history",
			Summary:     "A space's daily disk usage totals per node",
			Description: "One total per node and UTC day, kept 90 days.", Tags: tags},
			func(ctx context.Context, in *struct {
				SpacePath
				Days int `query:"days" minimum:"1" maximum:"90" default:"30" doc:"How many days back, at most 90"`
			}) (*struct{ Body *DiskUsageHistory }, error) {
				ds, err := svc.History(ctx, in.SpaceID, in.Days)
				if err != nil {
					return nil, d.fail(ctx, "diskusage.history", err)
				}
				out := &DiskUsageHistory{Items: make([]DiskUsageDay, 0, len(ds))}
				for _, x := range ds {
					out.Items = append(out.Items, DiskUsageDay{NodeID: x.NodeID, Day: x.Day, TotalBytes: x.Bytes})
				}
				return &struct{ Body *DiskUsageHistory }{Body: out}, nil
			})
		huma.Register(api, huma.Operation{OperationID: "list-disk-usage", Method: http.MethodGet, Path: "/disk-usage",
			Summary: "Disk usage across the spaces you can read",
			Description: "One entry per space and node for the spaces where the caller has space:read; never another space's figures. " +
				"With node:read the response also holds each node's file system and node-level categories.", Tags: tags},
			func(ctx context.Context, in *struct {
				NodeID  string `query:"node_id" maxLength:"64" doc:"Only this node"`
				SpaceID string `query:"space_id" maxLength:"64" doc:"Only this space"`
			}) (*struct{ Body *DiskUsageList }, error) {
				all, ids := d.spaceReadScope(PrincipalFrom(ctx))
				node := nodeLevel(ctx)
				sc := diskusage.Scope{AllSpaces: all, Spaces: map[string]bool{}, NodeLevel: node, NodeID: in.NodeID, SpaceID: in.SpaceID}
				for _, id := range ids {
					sc.Spaces[id] = true
				}
				l, err := svc.List(ctx, sc)
				if err != nil {
					return nil, d.fail(ctx, "diskusage.list", err)
				}
				out := &DiskUsageList{Items: spaces(ctx, l.Spaces, node)}
				if node {
					out.Nodes = make([]NodeDiskUsage, 0, len(l.Nodes))
					for _, n := range l.Nodes {
						scan := diskScan(n.Scan, true, connected(n.Scan.NodeID))
						out.Nodes = append(out.Nodes, NodeDiskUsage{NodeID: n.Scan.NodeID, Reported: true, Scan: &scan, Categories: diskCategories(n.Categories)})
					}
				}
				return &struct{ Body *DiskUsageList }{Body: out}, nil
			})
		huma.Register(api, huma.Operation{OperationID: "get-node-disk-usage", Method: http.MethodGet, Path: "/nodes/{node_id}/disk-usage",
			Summary: "A node's disk usage: file system, node-level categories and the total per space",
			Description: "From the node's latest periodic scan. A node that has not reported returns reported=false (an agent without disk " +
				"usage reporting, or no scan yet). Only the spaces the caller can read (space:read) are listed by ID and name; the bytes of " +
				"all other spaces are folded into one entry with other=true, no ID and no name, so the totals still add up. A deleted space's row has an empty name.", Tags: []string{"nodes"}},
			func(ctx context.Context, in *NodePath) (*struct{ Body *NodeDiskUsage }, error) {
				if _, err := f.GetNode(ctx, in.NodeID); err != nil {
					return nil, d.fail(ctx, "diskusage.node", err)
				}
				n, err := svc.ForNode(ctx, in.NodeID)
				if errors.Is(err, diskusage.ErrNoScan) {
					return &struct{ Body *NodeDiskUsage }{Body: &NodeDiskUsage{NodeID: in.NodeID, Categories: []DiskCategory{}, Spaces: []DiskSpaceTotal{}}}, nil
				} else if err != nil {
					return nil, d.fail(ctx, "diskusage.node", err)
				}
				scan := diskScan(n.Scan, true, connected(in.NodeID))
				out := &NodeDiskUsage{NodeID: in.NodeID, Reported: true, Scan: &scan, Categories: diskCategories(n.Categories), Spaces: make([]DiskSpaceTotal, 0, len(n.Spaces))}
				all, ids := d.spaceReadScope(PrincipalFrom(ctx))
				var other *DiskSpaceTotal
				for _, s := range n.Spaces {
					if all || slices.Contains(ids, s.SpaceID) {
						out.Spaces = append(out.Spaces, DiskSpaceTotal{SpaceID: s.SpaceID, Name: s.Name, TotalBytes: s.Total, Complete: s.Complete})
						continue
					}
					if other == nil {
						other = &DiskSpaceTotal{Other: true, Complete: true}
					}
					other.TotalBytes += s.Total
					other.Complete = other.Complete && s.Complete
				}
				if other != nil {
					out.Spaces = append(out.Spaces, *other)
				}
				return &struct{ Body *NodeDiskUsage }{Body: out}, nil
			})
	}
}
