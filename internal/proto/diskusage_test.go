package proto

import (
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
	many := map[string]DiskFigure{}
	for i := 0; i <= DiskMaxCategories; i++ {
		many["c"+strings.Repeat("x", i%5)+string(rune('a'+i%26))+string(rune('a'+i/26))] = DiskFigure{}
	}
	manySpaces := make([]DiskSpace, DiskMaxSpaces+1)
	for i := range manySpaces {
		manySpaces[i] = DiskSpace{Workdir: "w", Categories: map[string]DiskFigure{}}
	}
	cases := map[string]func(*DiskUsageReport){
		"scan id":          func(r *DiskUsageReport) { r.ScanID = "" },
		"scan id chars":    func(r *DiskUsageReport) { r.ScanID = "a b" },
		"times ordered":    func(r *DiskUsageReport) { r.FinishedAt = r.StartedAt.Add(-time.Second) },
		"zero time":        func(r *DiskUsageReport) { r.StartedAt = time.Time{} },
		"negative bytes":   func(r *DiskUsageReport) { r.Node[DiskJournal] = DiskFigure{Bytes: -1} },
		"huge bytes":       func(r *DiskUsageReport) { r.Node[DiskJournal] = DiskFigure{Bytes: big} },
		"huge files":       func(r *DiskUsageReport) { r.Node[DiskJournal] = DiskFigure{Files: big} },
		"huge fs":          func(r *DiskUsageReport) { r.FS.TotalBytes = big },
		"negative entries": func(r *DiskUsageReport) { r.Entries = -1 },
		"interval":         func(r *DiskUsageReport) { r.IntervalNS = int64(DiskMaxInterval) + 1 },
		"space id":         func(r *DiskUsageReport) { r.Spaces[0].SpaceID = "spc_x" },
		"workdir":          func(r *DiskUsageReport) { r.Spaces[0].Workdir = "../x" },
		"no identity":      func(r *DiskUsageReport) { r.Spaces[0].SpaceID, r.Spaces[0].Workdir = "", "" },
		"category name":    func(r *DiskUsageReport) { r.Node["Bad Name"] = DiskFigure{} },
		"too many cats":    func(r *DiskUsageReport) { r.Node = many },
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
