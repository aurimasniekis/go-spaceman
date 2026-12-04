package proto

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func goodDiskReport(now time.Time) DiskUsageReport {
	return DiskUsageReport{ScanID: "scan_1", StartedAt: now.Add(-time.Minute), FinishedAt: now, Complete: true, IntervalNS: int64(time.Hour),
		Entries: 10, FS: DiskFS{TotalBytes: 100, FreeBytes: 40},
		Spaces: []DiskSpace{{SpaceID: "spc_" + strings.Repeat("a", 26), Workdir: "alpha-12345678",
			Categories: map[string]DiskFigure{DiskWorktrees: {Bytes: 5, Files: 2, Complete: true}}}},
		Node: map[string]DiskFigure{DiskJournal: {Bytes: 1, Files: 1, Complete: true}}}
}

func TestDiskUsageReportRoundTripAndMinor(t *testing.T) {
	now := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	if MinorDiskUsage != 20 || MaxMinor < MinorDiskUsage || TypeDiskUsage != "disk.usage" {
		t.Fatalf("minor %d, max %d, type %q", MinorDiskUsage, MaxMinor, TypeDiskUsage)
	}
	in := goodDiskReport(now)
	if err := in.Validate(); err != nil {
		t.Fatal(err)
	}
	var out DiskUsageReport
	roundTrip(t, TypeDiskUsage, now, in, &out)
	if err := out.Validate(); err != nil || out.ScanID != in.ScanID || !out.FinishedAt.Equal(in.FinishedAt) || out.FS != in.FS ||
		out.Spaces[0].Categories[DiskWorktrees] != in.Spaces[0].Categories[DiskWorktrees] || out.Node[DiskJournal] != in.Node[DiskJournal] {
		t.Fatalf("round trip: %+v %v", out, err)
	}
}

func TestDiskUsageReportValidate(t *testing.T) {
	now := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	big := DiskMaxValue + 1
	manySpaces := make([]DiskSpace, DiskMaxSpaces+1)
	for i := range manySpaces {
		manySpaces[i] = DiskSpace{Workdir: "w", Categories: map[string]DiskFigure{}}
	}
	cases := map[string]func(*DiskUsageReport){
		"scan id":          func(r *DiskUsageReport) { r.ScanID = "" },
		"scan id chars":    func(r *DiskUsageReport) { r.ScanID = "a b" },
		"times ordered":    func(r *DiskUsageReport) { r.FinishedAt = r.StartedAt.Add(-time.Second) },
		"zero time":        func(r *DiskUsageReport) { r.StartedAt = time.Time{} },
		"huge fs":          func(r *DiskUsageReport) { r.FS.TotalBytes = big },
		"negative entries": func(r *DiskUsageReport) { r.Entries = -1 },
		"interval":         func(r *DiskUsageReport) { r.IntervalNS = int64(DiskMaxInterval) + 1 },
		"too many spaces":  func(r *DiskUsageReport) { r.Spaces = manySpaces },
	}
	for name, mut := range cases {
		r := goodDiskReport(now)
		mut(&r)
		if r.Validate() == nil {
			t.Errorf("%s: invalid report accepted", name)
		}
	}
	// Bounds are inclusive, an unknown but well-formed category and a workdir-only entry are valid, and 0 interval means off.
	r := goodDiskReport(now)
	r.Node[DiskJournal] = DiskFigure{Bytes: DiskMaxValue, Files: DiskMaxValue}
	r.Node["future_category"] = DiskFigure{}
	r.Spaces[0].SpaceID = ""
	r.IntervalNS = 0
	r.FinishedAt = r.StartedAt
	if err := r.Validate(); err != nil {
		t.Errorf("valid edge report refused: %v", err)
	}
	if !IsDiskSpaceCategory(DiskRuns) || IsDiskSpaceCategory(DiskJournal) || !IsDiskNodeCategory(DiskJournal) || IsDiskNodeCategory(DiskWork) {
		t.Error("category allowlists")
	}
}

// A bad entry or category is dropped and counted; the rest of the report survives and the report stays valid.
func TestDiskUsageReportSanitize(t *testing.T) {
	now := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	many := map[string]DiskFigure{}
	for i := 0; i <= DiskMaxCategories; i++ {
		many[fmt.Sprintf("c%d", i)] = DiskFigure{}
	}
	r := goodDiskReport(now)
	good := r.Spaces[0]
	r.Spaces = append(r.Spaces,
		DiskSpace{SpaceID: "spc_x", Categories: map[string]DiskFigure{DiskWork: {Bytes: 1}}},
		DiskSpace{Workdir: "../x", Categories: map[string]DiskFigure{DiskWork: {Bytes: 1}}},
		DiskSpace{Categories: map[string]DiskFigure{DiskWork: {Bytes: 1}}},
		DiskSpace{Workdir: "many", Categories: many},
		DiskSpace{Workdir: "cats", Categories: map[string]DiskFigure{"Bad Name": {}, "neg": {Bytes: -1}, "huge": {Files: DiskMaxValue + 1}, DiskWork: {Bytes: 2}}})
	r.Node["Bad Name"] = DiskFigure{}
	r.Node["huge"] = DiskFigure{Bytes: DiskMaxValue + 1}
	r.Node["future_category"] = DiskFigure{}
	if err := r.Validate(); err != nil {
		t.Fatalf("a report with bad entries must stay valid: %v", err)
	}
	out, dropped := r.Sanitize()
	// 3 bad entries, then 65 categories of "many" counted (kept entry has none), 3 bad categories, 2 bad node categories.
	if dropped != 3+(DiskMaxCategories+1)+3+2 {
		t.Errorf("dropped %d", dropped)
	}
	if len(out.Spaces) != 3 || out.Spaces[0].SpaceID != good.SpaceID || len(out.Spaces[1].Categories) != 0 || len(out.Spaces[2].Categories) != 1 {
		t.Errorf("spaces %+v", out.Spaces)
	}
	if _, ok := out.Node["future_category"]; !ok || len(out.Node) != 2 {
		t.Errorf("node %+v", out.Node)
	}
	if len(r.Spaces) != 6 || len(r.Node) != 4 {
		t.Error("Sanitize changed its receiver")
	}
}
