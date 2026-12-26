package proto

import (
	"errors"
	"slices"
	"strings"
	"time"
)

// Worktree removal (protocol minor 16, ADR-0107 decision 4). Central asks the space's node to remove one worktree of a
// configured repository with the space.worktree.remove command. The node removes it only through its safe-removal path
// (every refusal there stands: the command can never force a removal) and answers with one worktree.removed report that
// carries the result or the refusal code. The command is execution in the space, so it needs the node's lease of the
// space at the command's generation, like space.repos.sync. Central queues it only for a node that negotiated minor 16
// or later.
//
// The node journals the report with the command: a repeated delivery of the command re-sends the stored report and
// never removes anything again. Central keeps the first report it has for a command.

// MinorWorktreeRemove is the first minor version that carries space.worktree.remove and worktree.removed.
const MinorWorktreeRemove = 16

// CmdWorktreeRemove removes one worktree of a configured repository (minor ≥ 16, ADR-0107).
const CmdWorktreeRemove = "space.worktree.remove"

// TypeWorktreeRemoved is the node's outcome of a space.worktree.remove command (node → central, minor ≥ 16).
const TypeWorktreeRemoved = "worktree.removed"

// Results of a worktree removal.
const (
	WorktreeRemovedOK = "removed" // the worktree is gone; the branch is kept
	WorktreeRefused   = "refused" // the node's safe-removal path refused; Code says why; nothing changed
	WorktreeFailed    = "error"   // the node could not tell or could not run the removal; nothing is known to be removed
)

// WorktreeRemoveMaxReason bounds WorktreeRemoved.Reason; the node truncates a longer one.
const WorktreeRemoveMaxReason = 500

// WorktreeRefusalCodes are the refusal codes a refused report may carry (the node's Refuse* codes, ADR-0107 decision 1).
var WorktreeRefusalCodes = []string{"invalid", "outside", "not_worktree", "locked", "no_remote", "fetch_failed", "live_run", "dirty", "untracked", "unpushed", "git_error"}

// A redelivery of the command while its first run is still going, or after an agent restart that cut the run short,
// is acknowledged as a duplicate and gets no report (the stored outcome is re-sent only once there is one). Central
// therefore treats a command with no report after its own timeout as unknown, and asks again with a new command: the
// removal re-checks everything, so a repeat is safe.

// WorktreeRemovePayload is the body of space.worktree.remove: the configured repository (its URL and, from central at
// dispatch time, its SSH key, are what the node fetches to check the work against; never the URL in the repository's own
// configuration) and the worktree's folder name inside the space's worktrees folder.
type WorktreeRemovePayload struct {
	Repository RepoSource `json:"repository"`
	Name       string     `json:"name" doc:"The worktree's folder name inside the space's worktrees folder"`
	// MergedPulls are the merged pull requests of this repository whose head is the worktree's last reported HEAD, as far
	// as central knows from events (ADR-0107 decision 10). Each is only a claim: the node lets one stand in for a pushed
	// HEAD when the repository's remote names the same commit as that pull request's head. There is no minor version for
	// it: a node that does not know the field ignores it and refuses as before.
	MergedPulls []MergedPull `json:"merged_pulls,omitempty"`
}

// MergedPull is a merged pull request and its head commit.
type MergedPull struct {
	Number int64  `json:"number"`
	Head   string `json:"head"`
}

// MaxMergedPulls bounds WorktreeRemovePayload.MergedPulls.
const MaxMergedPulls = 5

// IsObjectID reports whether s is a full SHA-1 or SHA-256 object name in lower case.
func IsObjectID(s string) bool {
	return (len(s) == 40 || len(s) == 64) && strings.Trim(s, "0123456789abcdef") == ""
}

// Redacted returns a copy without the repository's key (stored payloads never hold it).
func (p WorktreeRemovePayload) Redacted() WorktreeRemovePayload {
	p.Repository = p.Repository.Redacted()
	return p
}

// Validate checks the payload before any side effect. The node's removal path judges the folder names itself.
func (p WorktreeRemovePayload) Validate() error {
	switch {
	case p.Repository.ID == "" || len(p.Repository.ID) > 64:
		return errors.New("invalid repository id")
	case p.Repository.Path == "" || len(p.Repository.Path) > 512:
		return errors.New("invalid repository path")
	case p.Name == "" || len(p.Name) > 255 || strings.ContainsAny(p.Name, "/\\\x00"):
		return errors.New("invalid worktree name")
	case len(p.MergedPulls) > MaxMergedPulls:
		return errors.New("too many merged pull requests")
	}
	for _, m := range p.MergedPulls {
		if m.Number <= 0 || !IsObjectID(m.Head) {
			return errors.New("invalid merged pull request")
		}
	}
	return nil
}

// WorktreeRemoved is the node's outcome of a space.worktree.remove command.
type WorktreeRemoved struct {
	CommandID string `json:"command_id"`
	SpaceID   string `json:"space_id"`
	Repo      string `json:"repo" doc:"The repository folder, relative to the space folder"`
	Name      string `json:"name"`
	Result    string `json:"result" doc:"removed, refused or error"`
	// Code is the refusal code of a refused removal (invalid, outside, not_worktree, locked, no_remote, fetch_failed,
	// live_run, dirty, untracked, unpushed, git_error); empty otherwise.
	Code string `json:"code,omitempty"`
	// Reason says why a removal was refused or failed, or, for a removed worktree, why it was allowed when that was not
	// the usual rule (the head of a merged pull request).
	Reason string `json:"reason,omitempty"`
	// Path, Branch and Head describe what was (or would have been) removed, as far as the node got: the path relative
	// to the space folder, the kept branch and the checked-out commit.
	Path      string    `json:"path,omitempty"`
	Branch    string    `json:"branch,omitempty"`
	Head      string    `json:"head,omitempty"`
	CheckedAt time.Time `json:"checked_at"`
}

// Validate checks a report before it is recorded.
func (r WorktreeRemoved) Validate() error {
	switch {
	case !reCmd.MatchString(r.CommandID):
		return errors.New("invalid command_id")
	case !reSpace.MatchString(r.SpaceID):
		return errors.New("invalid space_id")
	case r.Result != WorktreeRemovedOK && r.Result != WorktreeRefused && r.Result != WorktreeFailed:
		return errors.New("invalid result")
	case r.Result == WorktreeRefused && !slices.Contains(WorktreeRefusalCodes, r.Code):
		return errors.New("a refusal needs one of the refusal codes")
	case r.Result != WorktreeRefused && r.Code != "":
		return errors.New("only a refusal has a code")
	case len(r.Reason) > 2*WorktreeRemoveMaxReason || len(r.Repo) > 512 || len(r.Name) > 255 || len(r.Path) > 600 || len(r.Branch) > 256 || len(r.Head) > 64:
		return errors.New("report fields too long")
	}
	return nil
}
