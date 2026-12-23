//go:build real

package real

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// previousRelease is the release the adoption test upgrades from: SM_PREVIOUS_RELEASE, or the newest version tag before
// HEAD.
func previousRelease(t *testing.T, root string) string {
	t.Helper()
	if v := os.Getenv("SM_PREVIOUS_RELEASE"); v != "" {
		return v
	}
	cmd := exec.Command("git", "describe", "--tags", "--abbrev=0", "--match", "v*", "HEAD^")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		t.Skipf("no previous release tag in this checkout (set SM_PREVIOUS_RELEASE): %v", err)
	}
	return strings.TrimSpace(string(out))
}

// TestRealAdoptsRunOfPreviousRelease (SM-NODE-009, ADR-0127, docs/contracts/adoption.md): the previous release's agent
// launches a run on a real core, then this checkout's agent takes over the same data directory. The program keeps running
// on its terminal, its tool calls (made by the previous release's bridge, whose path is fixed at launch) reach the new
// agent, and stop ends it. A release that journaled no token hashes (before node journal migration 0012) is the known
// exception: its run is adopted, but its tool calls are refused until it is restarted.
func TestRealAdoptsRunOfPreviousRelease(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	prev := previousRelease(t, root)
	git := func(args ...string) error {
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		return cmd.Run()
	}
	hashes := git("cat-file", "-e", prev+":internal/agent/migrations/0012_adoption.sql") == nil

	scripts, err := os.MkdirTemp("/tmp", "smprev-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(scripts) })
	harness := filepath.Join(scripts, "claude.sh")
	e := newEnvWith(t, harness)

	src := filepath.Join(scripts, "src")
	must(t, os.Mkdir(src, 0o700))
	must(t, git("archive", "--format=tar", "-o", filepath.Join(scripts, "src.tar"), prev))
	run(t, "tar", "-xf", filepath.Join(scripts, "src.tar"), "-C", src)
	oldAgent := filepath.Join(scripts, "spaceman-agent")
	build := exec.Command("go", "build", "-o", oldAgent, "./cmd/spaceman-agent")
	build.Dir = src
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build %s: %v\n%s", prev, err, out)
	}

	// The harness calls spaceman_whoami through the previous release's bridge about once a second; the newest answer is
	// in calls/last and calls/n counts them.
	calls := filepath.Join(scripts, "calls")
	must(t, os.Mkdir(calls, 0o700))
	must(t, os.WriteFile(harness, []byte(fmt.Sprintf(`#!/bin/sh
if [ "$1" = --version ]; then echo '0.0.0 (stub)'; exit 0; fi
n=0
while true; do
  { printf '%%s\n' '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"stub","version":"0"}}}' \
      '{"jsonrpc":"2.0","method":"notifications/initialized"}' \
      '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"spaceman_whoami","arguments":{}}}'
    sleep 1; } | %[1]s mcp-bridge --run "$SPACEMAN_RUN_ID" --socket %[2]s >%[3]s/next 2>&1
  mv %[3]s/next %[3]s/last
  n=$((n+1)); echo $n >%[3]s/n
done
`, oldAgent, filepath.Join(e.dir, "bridge.sock"), calls)), 0o700))
	// answered waits for the answer of a call that began after now.
	answered := func(what string, ok func(string) bool) {
		t.Helper()
		count := func() (n int) {
			b, _ := os.ReadFile(filepath.Join(calls, "n"))
			_, _ = fmt.Sscan(string(b), &n)
			return n
		}
		from := count()
		eventually(t, 30*time.Second, what, func() bool {
			b, _ := os.ReadFile(filepath.Join(calls, "last"))
			return count() >= from+2 && ok(string(b))
		})
	}

	newAgent := filepath.Join(e.bin, "spaceman-agent")
	must(t, os.Rename(newAgent, newAgent+".new"))
	must(t, os.Symlink(oldAgent, newAgent))
	_, spaceID, runID := e.launchRun(t)
	answered("a tool call under "+prev, func(s string) bool { return strings.Contains(s, runID) })
	before := e.getRun(spaceID, runID).TerminalID

	e.stopAgent(syscall.SIGTERM)
	must(t, os.Remove(newAgent))
	must(t, os.Rename(newAgent+".new", newAgent))
	e.startAgent()
	eventually(t, 20*time.Second, "run running under the new agent", func() bool {
		r := e.getRun(spaceID, runID)
		return r.Observed == "running" && r.TerminalID == before
	})
	if n := e.hcTerminals(t, "spaceman.run="+runID); n != 1 {
		t.Fatalf("herdr-core terminals for the run after the upgrade = %d, want 1", n)
	}
	if hashes {
		answered("a tool call after the upgrade", func(s string) bool { return strings.Contains(s, runID) })
	} else {
		answered("the documented refusal after the upgrade", func(s string) bool { return strings.Contains(s, "unauthenticated run") })
	}

	if st := e.api("POST", "/spaces/"+spaceID+"/runs/"+runID+"/stop", map[string]any{}, nil); st >= 300 {
		t.Fatalf("stop: %d", st)
	}
	eventually(t, 40*time.Second, "the adopted run stopped", func() bool { return strings.HasPrefix(e.hcState(before), "finished/") })
}
