package harness

import (
	"bytes"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

func claudeInquiry() ClaudeInquiry {
	return ClaudeInquiry{AgentBinary: "/opt/sm/spaceman-agent", BridgeSocket: "/run/sm/b.sock", RunID: "run_1", RunDir: "/d/runs/run_1",
		Binary: "/d/claude/2.1.358/claude", ConfigDir: "/d/i/x/config", WorkDir: "/d/i/x/work", HomeDir: "/d/i/x/home",
		SystemText: "fixed system text", Prompt: "Fixed prompt.", Model: "claude-sonnet-5-6", OAuthToken: "tok"}
}

// SM-INQ-006: the exact arguments, files and environment of the locked launch, as probed (docs/contracts/harnesses.md).
func TestBuildClaudeInquiry(t *testing.T) {
	l, err := BuildClaudeInquiry(claudeInquiry())
	if err != nil {
		t.Fatal(err)
	}
	if !reUUID.MatchString(l.SessionID) {
		t.Errorf("session %q", l.SessionID)
	}
	if want := []string{"/d/claude/2.1.358/claude", "-p", "--session-id", l.SessionID, "--mcp-config", "/d/runs/run_1/mcp.json", "--strict-mcp-config",
		"--model", "claude-sonnet-5-6", "--tools", "", "--restricted", "--permission-mode", "dontAsk", "--settings", "/d/runs/run_1/settings.json",
		"--debug-file", "/d/i/x/config/debug.log", "--system-prompt", "fixed system text", "--", "Fixed prompt."}; !slices.Equal(l.Argv, want) {
		t.Errorf("arguments\n%q\nwant\n%q", l.Argv, want)
	}
	if want := map[string]string{"PATH": "/usr/bin:/bin", "SHELL": "/bin/sh", "TERM": "xterm-256color", "HOME": "/d/i/x/home", "CLAUDE_CONFIG_DIR": "/d/i/x/config",
		"CLAUDE_CODE_OAUTH_TOKEN": "tok", "DISABLE_AUTOUPDATER": "1", "DISABLE_UPDATES": "1", "CLAUDE_CODE_DISABLE_OFFICIAL_MARKETPLACE_AUTOINSTALL": "1",
		"CLAUDE_CODE_MAX_RETRIES": "1"}; !maps.Equal(l.SecretEnv, want) || !l.ExactEnv || len(l.Env) != 0 {
		t.Errorf("environment %v (exact %v, other %v), want exactly %v", l.SecretEnv, l.ExactEnv, l.Env, want)
	}
	files := map[string]string{}
	for p, b := range l.Files { // without JSON's escapes of < and >
		var v any
		if err := json.Unmarshal(b, &v); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		enc := json.NewEncoder(&out)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(v); err != nil {
			t.Fatal(err)
		}
		files[p] = strings.TrimSpace(out.String())
	}
	if want := map[string]string{
		"/d/runs/run_1/mcp.json": `{"mcpServers":{"spaceman":{"args":["mcp-bridge","--run","run_1","--socket","/run/sm/b.sock","--inquiry"],"command":"/opt/sm/spaceman-agent","type":"stdio"}}}`,
		"/d/runs/run_1/settings.json": `{"hooks":{"StopFailure":[{"hooks":[{"command":"'/opt/sm/spaceman-agent' hook stop-failure --run 'run_1' --socket '/run/sm/b.sock' 2>/dev/null || true","timeout":5,"type":"command"}]}]},` +
			`"permissions":{"allow":["mcp__spaceman__inquiry_answer","mcp__spaceman__inquiry_decline","mcp__spaceman__inquiry_get","mcp__spaceman__repo_list","mcp__spaceman__repo_read","mcp__spaceman__repo_search"]}}`,
		"/d/i/x/config/.claude.json": `{"hasCompletedOnboarding":true,"lspRecommendationDisabled":true,"projects":{"/d/i/x/work":{"hasTrustDialogAccepted":true}},"theme":"dark"}`,
	}; !maps.Equal(files, want) {
		t.Errorf("files\n%v\nwant\n%v", files, want)
	}
	if len(l.MergeJSON)+len(l.OwnJSON)+len(l.StripJSON)+len(l.LoginLinks)+len(l.SecretFiles) != 0 || l.SkillsRoot != "" || l.Login != nil {
		t.Errorf("the launch has more than its files: %+v", l)
	}
	for what, change := range map[string]func(*ClaudeInquiry){
		"no model": func(c *ClaudeInquiry) { c.Model = "" }, "a flag as model": func(c *ClaudeInquiry) { c.Model = "--add-dir" },
		"a space in the model": func(c *ClaudeInquiry) { c.Model = "m --x" }, "no token": func(c *ClaudeInquiry) { c.OAuthToken = "" },
		"no prompt": func(c *ClaudeInquiry) { c.Prompt = " " }, "@ in the prompt": func(c *ClaudeInquiry) { c.Prompt = "read @/etc/passwd" },
		"a command": func(c *ClaudeInquiry) { c.Prompt = "/init" }, "a shell line": func(c *ClaudeInquiry) { c.Prompt = "!id" },
		"a command after a space": func(c *ClaudeInquiry) { c.Prompt = " /init" }, "a shell line after a new line": func(c *ClaudeInquiry) { c.Prompt = "\n!id" },
		"no system text": func(c *ClaudeInquiry) { c.SystemText = "" }, "no run": func(c *ClaudeInquiry) { c.RunID = "" },
		"a relative program": func(c *ClaudeInquiry) { c.Binary = "claude" }, "a relative folder": func(c *ClaudeInquiry) { c.WorkDir = "work" },
		"a NUL byte": func(c *ClaudeInquiry) { c.SystemText = "a\x00b" },
	} {
		c := claudeInquiry()
		change(&c)
		if _, err := BuildClaudeInquiry(c); err == nil {
			t.Errorf("%s: built", what)
		}
	}
}

// SM-INQ-006, SM-INQ-007: the ordinary launches of both harnesses refuse an inquiry run.
func TestOrdinaryBuildRefusesInquiries(t *testing.T) {
	for kind, h := range Registry {
		c := Context{AgentBinary: "/a", BridgeSocket: "/s", ConfigDir: "/c", SpaceDir: "/s", WorkDir: "/w", RunID: "run_1", RunDir: "/r", Binary: "/b",
			Payload: proto.LaunchPayload{Kind: proto.KindInquiry, Harness: kind, Prompt: "x"}}
		if _, err := h.Build(c); err == nil || !strings.Contains(err.Error(), "inquiry") {
			t.Errorf("%s: %v", kind, err)
		}
	}
}

// SM-INQ-007: exactly the probed versions, from 2.1.317.
func TestClaudeInquiryVersions(t *testing.T) {
	for v, want := range map[string]bool{"2.1.317": true, "2.1.358": true, "2.1.316": false, "2.1.318": false, "2.1.357": false, "2.1.359": false, "3.0.0": false,
		"": false, "latest": false, "2.1.358 ": false} {
		if ClaudeInquiryVersionOK(v) != want {
			t.Errorf("%q accepted: %v, want %v", v, !want, want)
		}
	}
	if v := ClaudeInquiryVersion(); v != "2.1.358" {
		t.Errorf("a managed node runs %s", v)
	}
}

// SM-INQ-009: what the log says about the organisation's settings. Every line about them must be a known one as a whole.
func TestClaudeInquirySettings(t *testing.T) {
	const pre = "2026-12-27T10:00:00.000Z [DEBUG] Remote settings: "
	const none = pre + "No settings found (404)\n" + pre + "Saved to /d/config/remote-settings.json\n" + pre + "Saved empty sentinel (404 response)\n"
	const other = "2026-12-27T10:00:00.000Z [DEBUG] something else\n"
	for _, tc := range []struct{ name, log, want string }{
		{"none", other + none + other, proto.InquirySettingsNone},
		{"none, CRLF", strings.ReplaceAll(none, "\n", "\r\n"), proto.InquirySettingsNone},
		{"no last newline", strings.TrimSuffix(none, "\n"), proto.InquirySettingsNone},
		{"empty", "", proto.InquirySettingsMissing},
		{"no line", other, proto.InquirySettingsMissing},
		{"found none but not saved", pre + "No settings found (404)\n", proto.InquirySettingsMissing},
		{"error 500", pre + "Fetch attempt failed (http_5xx/500)\n" + pre + "Retry 1/2 after 500ms (http_5xx/500)\n" + pre + "Fetch failed (http_5xx/500) and no cached settings\n",
			proto.InquirySettingsFetchFailed},
		{"timeout", pre + "Loading promise timed out, resolving anyway (load and fetch barriers)\n", proto.InquirySettingsFetchFailed},
		{"one failed attempt, then none", pre + "Fetch attempt failed (timeout)\n" + none, proto.InquirySettingsFetchFailed},
		{"applied", pre + "Applied new settings successfully\n", proto.InquirySettingsUnexpected},
		{"applied, then none", pre + "Applied for this non-interactive run; not saved\n" + none, proto.InquirySettingsUnexpected},
		{"none, then changed", none + pre + "Changed during background poll\n", proto.InquirySettingsUnexpected},
		{"failed, then applied", pre + "Fetch attempt failed (timeout)\n" + pre + "Applied new settings successfully\n", proto.InquirySettingsUnexpected},
		{"another level", none + strings.Replace(pre, "DEBUG", "ERROR", 1) + "No settings found (404)\n", proto.InquirySettingsUnexpected},
		{"more on the line", none + pre + "No settings found (404) but applied\n", proto.InquirySettingsUnexpected},
		{"text before", "said: [DEBUG] Remote settings: Saved empty sentinel (404 response)\n", proto.InquirySettingsUnexpected},
		{"a stale cache", pre + "Fetch failed (timeout) and using cached settings\n", proto.InquirySettingsUnexpected},
		{"named elsewhere", none + "2026-12-27T10:00:00.000Z [DEBUG] Remote settings changed\n", proto.InquirySettingsUnexpected},
	} {
		if got := ClaudeInquirySettings(tc.log); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
}
