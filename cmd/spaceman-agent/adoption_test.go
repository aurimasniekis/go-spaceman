package main

import (
	"strings"
	"testing"
)

// The helper commands released agents wrote into terminals, MCP configurations and settings files that outlive an
// upgrade (docs/contracts/adoption.md). They must keep parsing: add new forms, never remove one.
func TestHelperCommandsOfPreviousReleasesParse(t *testing.T) {
	for _, line := range []string{
		"launch --secrets-file /data/secrets.json -- claude --session-id x",
		"lease-guard --lease-file /data/lease.json",
		"mcp-bridge --run run_1 --socket /run/bridge.sock",
		"hook permission-request",
		"hook stop-failure --run run_1 --socket /run/bridge.sock",
		"statusline --run run_1 --socket /run/bridge.sock",
		"statusline --run run_1 --socket /run/bridge.sock --wrap status.sh",
	} {
		args := strings.Fields(line)
		cmd, rest, err := newRoot().Find(args)
		if err != nil {
			t.Errorf("%s: %v", line, err)
			continue
		}
		if !strings.HasPrefix(line, strings.TrimPrefix(cmd.CommandPath(), "spaceman-agent ")) || cmd.RunE == nil {
			t.Errorf("%s: resolves to %q", line, cmd.CommandPath())
			continue
		}
		if err := cmd.ParseFlags(rest); err != nil {
			t.Errorf("%s: %v", line, err)
		} else if err := cmd.ValidateArgs(cmd.Flags().Args()); err != nil {
			t.Errorf("%s: %v", line, err)
		}
	}
}
