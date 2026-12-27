package harness

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// The locked launch of an inquiry run (ADR-0130, SM-INQ-006, SM-INQ-007). It shares no code with Claude.Build on purpose:
// everything here is fixed or named in ClaudeInquiry, so nothing of a profile, role, space or user can reach it. The
// flags, files and environment are the ones probed in docs/contracts/harnesses.md, "Locked inquiry launch"; a change here
// needs that probe again (TestRealClaudeInquiryToolLock).

// claudeInquiryVersions are the Claude Code versions whose lock and log lines are confirmed, oldest first. Any other one,
// newer ones too, is refused.
var claudeInquiryVersions = []string{"2.1.317", "2.1.358"}

// ClaudeInquiryVersion is the newest confirmed version: what a node that manages Claude Code runs an inquiry with.
func ClaudeInquiryVersion() string { return claudeInquiryVersions[len(claudeInquiryVersions)-1] }

// ClaudeInquiryVersionOK reports whether an inquiry may run on Claude Code version v.
func ClaudeInquiryVersionOK(v string) bool { return slices.Contains(claudeInquiryVersions, v) }

// ClaudeOAuthTokenEnv carries a subscription's setup token, the only credential an inquiry run takes.
const ClaudeOAuthTokenEnv = "CLAUDE_CODE_OAUTH_TOKEN" //nolint:gosec // a variable's name

// ClaudeDebugLog is the name of an inquiry run's debug log in its configuration folder.
const ClaudeDebugLog = "debug.log"

// ClaudeInquiry is everything that differs between two inquiry launches.
type ClaudeInquiry struct {
	// AgentBinary, BridgeSocket, RunID and RunDir are as in Context. RunDir holds the MCP and settings files.
	AgentBinary, BridgeSocket, RunID, RunDir string
	// Binary is the absolute path of a confirmed Claude Code version.
	Binary string
	// ConfigDir, WorkDir and HomeDir are new and empty, and their paths name no user, space or host.
	ConfigDir, WorkDir, HomeDir string
	// SystemText and Prompt are SpaceMan's fixed texts, never the question.
	SystemText, Prompt string
	Model              string
	// OAuthToken is the account's setup token.
	OAuthToken string
}

// reInquiryModel is reModel without a leading "-" or other sign.
var reInquiryModel = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/\[\]-]{0,127}$`)

// ClaudeInquiryModelOK reports whether an inquiry can be launched with a model of this name.
func ClaudeInquiryModelOK(m string) bool { return reInquiryModel.MatchString(m) }

func (c ClaudeInquiry) check() error {
	for _, p := range []string{c.AgentBinary, c.BridgeSocket, c.RunDir, c.Binary, c.ConfigDir, c.WorkDir, c.HomeDir} {
		if !filepath.IsAbs(p) {
			return errors.New("claude: an inquiry launch needs absolute paths")
		}
	}
	prompt := strings.TrimSpace(c.Prompt)
	switch {
	case c.RunID == "" || c.SystemText == "" || c.OAuthToken == "":
		return errors.New("claude: incomplete inquiry launch")
	case !reInquiryModel.MatchString(c.Model):
		return errors.New("claude: invalid model name")
	case prompt == "" || strings.Contains(prompt, "@") || strings.ContainsAny(prompt[:1], "/!#-"):
		// Claude Code attaches the file an @path names, and a leading sign may be a command.
		return errors.New("claude: an inquiry's prompt is fixed text without @ or a leading sign")
	case strings.ContainsRune(c.Prompt+c.SystemText+c.OAuthToken, 0):
		return errors.New("claude: a NUL byte in an inquiry launch")
	}
	return nil
}

// BuildClaudeInquiry builds the locked launch. The launch's whole environment is in SecretEnv (ExactEnv).
func BuildClaudeInquiry(c ClaudeInquiry) (Launch, error) {
	if err := c.check(); err != nil {
		return Launch{}, err
	}
	ctx := Context{AgentBinary: c.AgentBinary, BridgeSocket: c.BridgeSocket, RunID: c.RunID}
	var allow []string
	for _, t := range proto.InquiryTools() {
		allow = append(allow, "mcp__spaceman__"+t)
	}
	settings := map[string]any{"permissions": map[string]any{"allow": allow}}
	addStopFailureHook(settings, ctx)
	files := map[string]any{
		filepath.Join(c.RunDir, "mcp.json"): map[string]any{"mcpServers": map[string]any{
			"spaceman": map[string]any{"type": "stdio", "command": c.AgentBinary, "args": append(bridgeArgs(ctx), "--inquiry")}}},
		filepath.Join(c.RunDir, "settings.json"): settings,
		// First-run questions answered, the working folder trusted, and no account in it: with one, Claude Code tells the
		// model the account's e-mail address.
		filepath.Join(c.ConfigDir, ".claude.json"): map[string]any{"hasCompletedOnboarding": true, "theme": "dark", "lspRecommendationDisabled": true,
			"projects": map[string]any{c.WorkDir: map[string]any{"hasTrustDialogAccepted": true}}},
	}
	l := Launch{Files: map[string][]byte{}, SessionID: NewUUID(), ExactEnv: true}
	for path, v := range files {
		b, err := json.Marshal(v)
		if err != nil {
			return Launch{}, err
		}
		l.Files[path] = b
	}
	l.Argv = []string{c.Binary, "-p", "--session-id", l.SessionID,
		"--mcp-config", filepath.Join(c.RunDir, "mcp.json"), "--strict-mcp-config",
		"--model", c.Model, "--tools", "", "--restricted", "--permission-mode", "dontAsk",
		"--settings", filepath.Join(c.RunDir, "settings.json"),
		"--debug-file", filepath.Join(c.ConfigDir, ClaudeDebugLog),
		"--system-prompt", c.SystemText, "--", c.Prompt}
	l.SecretEnv = map[string]string{
		"PATH": "/usr/bin:/bin", "SHELL": "/bin/sh", "TERM": "xterm-256color", "HOME": c.HomeDir,
		"CLAUDE_CONFIG_DIR": c.ConfigDir, ClaudeOAuthTokenEnv: c.OAuthToken, ClaudeNoOfficialMarketplaceEnv: "1",
		"CLAUDE_CODE_MAX_RETRIES": "1", // the probed value; whether it is right for real runs is open (INQ-8)
	}
	for _, k := range ClaudeUpdaterOffEnv {
		l.SecretEnv[k] = "1"
	}
	return l, nil
}

// The lines about remote settings that Claude Code's debug log may have, as whole messages (docs/contracts/harnesses.md,
// "What the launch and the run kind must keep", 7).
var (
	reSettingsLine = regexp.MustCompile(`^[0-9TZ:.+-]* ?\[DEBUG\] Remote settings: (.*)$`)
	reNoSettings   = regexp.MustCompile(`^(No settings found \(404\)|Saved to .*/remote-settings\.json|Saved empty sentinel \(404 response\))$`)
	reFetchFailed  = regexp.MustCompile(`^(Fetch attempt failed \([^()]*\)|Retry \d+/\d+ after \d+ms \([^()]*\)|` +
		`Fetch failed \([^()]*\) and no cached settings|Loading promise timed out, resolving anyway \(load and fetch barriers\))$`)
)

const noSettingsSaved = "Saved empty sentinel (404 response)"

// ClaudeInquirySettings reads what the debug log of an inquiry run says about settings of the account's organisation: one
// of proto.InquirySettings*. One line about them that is not known makes the log unexpected, whatever else it says.
func ClaudeInquirySettings(log string) string {
	none, failed := false, false
	for line := range strings.Lines(log) {
		if !strings.Contains(line, "Remote settings") {
			continue
		}
		m := reSettingsLine.FindStringSubmatch(strings.TrimRight(line, "\r\n"))
		switch {
		case m != nil && reNoSettings.MatchString(m[1]):
			none = none || m[1] == noSettingsSaved
		case m != nil && reFetchFailed.MatchString(m[1]):
			failed = true
		default:
			return proto.InquirySettingsUnexpected
		}
	}
	switch {
	case failed: // a single failed attempt too
		return proto.InquirySettingsFetchFailed
	case none:
		return proto.InquirySettingsNone
	}
	return proto.InquirySettingsMissing
}
