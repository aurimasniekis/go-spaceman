package hc

import (
	"errors"
	"fmt"
	"strings"
)

// Where the core runs (ADR-0127). A runner host's unit ends, sandboxes and limits what is in its control group. A core that
// somebody starts by hand ("hc server restart", or any hc command while no core answers) is the child of their shell and
// lives in the shell's group instead. Runs are children of a holder, not of the core, and a new core of the same version
// keeps the holder that is there: new runs land outside only under a holder the outside core started (none existed, or the
// version changed). Only the core is compared, so such a holder can still take new runs after a core inside the group is back
// and the warning is gone. Nothing here moves or ends a process.

// CoreOutsideMessage is the node problem an agent reports for such a core.
const CoreOutsideMessage = "herdr-core runs outside the runner host's cgroup (was hc run by hand?): new runs may miss its " +
	"sandbox and limits; drain the node, then restart the runner host"

// cgroupLookup returns the control group of a process.
type cgroupLookup func(pid int) (string, error)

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
// CoreOutsideMessage when the core is outside that host's cgroup, "" when it is inside or that can't be told (the agent in
// another container than the core, for one).
func CorePlacementProblem(home string) func(*Client) string {
	return corePlacementProblem(home, procCgroup)
}

func corePlacementProblem(home string, cgroup cgroupLookup) func(*Client) string {
	return func(c *Client) string {
		owner, err := ReadCoreOwner(home)
		if err != nil || owner == nil || owner.Owner != OwnerRunnerHost {
			return ""
		}
		if outside, _, _, err := coreOutside(c, owner.PID, cgroup); err != nil || !outside {
			return ""
		}
		return CoreOutsideMessage
	}
}
