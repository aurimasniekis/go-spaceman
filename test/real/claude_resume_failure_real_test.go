//go:build real

package real

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestRealClaudeResumeFailureExits records what the real Claude Code CLI does when --resume names a session it cannot
// load (missing, empty or garbage transcript): it must print "No conversation found" and EXIT, not sit at an empty
// prompt the node would never notice. A transcript with only its last line cut off is loaded: 2.1.358 shows the earlier
// messages and waits (2.1.317 refused it like the others). Interactive mode runs under a pseudo-terminal (script(1)) with stdin held open,
// as SpaceMan runs it. No model and no credentials are used: the resume fails before any request (a throwaway HOME and
// config dir, an API address nothing listens on). Evidence: docs/contracts/harnesses.md ("--resume that fails").
// Opt-in: SPACEMAN_REAL=1 with claude and script on PATH.
func TestRealClaudeResumeFailureExits(t *testing.T) {
	if os.Getenv("SPACEMAN_REAL") != "1" {
		t.Skip("set SPACEMAN_REAL=1 (with claude on PATH) to check a failing --resume against the real Claude Code CLI")
	}
	claude, err := exec.LookPath("claude")
	if err != nil {
		t.Skip("claude not installed")
	}
	script, err := exec.LookPath("script")
	if err != nil {
		t.Skip("script(1) not installed")
	}
	ansi := regexp.MustCompile("\x1b\\[[0-9;?<>]*[a-zA-Z]|\x1b\\][^\x07]*\x07|\x1b[()][A-Z0-9]")
	const id = "22222222-3333-4444-8555-666666666666"
	cases := []struct {
		name       string
		transcript *string // nil: no transcript file
		loads      bool    // the session is resumed: the program stays at its prompt
	}{
		{"missing", nil, false},
		{"empty", ptr(""), false},
		{"garbage", ptr("this is not json\n{\"broken\n"), false},
		{"truncated", ptr("{\"type\":\"user\",\"message\":{\"role\":\"user\",\"content\":\"hi\"},\"sessionId\":\"" + id + "\"}\n{\"type\":\"assis"), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root, _ := filepath.EvalSymlinks(t.TempDir())
			home, cfg, work := filepath.Join(root, "home"), filepath.Join(root, "cfg"), filepath.Join(root, "work")
			projDir := filepath.Join(cfg, "projects", regexp.MustCompile("[^A-Za-z0-9]").ReplaceAllString(work, "-"))
			for _, d := range []string{home, work, projDir} {
				if err := os.MkdirAll(d, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			// Skip first-run onboarding and the trust dialog so the only thing in the way is the resume.
			state := `{"hasCompletedOnboarding":true,"theme":"dark","projects":{"` + work + `":{"hasTrustDialogAccepted":true}}}`
			if err := os.WriteFile(filepath.Join(cfg, ".claude.json"), []byte(state), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.transcript != nil {
				if err := os.WriteFile(filepath.Join(projDir, id+".jsonl"), []byte(*tc.transcript), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, script, "-qfec", "'"+claude+"' --resume "+id, "/dev/null") //nolint:gosec // the test's own CLI
			// script(1) passes TERM on to the program, so a loaded session ends before its folders are removed.
			cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
			cmd.WaitDelay = 5 * time.Second
			cmd.Dir = work
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "CLAUDE_CONFIG_DIR=" + cfg,
				"ANTHROPIC_BASE_URL=http://127.0.0.1:9", "ANTHROPIC_AUTH_TOKEN=dummy", "DISABLE_AUTOUPDATER=1",
				"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "TERM=xterm-256color"}
			stdin, err := cmd.StdinPipe() // held open: a prompt would wait here forever
			if err != nil {
				t.Fatal(err)
			}
			defer stdin.Close()
			var out bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &out
			start := time.Now()
			waitErr := cmd.Run()
			took := time.Since(start)
			if tc.loads {
				text := ansi.ReplaceAllString(out.String(), "")
				if ctx.Err() == nil || strings.Contains(text, "No conversation found") || !regexp.MustCompile(`❯[\s\x{a0}]*hi`).MatchString(text) {
					t.Fatalf("the session was not resumed (err=%v):\n%s", waitErr, text)
				}
				return
			}
			if ctx.Err() != nil {
				t.Fatalf("Claude Code did not exit after a failing --resume within 20s (idle at a prompt?):\n%s", ansi.ReplaceAllString(out.String(), ""))
			}
			text := ansi.ReplaceAllString(out.String(), "")
			t.Logf("exited after %s, err=%v, output: %q", took.Round(time.Millisecond), waitErr, strings.TrimSpace(text))
			if waitErr == nil {
				t.Errorf("a failing --resume exited 0")
			}
			if !strings.Contains(text, "No conversation found with session ID: "+id) {
				t.Errorf("unexpected output, no \"No conversation found\" line:\n%s", text)
			}
		})
	}
}

func ptr(s string) *string { return &s }
