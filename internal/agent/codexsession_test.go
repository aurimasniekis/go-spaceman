package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/harness"
)

// A Codex run's conversation is the earliest one recorded since its launch that is the program's own.
func TestCodexSession(t *testing.T) {
	a, _ := ccAgent(t, t.TempDir(), nil, nil)
	launched := time.Now().UTC().Add(-time.Minute)
	r := runRow{RunID: "run_x", SpaceID: ccSpace, InstanceID: "ins_x", Harness: harness.KindCodex, CreatedAt: launched.UnixMicro()}
	dir := filepath.Join(a.spaceDir("cc"), "instances", "ins_x", "codex", "sessions", "2026", "12", "25")
	if got := a.codexSession(context.Background(), r); got != "" {
		t.Fatalf("no folder: %q", got)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	id := func(n int) string { return fmt.Sprintf("019f0000-0000-7000-8000-%012d", n) }
	put := func(n int, after time.Duration, extra, end string) {
		t.Helper()
		line := fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q,"timestamp":%q%s}}`, id(n), launched.Add(after).Format(time.RFC3339Nano), extra)
		if err := os.WriteFile(filepath.Join(dir, "rollout-"+id(n)+".jsonl"), []byte(line+end), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	put(1, -time.Hour, `,"source":"cli"`, "\n") // an earlier run's
	put(2, time.Second, `,"source":"exec"`, "\n")
	put(3, time.Second, `,"source":{"subagent":"review"}`, "\n")
	put(4, time.Second, `,"source":"cli","parent_thread_id":"`+id(9)+`"`, "\n")
	put(5, time.Second, `,"source":"cli"`, "") // still being written
	if err := syscall.Mkfifo(filepath.Join(dir, "rollout-fifo.jsonl"), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "rollout.jsonl")
	if err := os.WriteFile(outside, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "rollout-link.jsonl")); err != nil {
		t.Fatal(err)
	}
	if got := a.codexSession(context.Background(), r); got != "" {
		t.Fatalf("took %q for the run's own", got)
	}
	put(7, 3*time.Second, `,"source":"cli"`, "\n")
	put(6, 2*time.Second, `,"source":"cli"`, "\n{}\n")
	if got := a.codexSession(context.Background(), r); got != id(6) {
		t.Fatalf("got %q", got)
	}
	r.Harness = harness.KindClaude
	if got := a.codexSession(context.Background(), r); got != "" {
		t.Fatalf("Claude Code: %q", got)
	}
}
