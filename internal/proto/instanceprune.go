package proto

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"
)

// Pruning the folders of ended agent instances (protocol minor 21, ADR-0126). Only the node can delete an instance's
// folder, and only central knows whether the instance may still run (a usage-limit wait, an account switch, an open
// knowledge-base session, control's or a dream's own instance, an unfinished task) and whether it holds the
// instance's transcripts. So the node asks: instance.prune_check names instances of one space, and central answers
// with one instance.prune_verdict. The node deletes nothing without a verdict that names the instance and says prune,
// and it checks its own journal, recordings, role memory and files again before it does. Below minor 21 the node never
// asks, so it deletes nothing.

// MinorInstancePrune is the first minor version that carries instance.prune_check and instance.prune_verdict.
const MinorInstancePrune = 21

// MinorScratchPrune is the first minor version whose instance.prune_check may ask about the runs' scratch folders
// (InstancePruneCheck.Scratch). Below it the node never asks, so it removes none.
const MinorScratchPrune = 23

const (
	// TypeInstancePruneCheck asks which of a space's instance folders may be deleted (node → central, minor ≥ 21).
	TypeInstancePruneCheck = "instance.prune_check"
	// TypeInstancePruneVerdict answers one instance.prune_check (central → node, minor ≥ 21).
	TypeInstancePruneVerdict = "instance.prune_verdict"
)

// Bounds of the prune messages.
const (
	// InstancePruneMax bounds the instances of one check.
	InstancePruneMax = 50
	// InstancePruneMaxRuns bounds the runs central looks at for one instance; one with more is kept.
	InstancePruneMaxRuns = 500
	// InstancePruneMinRetention is the shortest retention a check may name.
	InstancePruneMinRetention = time.Hour
)

// Why central keeps an instance's folder (InstanceVerdict.Reason).
const (
	PruneKeepUnknown     = "unknown"    // central knows no run of it in the space
	PruneKeepNotPlaced   = "not_placed" // the space is not (only) this node's
	PruneKeepActive      = "active"     // a live run, a usage-limit wait, an account switch or a relocation
	PruneKeepControl     = "control"    // control's instance
	PruneKeepKB          = "kb_session" // a knowledge-base session that is not closed
	PruneKeepDreamer     = "dreamer"    // a dream configuration's instance
	PruneKeepTask        = "task"       // a run of it holds a task that is not finished
	PruneKeepRecent      = "recent"     // its last run ended within the retention
	PruneKeepUnsupported = "no_upload"  // a run of a harness whose sessions are not uploaded (Codex)
	PruneKeepTranscript  = "transcript" // a transcript central does not hold in full
	PruneKeepTruncated   = "truncated"  // a transcript over TranscriptMax: central holds only its start
	PruneKeepTooManyRuns = "too_many"   // more than InstancePruneMaxRuns runs
	PruneKeepError       = "error"      // central could not decide
)

var (
	reInstance = regexp.MustCompile(`^ins_[0-9a-z]{26}$`)
	rePruneID  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

// InstancePruneCheck asks about instances of one space whose folders the node would delete.
type InstancePruneCheck struct {
	CheckID   string   `json:"check_id"`
	SpaceID   string   `json:"space_id"`
	Instances []string `json:"instances"`
	// RetentionNS is how long ago (in nanoseconds, by central's clock) an instance's last run must have ended.
	RetentionNS int64 `json:"retention_ns"`
	// Scratch asks whether the instances' conversations have ended for good, so the node may remove their scratch folders
	// (minor >= MinorScratchPrune). The verdict then carries no transcripts or dreams.
	Scratch bool `json:"scratch,omitempty"`
}

// Validate checks the identifiers and bounds.
func (c InstancePruneCheck) Validate() error {
	switch {
	case !rePruneID.MatchString(c.CheckID):
		return errors.New("invalid check_id")
	case !reSpace.MatchString(c.SpaceID):
		return errors.New("invalid space_id")
	case len(c.Instances) == 0 || len(c.Instances) > InstancePruneMax:
		return fmt.Errorf("instances must name 1 to %d instances", InstancePruneMax)
	case c.RetentionNS < int64(InstancePruneMinRetention):
		return errors.New("retention_ns is too short")
	}
	if slices.ContainsFunc(c.Instances, func(id string) bool { return !reInstance.MatchString(id) }) {
		return errors.New("invalid instance ID")
	}
	return nil
}

// StoredTranscript is a session whose transcript central stored whole: the node may delete a local transcript of it that
// is no longer than Bytes.
type StoredTranscript struct {
	SessionID string `json:"session_id"`
	Bytes     int64  `json:"bytes"`
}

// InstanceVerdict is central's answer for one instance. Prune false keeps the folder, for Reason. With Prune true,
// Transcripts are the sessions central holds (any other local transcript keeps the folder) and Dreams the scheduled
// dream configurations that read the instance's role (transcript bytes one of them has not read keep the folder).
type InstanceVerdict struct {
	InstanceID  string             `json:"instance_id"`
	Prune       bool               `json:"prune"`
	Reason      string             `json:"reason,omitempty"`
	Transcripts []StoredTranscript `json:"transcripts,omitempty"`
	Dreams      []string           `json:"dreams,omitempty"`
	// DreamIntervalHours is the longest interval of those dreams: the node skips no transcript of the folder sooner than
	// that plus a day, however short its own limit. 0 from a central that does not say.
	DreamIntervalHours int64 `json:"dream_interval_hours,omitempty"`
	// Final answers a scratch check: with Prune true, nothing of SpaceMan's resumes the instance, and Final says that its
	// work is over too (its task is done or cancelled, or its last run ended longer ago than the retention). Without it the
	// node removes a run's scratch folder only when the run's worktree is gone.
	Final bool `json:"final,omitempty"`
}

// InstancePruneVerdict answers an InstancePruneCheck. An instance it does not name is kept.
type InstancePruneVerdict struct {
	CheckID   string            `json:"check_id"`
	SpaceID   string            `json:"space_id"`
	Instances []InstanceVerdict `json:"instances"`
}
