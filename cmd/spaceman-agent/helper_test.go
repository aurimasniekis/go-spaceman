package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/helperbin"
)

func TestInstallHelper(t *testing.T) {
	uid, install := effectiveUID, installHelper
	t.Cleanup(func() { effectiveUID, installHelper = uid, install })
	var got string
	installHelper = func(dir string, b helperbin.Binary) (string, error) {
		got = dir
		return b.Path(dir), nil
	}
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		cmd := newRoot()
		cmd.SetArgs(append([]string{"install-helper"}, args...))
		cmd.SetOut(&out)
		err := cmd.Execute()
		return out.String(), err
	}
	effectiveUID = func() int { return 1000 }
	if _, err := run("--dir", "/h"); err == nil || !strings.Contains(err.Error(), "as root") || got != "" {
		t.Fatalf("not root: %v, installed into %q", err, got)
	}
	effectiveUID = func() int { return 0 }
	// The directory comes from the configuration, which needs nothing else.
	dir := filepath.Join(t.TempDir(), "helpers")
	t.Setenv("SPACEMAN_AGENT_CONFIG", "")
	t.Setenv("SPACEMAN_AGENT_RUNNER_HELPERS_DIR", dir)
	out, err := run()
	if err != nil || got != dir || !strings.HasPrefix(out, dir) {
		t.Fatalf("configured: %v, installed into %q: %s", err, got, out)
	}
	if _, err := run("--dir", "/elsewhere"); err != nil || got != "/elsewhere" {
		t.Fatalf("--dir: %v, installed into %q", err, got)
	}
}
