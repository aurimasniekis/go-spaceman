package proto

import (
	"errors"
	"fmt"
	"regexp"
	"time"
)

// Disk usage reports (protocol minor 20, ADR-0121). The node walks its data directory on a schedule (never inside a
// run's path), attributes what it finds to spaces and node-level categories by path only, and sends one disk.usage
// report per scan (node → central, unacknowledged). A report replaces everything central holds for the node: a lost
// report is replaced by the next scan. Central drops categories it does not know (a newer agent) and counts them.

// MinorDiskUsage is the first minor version that carries disk.usage reports.
const MinorDiskUsage = 20

// Disk usage categories of one space (ADR-0121 §2).
const (
	DiskRepositories = "repositories"
	DiskWorktrees    = "worktrees"
	DiskWork         = "work"
	DiskSessions     = "sessions"
	DiskHarness      = "harness"
	DiskAttachments  = "attachments"
	DiskMemory       = "memory"
	DiskRuns         = "runs"
)

// Node-level disk usage categories (ADR-0121 §2).
const (
	DiskHarnessVersions = "harness_versions"
	DiskJournal         = "journal"
	DiskRetained        = "retained"
	DiskRelocations     = "relocations"
	DiskTmp             = "tmp"
	DiskUnattributed    = "unattributed"
	DiskOther           = "other"
)

// DiskSpaceCategories are the categories a space entry may carry, in display order.
var DiskSpaceCategories = []string{DiskRepositories, DiskWorktrees, DiskWork, DiskSessions, DiskHarness, DiskAttachments, DiskMemory, DiskRuns}

// DiskNodeCategories are the categories of the node entry, in display order.
var DiskNodeCategories = []string{DiskHarnessVersions, DiskJournal, DiskRetained, DiskRelocations, DiskTmp, DiskUnattributed, DiskOther}

// IsDiskSpaceCategory reports whether c is a category of a space entry.
func IsDiskSpaceCategory(c string) bool { return inList(DiskSpaceCategories, c) }

// IsDiskNodeCategory reports whether c is a category of the node entry.
func IsDiskNodeCategory(c string) bool { return inList(DiskNodeCategories, c) }

func inList(list []string, c string) bool {
	for _, x := range list {
		if x == c {
			return true
		}
	}
	return false
}

// Bounds of a disk usage report.
const (
	// DiskMaxValue bounds every size and count (2^62, so sums of a few values cannot overflow an int64).
	DiskMaxValue = int64(1) << 62
	// DiskMaxSpaces bounds the space entries of one report.
	DiskMaxSpaces = 1000
	// DiskMaxCategories bounds the categories of one entry (the allowlist is far smaller; unknown names are dropped).
	DiskMaxCategories = 64
	// DiskMaxInterval bounds interval_ns.
	DiskMaxInterval = 30 * 24 * time.Hour
)

var (
	reDiskCategory = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	reDiskWorkdir  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	reDiskScanID   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

// DiskFigure is the size of one category: allocated bytes (blocks), files, and whether the walk finished it.
type DiskFigure struct {
	Bytes    int64 `json:"bytes"`
	Files    int64 `json:"files"`
	Complete bool  `json:"complete"`
}

// DiskFS is the data directory's file system (statfs).
type DiskFS struct {
	TotalBytes int64 `json:"total_bytes"`
	FreeBytes  int64 `json:"free_bytes"`
}

// DiskSpace is what the node found for one space folder: its workdir and, when the node holds the lease, the space ID.
type DiskSpace struct {
	SpaceID    string                `json:"space_id,omitempty"`
	Workdir    string                `json:"workdir,omitempty"`
	Categories map[string]DiskFigure `json:"categories"`
}

// DiskUsageReport is the body of disk.usage.
type DiskUsageReport struct {
	ScanID        string                `json:"scan_id"`
	StartedAt     time.Time             `json:"started_at"`
	FinishedAt    time.Time             `json:"finished_at"`
	Complete      bool                  `json:"complete"`
	IntervalNS    int64                 `json:"interval_ns" doc:"The node's scan interval in nanoseconds; 0 means the measurement is off on this node"`
	Entries       int64                 `json:"entries"`
	SkippedMounts int64                 `json:"skipped_mounts"`
	FS            DiskFS                `json:"fs"`
	Spaces        []DiskSpace           `json:"spaces"`
	Node          map[string]DiskFigure `json:"node"`
}

func validDiskValue(name string, v int64) error {
	if v < 0 || v > DiskMaxValue {
		return fmt.Errorf("%s out of range", name)
	}
	return nil
}

func validDiskCategories(where string, cats map[string]DiskFigure) error {
	if len(cats) > DiskMaxCategories {
		return fmt.Errorf("%s: more than %d categories", where, DiskMaxCategories)
	}
	for name, f := range cats {
		if !reDiskCategory.MatchString(name) {
			return fmt.Errorf("%s: invalid category name", where)
		}
		if err := validDiskValue(where+" bytes", f.Bytes); err != nil {
			return err
		}
		if err := validDiskValue(where+" files", f.Files); err != nil {
			return err
		}
	}
	return nil
}

// Validate checks a report's bounds. Unknown category names are not an error (central drops and counts them), but a
// name must be a short identifier.
func (r DiskUsageReport) Validate() error {
	switch {
	case !reDiskScanID.MatchString(r.ScanID):
		return errors.New("invalid scan_id")
	case r.StartedAt.IsZero() || r.FinishedAt.IsZero():
		return errors.New("started_at and finished_at are required")
	case r.FinishedAt.Before(r.StartedAt):
		return errors.New("finished_at is before started_at")
	case r.IntervalNS < 0 || r.IntervalNS > int64(DiskMaxInterval):
		return errors.New("interval_ns out of range")
	case len(r.Spaces) > DiskMaxSpaces:
		return fmt.Errorf("more than %d spaces", DiskMaxSpaces)
	}
	for name, v := range map[string]int64{"entries": r.Entries, "skipped_mounts": r.SkippedMounts, "fs total_bytes": r.FS.TotalBytes, "fs free_bytes": r.FS.FreeBytes} {
		if err := validDiskValue(name, v); err != nil {
			return err
		}
	}
	for i, s := range r.Spaces {
		switch {
		case s.SpaceID != "" && !reSpace.MatchString(s.SpaceID):
			return fmt.Errorf("spaces[%d]: invalid space_id", i)
		case s.Workdir != "" && !reDiskWorkdir.MatchString(s.Workdir):
			return fmt.Errorf("spaces[%d]: invalid workdir", i)
		case s.SpaceID == "" && s.Workdir == "":
			return fmt.Errorf("spaces[%d]: space_id or workdir is required", i)
		}
		if err := validDiskCategories(fmt.Sprintf("spaces[%d]", i), s.Categories); err != nil {
			return err
		}
	}
	return validDiskCategories("node", r.Node)
}
