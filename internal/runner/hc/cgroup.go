package hc

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Where the core runs (ADR-0127). A runner host's unit ends, sandboxes and limits what is in its control group. A core that
// somebody starts by hand ("hc server restart", or any hc command while no core answers) is the child of their shell and
// lives in the shell's group instead. Runs are children of a holder, not of the core, and a new core of the same version
// keeps the holder that is there: new runs land outside only under a holder the outside core started (none existed, or the
// version changed). Such a holder stays when a core inside the group is back, so the holder that takes new runs is compared
// too. Nothing here moves or ends a process.

// CoreOutsideMessage is the node problem an agent reports for such a core.
const CoreOutsideMessage = "herdr-core runs outside the runner host's cgroup (was hc run by hand?): new runs may miss its " +
	"sandbox and limits; drain the node, then restart the runner host"

// HolderOutsideMessage is the node problem an agent reports when only that holder is outside.
const HolderOutsideMessage = "the herdr-core holder that starts new runs is outside the runner host's cgroup (was hc run by " +
	"hand?): new runs may miss its sandbox and limits; drain the node, stop the runner host, and start it again after 10 seconds"

// cgroupLookup returns the control group of a process.
type cgroupLookup func(pid int) (string, error)

// argsLookup returns the command line of a process.
type argsLookup func(pid int) ([]string, error)

// runs reports whether process pid was started with the subcommand sub. A process ID from another PID namespace names some
// other process here, or none, so it is checked before its group is believed.
func (args argsLookup) runs(pid int, sub string) bool {
	a, err := args(pid)
	return err == nil && slices.Contains(a, sub)
}

// coreOutside reports whether the core behind c runs outside the control group of the runner host, process hostPID. A
// group below the host's counts as inside. An error means that it can't be told.
func coreOutside(c *Client, hostPID int, cgroup cgroupLookup) (outside bool, core, host string, err error) {
	pid, err := c.peerPID()
	if err != nil {
		return false, "", "", fmt.Errorf("find the core's process: %w", err)
	}
	if core, err = cgroup(pid); err != nil {
		return false, "", "", fmt.Errorf("read the core's cgroup: %w", err)
	}
	if host, err = cgroup(hostPID); err != nil {
		return false, "", "", fmt.Errorf("read the runner host's cgroup: %w", err)
	}
	return !inCgroup(core, host), core, host, nil
}

// holderOutside is coreOutside for the holder that the core behind c starts new programs with (server.status, S-15).
// Without a holder there is nothing outside: the core starts the next one in its own group.
func holderOutside(ctx context.Context, c *Client, hostPID int, cgroup cgroupLookup, args argsLookup) (outside bool,
	holder, host string, err error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	var status struct {
		Holder *struct {
			PID int `json:"pid"`
		} `json:"holder"`
	}
	if err := c.Call(ctx, "server.status", map[string]any{}, &status); err != nil {
		return false, "", "", fmt.Errorf("ask the core for its holder: %w", err)
	}
	if status.Holder == nil {
		return false, "", "", nil
	}
	// The holder's ID is the core's view of it: without the core's process here, it can't be looked up.
	if _, err := c.peerPID(); err != nil {
		return false, "", "", fmt.Errorf("find the core's process: %w", err)
	}
	if !args.runs(status.Holder.PID, "hold") {
		return false, "", "", fmt.Errorf("process %d is not a herdr-core holder here", status.Holder.PID)
	}
	if holder, err = cgroup(status.Holder.PID); err != nil {
		return false, "", "", fmt.Errorf("read the holder's cgroup: %w", err)
	}
	if host, err = cgroup(hostPID); err != nil {
		return false, "", "", fmt.Errorf("read the runner host's cgroup: %w", err)
	}
	return !inCgroup(holder, host), holder, host, nil
}

// inCgroup reports whether group is parent or lies below it. Paths that start with "/.." are outside the reader's cgroup
// namespace, so they are not below its root.
func inCgroup(group, parent string) bool {
	if group == parent {
		return true
	}
	if parent == "/" {
		return group != "/.." && !strings.HasPrefix(group, "/../")
	}
	return strings.HasPrefix(group, parent+"/")
}

// parseCgroup picks from /proc/<pid>/cgroup the group a service manager tracks processes in: the name=systemd hierarchy
// where there is one (cgroup v1 and hybrid), else the unified one ("0::").
func parseCgroup(b []byte) (string, error) {
	unified := ""
	for line := range strings.Lines(string(b)) {
		f := strings.SplitN(strings.TrimSuffix(line, "\n"), ":", 3)
		switch {
		case len(f) != 3:
		case f[1] == "name=systemd":
			return f[2], nil
		case f[0] == "0" && f[1] == "":
			unified = f[2]
		}
	}
	if unified == "" {
		return "", errors.New("no cgroup of systemd or of the unified hierarchy")
	}
	return unified, nil
}

// CorePlacementProblem returns a check for ReconnectOptions.Problem, for an agent whose runner host owns the core:
// CoreOutsideMessage or HolderOutsideMessage when the core or its holder is outside that host's cgroup, "" when both are
// inside or that can't be told (the agent in another container than the runner host, or on the host of one, for two).
func CorePlacementProblem(home string) func(context.Context, *Client) string {
	return corePlacementProblem(home, procCgroup, procArgs)
}

func corePlacementProblem(home string, cgroup cgroupLookup, args argsLookup) func(context.Context, *Client) string {
	return func(ctx context.Context, c *Client) string {
		owner, err := ReadCoreOwner(home)
		if err != nil || owner == nil || owner.Owner != OwnerRunnerHost {
			return ""
		}
		// The lock records the runner host's ID in its own PID namespace. With the runner host in a container and this agent
		// outside it, that number is some other process here, whose group says nothing.
		if !args.runs(owner.PID, "runner-host") {
			return ""
		}
		if outside, _, _, err := coreOutside(c, owner.PID, cgroup); err == nil && outside {
			return CoreOutsideMessage
		}
		if outside, _, _, err := holderOutside(ctx, c, owner.PID, cgroup, args); err == nil && outside {
			return HolderOutsideMessage
		}
		return ""
	}
}
