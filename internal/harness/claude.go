package harness

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// Claude is the Claude Code adapter (verified against 2.1.316, docs/contracts/harnesses.md).
//
//   - isolation: CLAUDE_CONFIG_DIR=<config>/claude per space and instance
//   - session: --session-id <uuid> for a new conversation, --resume <id> to continue one
//   - MCP: --mcp-config <file> --strict-mcp-config (only the SpaceMan bridge; no user-level servers leak in)
//   - prompt: --append-system-prompt <text>; the initial instruction is the positional prompt
//   - auth: CLAUDE_CODE_OAUTH_TOKEN (claude setup-token) or ANTHROPIC_API_KEY, through the launcher shim only; a gateway
//     run (ADR-0060) gets ANTHROPIC_BASE_URL and ANTHROPIC_AUTH_TOKEN (its child token) instead, also through the shim
//     only (it scrubs every inherited ANTHROPIC_* variable), and nothing else: no account secret, no settings key that
//     adds a credential source, no stored login (verified with Claude Code 2.1.317, docs/contracts/harnesses.md)
//
// Runs are interactive inside herdr-core so status arrives via OSC 7501 (verified live) — never print mode.
type Claude struct{}

// Kind implements Harness.
func (Claude) Kind() string { return KindClaude }

// Detect implements Harness.
func (Claude) Detect(ctx context.Context, binary string) proto.HarnessInfo {
	return detect(ctx, KindClaude, binary, []string{CapFixedSessionID, CapResume, CapMCPConfig, CapProgramStatus, CapSafeInput, CapSystemPrompt, CapTranscripts, CapSkills})
}

// ClaudeTUI is the Claude Code renderer ("tui" in settings.json) runs get unless their profile sets one (ADR-0064).
const ClaudeTUI = "default"

var claudePermissionModes = map[string]bool{"default": true, "acceptEdits": true, "plan": true, "auto": true, "dontAsk": true, "bypassPermissions": true}

// ClaudeTerminalPromptTools are the Claude Code tools that end in a person answering in the run's terminal:
// AskUserQuestion's picker, and EnterPlanMode, whose plan ends in ExitPlanMode's approval dialog. Nobody may be watching
// that terminal, so a run waiting there stalls silently; agents ask people through spaceman_human_ask instead, which is
// durable, reminds people and wakes the agent (ADR-0066).
var ClaudeTerminalPromptTools = []string{"AskUserQuestion", "EnterPlanMode"}

// denyTerminalPrompts appends ClaudeTerminalPromptTools to the run's permissions.deny, so Claude Code drops them from
// the tools the model sees (verified with Claude Code 2.1.317 and 2.1.319: a whole-tool deny rule removes the tool from
// the request). The profile's own deny rules come first and are kept, duplicates are dropped, and every other
// permissions key (allow, ask, additionalDirectories, defaultMode) is kept as it is. A profile opts a tool back in by
// listing it in its own permissions.allow (a deny would win over that allow, so SpaceMan leaves that tool's deny out).
// The profile's settings map is never modified: the permissions object is copied.
func denyTerminalPrompts(own map[string]any) {
	perms := map[string]any{}
	if cur, ok := own["permissions"].(map[string]any); ok {
		for k, v := range cur {
			perms[k] = v
		}
	}
	allow := stringsOf(perms["allow"])
	var deny []string
	for _, rule := range stringsOf(perms["deny"]) {
		if !slices.Contains(deny, rule) {
			deny = append(deny, rule)
		}
	}
	for _, tool := range ClaudeTerminalPromptTools {
		if !slices.Contains(allow, tool) && !slices.Contains(deny, tool) {
			deny = append(deny, tool)
		}
	}
	if len(deny) > 0 {
		perms["deny"] = deny
		own["permissions"] = perms
	}
}

// ClaudePermissionHookArgs are the spaceman-agent arguments of the PermissionRequest hook every run gets (ADR-0068).
var ClaudePermissionHookArgs = []string{"hook", "permission-request"}

// ClaudePermissionHookCommand is the shell command of SpaceMan's PermissionRequest hook. It fails closed: when the agent
// binary is missing, crashes or exits non-zero, a fixed deny (ClaudeStaticPermissionDeny) is printed instead, because
// Claude Code shows the dialog for a failed hook (exit code 2 does not deny this event), and the run would stall there.
// A hook that runs past its timeout still ends at the dialog (ADR-0068).
func ClaudePermissionHookCommand(agentBinary string) string {
	command := shellQuote(agentBinary)
	for _, a := range ClaudePermissionHookArgs {
		command += " " + a
	}
	return command + " 2>/dev/null || printf '%s' " + shellQuote(ClaudeStaticPermissionDeny())
}

// denyPermissionDialogs appends SpaceMan's PermissionRequest hook to the run's hooks. Claude Code still shows a
// permission dialog in auto mode for an "ask" rule, for a read outside the working directories and when the classifier
// falls back to asking after repeated blocks; nobody answers it in an unattended run, so the run would stall. The hook
// (spaceman-agent hook permission-request, shipped with the node agent) answers every such dialog with a deny whose
// message points the model at spaceman_human_ask. It can only deny, never allow. The profile's own hooks, of every
// event, come first and are kept; the entry is not added twice. A hooks value that is not an object, or a
// PermissionRequest value that is not a list, is not valid Claude Code settings and is replaced. The profile's settings
// map is never modified: the hooks object is copied.
func denyPermissionDialogs(own map[string]any, agentBinary string) {
	command := ClaudePermissionHookCommand(agentBinary)
	hooks := map[string]any{}
	if cur, ok := own["hooks"].(map[string]any); ok {
		for k, v := range cur {
			hooks[k] = v
		}
	}
	var groups []any
	switch l := hooks["PermissionRequest"].(type) {
	case []any:
		groups = append(groups, l...)
	case []map[string]any:
		for _, g := range l {
			groups = append(groups, g)
		}
	}
	for _, g := range groups {
		if hasHookCommand(g, command) {
			own["hooks"] = hooks
			return
		}
	}
	groups = append(groups, map[string]any{"matcher": "*", "hooks": []any{map[string]any{"type": "command", "command": command, "timeout": 30}}})
	hooks["PermissionRequest"] = groups
	own["hooks"] = hooks
}

// ClaudeStopFailureHookCommand is the shell command of SpaceMan's StopFailure hook. It ends with `|| true` and drops its
// stderr: whatever happens to the agent binary or its socket, the hook exits 0 at once and Claude Code is not affected.
func ClaudeStopFailureHookCommand(c Context) string {
	return shellQuote(c.AgentBinary) + " hook stop-failure --run " + shellQuote(c.RunID) + " --socket " + shellQuote(c.BridgeSocket) +
		" 2>/dev/null || true"
}

// ClaudeStatusLineCommand is the shell command of SpaceMan's status line. wrap is the profile's own status-line command
// ("" when it has none), which the wrapper runs and prints.
func ClaudeStatusLineCommand(c Context, wrap string) string {
	cmd := shellQuote(c.AgentBinary) + " statusline --run " + shellQuote(c.RunID) + " --socket " + shellQuote(c.BridgeSocket)
	if wrap != "" {
		cmd += " --wrap " + shellQuote(wrap)
	}
	return cmd + " 2>/dev/null || true"
}

// ClaudeStatusLineRefresh is the status line's refreshInterval in seconds, so the subscription windows are sampled
// while a run is idle.
const ClaudeStatusLineRefresh = 60

// addStopFailureHook appends SpaceMan's StopFailure hook (spaceman-agent hook stop-failure) to the run's hooks, after the
// profile's own, once. The hook is fire-and-forget (Claude Code ignores its output and exit code) and only reports the
// error class to the node agent, which scans for a usage limit at once.
func addStopFailureHook(own map[string]any, c Context) {
	command := ClaudeStopFailureHookCommand(c)
	hooks := map[string]any{}
	if cur, ok := own["hooks"].(map[string]any); ok {
		for k, v := range cur {
			hooks[k] = v
		}
	}
	var groups []any
	switch l := hooks["StopFailure"].(type) {
	case []any:
		groups = append(groups, l...)
	case []map[string]any:
		for _, g := range l {
			groups = append(groups, g)
		}
	}
	for _, g := range groups {
		if hasHookCommand(g, command) {
			own["hooks"] = hooks
			return
		}
	}
	groups = append(groups, map[string]any{"hooks": []any{map[string]any{"type": "command", "command": command, "timeout": 5}}})
	hooks["StopFailure"] = groups
	own["hooks"] = hooks
}

// wrapStatusLine sets the run's statusLine to SpaceMan's wrapper. A command status line of the profile is kept as the
// wrapped command, so the operator still sees it; anything else of the profile's statusLine is replaced.
func wrapStatusLine(own map[string]any, c Context) {
	wrap := ""
	line := map[string]any{"refreshInterval": ClaudeStatusLineRefresh}
	if cur, ok := own["statusLine"].(map[string]any); ok {
		if t, _ := cur["type"].(string); t == "command" {
			wrap, _ = cur["command"].(string)
			// The profile's layout (padding, its own refreshInterval) stays.
			for k, v := range cur {
				line[k] = v
			}
		}
	}
	line["type"], line["command"] = "command", ClaudeStatusLineCommand(c, wrap)
	own["statusLine"] = line
}

// hasHookCommand reports whether a hooks matcher group already runs command.
func hasHookCommand(group any, command string) bool {
	g, ok := group.(map[string]any)
	if !ok {
		return false
	}
	var hs []any
	switch l := g["hooks"].(type) {
	case []any:
		hs = l
	case []map[string]any:
		for _, h := range l {
			hs = append(hs, h)
		}
	}
	for _, h := range hs {
		if m, ok := h.(map[string]any); ok && m["type"] == "command" && m["command"] == command {
			return true
		}
	}
	return false
}

// ClaudeSpaceCredentialFiles are the harness login files a space folder can hold, in its instances' config dirs
// (relative to a space folder, Claude Code permission-rule globs; the rules cover every space folder on the node). The own-space directory a run gets would let its
// file tools read them without a dialog, so they are denied (ADR-0068).
var ClaudeSpaceCredentialFiles = []string{"instances/*/claude/.credentials.json", "instances/*/codex/auth.json"}

// ClaudeSpaceProtectedFiles are the files of every instance's config dirs (the run's own included) that Claude Code
// loads, runs or restores at a later launch or resume: settings that can run commands (hooks, helpers, env), the cached
// remote and policy settings, instructions (CLAUDE.md, rules, agents, commands, skills, output styles, workflows,
// routines, loop.md), plugins, scheduled tasks, shell snapshots and session environment files (sourced by its Bash tool),
// the projects folder (auto memory and transcripts), agent memory, backups, tasks, todos and file history, and Codex's
// whole config dir. It mirrors the entries Claude Code 2.1.317 protects in its own config dir, for every instance. The
// run's file tools get Edit deny rules for them, whatever the number of instances, so a run can't plant settings,
// instructions or memory in another instance, or in its own, without a dialog (ADR-0068, T-40). The run's own auto
// memory is written outside the space folder instead (Context.AutoMemoryDir, autoMemoryDirectory), where these rules
// don't reach. They are listed one by one rather than as instances/** because the run's own file tools write its plan
// files (plans) and background job folder (jobs) in its config dir, and a deny rule wins over Claude Code's carve-out
// for them (verified with Claude Code 2.1.317); Claude Code itself writes the listed files without its tools, so the
// rules don't stop it.
var ClaudeSpaceProtectedFiles = []string{
	"instances/*/claude/settings.json", "instances/*/claude/settings.local.json", "instances/*/claude/settings.json.spaceman-keys",
	"instances/*/claude/.claude.json", "instances/*/claude/remote-settings.json*", "instances/*/claude/policy-limits.json*",
	"instances/*/claude/CLAUDE.md", "instances/*/claude/loop.md", "instances/*/claude/rules/**", "instances/*/claude/agents/**",
	"instances/*/claude/commands/**", "instances/*/claude/skills/**", "instances/*/claude/output-styles/**",
	"instances/*/claude/workflows/**", "instances/*/claude/routines/**", "instances/*/claude/plugins/**",
	"instances/*/claude/cowork_plugins/**", "instances/*/claude/hooks/**", "instances/*/claude/scheduled_tasks.json",
	"instances/*/claude/launch.json", "instances/*/claude/daemon.json", "instances/*/claude/daemon/**",
	"instances/*/claude/shell-snapshots/**", "instances/*/claude/session-env/**", "instances/*/claude/projects/**",
	"instances/*/claude/agent-memory/**", "instances/*/claude/backups/**", "instances/*/claude/tasks/**",
	"instances/*/claude/teams/**", "instances/*/claude/todos/**", "instances/*/claude/file-history/**",
	"instances/*/codex/**",
}

// MaxInstanceDenyRules caps the per-instance Edit deny rules a run gets: with more other instances than this, it gets
// none of them, only the rules for every instance's harness configuration, memory and transcripts
// (ClaudeSpaceProtectedFiles) and the key stripping at launch, so the rest of another instance's folder (plan files,
// scratch state Claude Code doesn't load at launch) is then writable (ADR-0068, T-40).
const MaxInstanceDenyRules = 50

// globUnsafe are the characters a path must not hold to be used in a Claude Code permission-rule glob: escaping them is
// not documented, so a space folder or instance name with one gets no directory at all (N2).
const globUnsafe = "*?[]{}\\!"

// addSpaceDirectory adds the run's own space folder to permissions.additionalDirectories, so reading the space's files
// (plans, notes, other checkouts of the space) from a run that starts in a checkout does not end in a "read outside the
// working directories" dialog. Only that space's folder is added, never the node's whole spaces folder. Deny rules keep
// the run's file tools away from the instances' config dirs: Read and Edit for the login files
// (ClaudeSpaceCredentialFiles), Edit for the harness configuration of every instance (ClaudeSpaceProtectedFiles), both
// for every space folder next to the run's own (<data_dir>/spaces/*), and
// Edit for the whole folder of every other instance that exists at launch (instances, listing the space's instances
// folder, without the run's own, configDir's name): everything in it; at most MaxInstanceDenyRules of them, else
// none. A space folder holding a
// glob character gets no directory and no rules, since the rules could not be written exactly; a folder in instances
// named with one is not an instance and is skipped. The
// profile's directories and deny rules come first and are kept, duplicates are dropped and every other permissions key
// is kept; the profile's settings map is never modified (ADR-0068).
func addSpaceDirectory(own map[string]any, spaceDir, configDir string, instances []string) {
	if spaceDir == "" || strings.ContainsAny(spaceDir, globUnsafe) {
		return
	}
	self := filepath.Base(configDir)
	var others []string
	for _, id := range instances {
		// SpaceMan's instance IDs never hold a glob character; a folder named like that is not an instance (a run may
		// have made it), so it is skipped rather than costing every later launch its directory.
		if id == "" || id == "." || id == ".." || strings.ContainsAny(id, globUnsafe+"/") {
			continue
		}
		if id != self && !slices.Contains(others, id) {
			others = append(others, id)
		}
	}
	slices.Sort(others)
	if len(others) > MaxInstanceDenyRules {
		// A space with very many instances would get a settings file that grows with each one. Without these rules the
		// named paths (ClaudeSpaceProtectedFiles: configuration, instructions, memory, transcripts) and the key stripping at
		// launch still cover every instance, and so they do for an instance created after this launch, which never gets
		// a rule of its own. What stays writable then is the rest of another instance's folder, which Claude Code doesn't
		// load at launch: plan files, background job output and the like (T-40). Glob-named folders were already skipped,
		// so they don't count towards the cap.
		others = nil
	}
	perms := map[string]any{}
	if cur, ok := own["permissions"].(map[string]any); ok {
		for k, v := range cur {
			perms[k] = v
		}
	}
	var dirs []string
	for _, d := range append(stringsOf(perms["additionalDirectories"]), spaceDir) {
		if !slices.Contains(dirs, d) {
			dirs = append(dirs, d)
		}
	}
	perms["additionalDirectories"] = dirs
	deny := stringsOf(perms["deny"])
	add := func(tool, base, rel string) {
		// "//" starts an absolute path in a Claude Code permission rule.
		if rule := tool + "(/" + filepath.ToSlash(filepath.Join(base, rel)) + ")"; !slices.Contains(deny, rule) {
			deny = append(deny, rule)
		}
	}
	// The login and configuration rules cover every space's instances on the node (<data_dir>/spaces/*), not only the
	// run's own: a profile may add the node's whole spaces folder as a directory (round-2 review), and another space's
	// instances must not be writable then either. The run's own auto memory is outside the spaces folder.
	spaces := filepath.Join(filepath.Dir(spaceDir), "*")
	for _, f := range ClaudeSpaceCredentialFiles {
		add("Read", spaces, f)
		add("Edit", spaces, f)
	}
	for _, f := range ClaudeSpaceProtectedFiles {
		add("Edit", spaces, f)
	}
	for _, id := range others {
		add("Edit", spaceDir, "instances/"+id+"/**")
	}
	perms["deny"] = deny
	own["permissions"] = perms
}

// ClaudeUnsafeSettingsKeys are the top-level Claude Code settings (path.Match patterns) that run commands, add
// credentials or environment, change what hooks, plugins, the sandbox or the auto-mode classifier allow, or reroute
// the harness: only the profile or SpaceMan may define them, so the node removes any it did not set from the run's
// settings.json at every launch (Launch.StripJSON, ADR-0068). Keys Claude Code keeps there itself (feedbackSurveyState,
// theme choices and the like) are not among them and stay. Checked against Claude Code 2.1.317's settings schema.
var ClaudeUnsafeSettingsKeys = []string{
	"disableAllHooks", "hooks", "env", "*Helper", "*Helpers", "awsAuthRefresh", "awsCredentialExport", "gcpAuthRefresh",
	"processWrapper", "statusLine", "subagentStatusLine", "fileSuggestion", "sshHostCommands", "permissions", "autoMode",
	"sandbox", "enabledPlugins", "extraKnownMarketplaces", "pluginConfigs", "enableAllProjectMcpServers",
	"enabledMcpjsonServers", "allowedHttpHookUrls", "httpHookAllowedEnvVars", "autoMemoryDirectory",
}

// shellQuote quotes s for the shell Claude Code runs a command hook with.
func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// stringsOf returns a settings list ([]string or a JSON []any of strings, as Validate accepts) as a new []string.
func stringsOf(v any) []string {
	var out []string
	switch l := v.(type) {
	case []string:
		out = append(out, l...)
	case []any:
		for _, e := range l {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
	}
	return out
}

// ClaudeUpdaterOffEnv are the variables set to "1" in a Claude Code run unless the node lets it update itself.
var ClaudeUpdaterOffEnv = []string{"DISABLE_AUTOUPDATER", "DISABLE_UPDATES"}

// ClaudeNoOfficialMarketplaceEnv is set to "1" in every Claude Code run. Without it, Claude Code copies Anthropic's
// official plugin marketplace (about 23 MB) into each fresh CLAUDE_CONFIG_DIR, one copy per instance. A marketplace a
// profile's claude_settings name (enabledPlugins, extraKnownMarketplaces) is still installed (verified with Claude
// Code 2.1.317, docs/contracts/harnesses.md). The launcher shim scrubs inherited CLAUDE_CODE_* variables and lets this
// one through.
const ClaudeNoOfficialMarketplaceEnv = "CLAUDE_CODE_DISABLE_OFFICIAL_MARKETPLACE_AUTOINSTALL"

// Build implements Harness.
func (Claude) Build(c Context) (Launch, error) {
	if err := checkCommon(c); err != nil {
		return Launch{}, err
	}
	p := c.Payload
	gw, err := gatewayFor(p)
	if err != nil {
		return Launch{}, err
	}
	cfg := filepath.Join(c.ConfigDir, "claude")
	mcpPath := filepath.Join(c.RunDir, "mcp.json")
	mcp, err := json.MarshalIndent(map[string]any{"mcpServers": map[string]any{
		"spaceman": map[string]any{"type": "stdio", "command": c.AgentBinary, "args": bridgeArgs(c)},
	}}, "", "  ")
	if err != nil {
		return Launch{}, err
	}
	argv := []string{c.Binary}
	session := p.SessionID
	switch {
	case p.Resume && session != "":
		if !reUUID.MatchString(session) {
			return Launch{}, errors.New("claude: session_id must be a UUID")
		}
		argv = append(argv, "--resume", session)
	case session != "":
		if !reUUID.MatchString(session) {
			return Launch{}, errors.New("claude: session_id must be a UUID")
		}
		argv = append(argv, "--session-id", session)
	default:
		session = NewUUID()
		argv = append(argv, "--session-id", session)
	}
	argv = append(argv, "--mcp-config", mcpPath, "--strict-mcp-config")
	if p.Model != "" {
		argv = append(argv, "--model", p.Model)
	}
	if m := p.Settings["permission_mode"]; m != "" {
		if !claudePermissionModes[m] {
			return Launch{}, errors.New("claude: unknown permission_mode")
		}
		argv = append(argv, "--permission-mode", m)
	}
	if c.MemoryDir != "" {
		argv = append(argv, "--add-dir", c.MemoryDir)
	}
	for _, d := range c.ExtraDirs {
		if d == c.MemoryDir {
			continue
		}
		argv = append(argv, "--add-dir", d)
	}
	if p.SystemText != "" {
		argv = append(argv, "--append-system-prompt", p.SystemText)
	}
	if p.Prompt != "" {
		argv = append(argv, "--", p.Prompt)
	}
	// The profile's Claude Code settings (ADR-0059) are top-level keys of the run's user settings.json, set at every
	// launch; keys the profile no longer has are removed, and keys Claude Code keeps there itself stay.
	if problems := p.ClaudeSettings.Validate(); len(problems) > 0 {
		return Launch{}, errors.New("claude: invalid claude_settings: " + problems[0])
	}
	if gw != nil {
		if err := gatewayClaudeSettings(p.ClaudeSettings); err != nil {
			return Launch{}, err
		}
	}
	own := map[string]any{}
	for k, v := range p.ClaudeSettings {
		own[k] = v
	}
	// Without a "tui" setting Claude Code may pick its full-screen renderer (alternate screen, its own virtualized
	// scrollback; its fresh-install default once a config dir has started, or a server-side flag), as the operator's
	// runs did: the run's terminal would then never hold earlier output, so a watch-only viewer, who sends no input, could
	// not scroll back. The classic renderer writes to the normal screen and its scrollback. A profile that sets "tui"
	// (for example "fullscreen") decides itself (ADR-0064, verified with Claude Code 2.1.317).
	if _, set := own["tui"]; !set {
		own["tui"] = ClaudeTUI
	}
	denyTerminalPrompts(own)
	denyPermissionDialogs(own, c.AgentBinary)
	addStopFailureHook(own, c)
	addTurnHooks(own, c)
	wrapStatusLine(own, c)
	addSpaceDirectory(own, c.SpaceDir, c.ConfigDir, c.SpaceInstances)
	// The run's own auto memory lives outside the space folder, since every instance's projects folder is denied to
	// the file tools; Claude Code lets its tools write its auto memory folder without a dialog (verified with Claude
	// Code 2.1.317). A profile's own autoMemoryDirectory is ignored (the node logs a warning): a fixed folder shared by
	// the profile's instances would let one instance write the memory another loads (ADR-0068).
	delete(own, "autoMemoryDirectory")
	if c.AutoMemoryDir != "" {
		own["autoMemoryDirectory"] = c.AutoMemoryDir
	}
	env := commonEnv(c)
	env["CLAUDE_CONFIG_DIR"] = cfg
	env[ClaudeNoOfficialMarketplaceEnv] = "1"
	if !c.SelfUpdate {
		// The node decides the version (ADR-0077): DISABLE_AUTOUPDATER stops the background updater, DISABLE_UPDATES also
		// refuses an explicit `claude update` from the agent's shell (spike, docs/contracts/harnesses.md). Both are
		// non-secret, so herdr-core may persist them, and the launch shim does not scrub them.
		for _, k := range ClaudeUpdaterOffEnv {
			env[k] = "1"
		}
	}
	secrets := secretEnv(p.Secrets, "CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_API_KEY")
	var remove []string
	if gw != nil {
		// The gateway is the only credential: the origin and the token go through the shim (not Spec.Env, which
		// herdr-core persists and the shim scrubs of ANTHROPIC_*), and a login stored in the config dir (a /login inside an
		// earlier run) is removed so Claude Code can't fall back to it.
		secrets = map[string]string{"ANTHROPIC_BASE_URL": gw.Origin, "ANTHROPIC_AUTH_TOKEN": gw.Token}
		remove = []string{filepath.Join(cfg, ".credentials.json")}
	}
	return Launch{
		Argv:  argv,
		Env:   env,
		Files: map[string][]byte{mcpPath: mcp},
		// A fresh CLAUDE_CONFIG_DIR stops at the first-run theme picker and then at the folder-trust prompt, which would
		// leave an unattended run waiting forever. SpaceMan provisions the run's working directory and its memory folder,
		// so it marks first-run as done and trusts exactly those two directories, nothing else (ADR-0021, verified with
		// Claude Code 2.1.316; from 2.1.326 a directory passed with --add-dir asks "Adding a new directory" unless trusted).
		MergeJSON: map[string]map[string]any{filepath.Join(cfg, ".claude.json"): claudeSeed(c, own)},
		OwnJSON:   map[string]map[string]any{filepath.Join(cfg, "settings.json"): own},
		StripJSON: map[string][]string{filepath.Join(cfg, "settings.json"): ClaudeUnsafeSettingsKeys},
		// Verified: Claude Code loads $CLAUDE_CONFIG_DIR/skills/<name>/SKILL.md (spike S-6).
		SkillsRoot:  filepath.Join(cfg, "skills"),
		SecretEnv:   secrets,
		RemoveFiles: remove,
		SessionID:   session,
	}, nil
}

// ClaudeCodeModeEnv turns on Claude Code's experimental Code Mode when a profile sets it in its settings env.
const ClaudeCodeModeEnv = "CLAUDE_CODE_EXPERIMENTAL_CODE_MODE"

// ClaudeCodeModeAcceptedKeys are the .claude.json flags that record the Code Mode caveats as accepted. A session that
// starts with ClaudeCodeModeEnv set and without both flags stops at an interactive "Code Mode (experimental)" opt-in
// dialog, which would leave an unattended run waiting forever at turn 0 (read from Claude Code 2.1.325, not run).
var ClaudeCodeModeAcceptedKeys = []string{"codeModeCaveatsAcceptedV1", "codeModeAutoModeCaveatAcceptedV1"}

// claudeSeed is what SpaceMan merges into the run's .claude.json before a launch: first-run done, a theme, trust for the
// directories it provisions, LSP plugin recommendations disabled and, when the profile's settings env turns Code Mode on, the Code Mode caveats accepted.
// The operator opted in by setting the env, so the run starts in Code Mode instead of waiting at its opt-in dialog.
func claudeSeed(c Context, own map[string]any) map[string]any {
	seed := map[string]any{
		"hasCompletedOnboarding": true,
		"theme":                  "dark",
		"projects":               trustedProjects(c),
		// Claude Code's "LSP plugin recommendation" dialog (a .rs, .go ... file opened) stops an unattended run mid-session.
		// Option 4 of the dialog stores this key; it is read as `=== true` (strings of 2.1.336, not documented).
		"lspRecommendationDisabled": true,
		// Claude Code's "Teach auto mode about your environment?" dialog (auto mode, after repeated denials) stops an
		// unattended run. "Don't show again" stores autoModeEnvSetup.dismissed, read as truthy (strings of 2.1.317, not
		// documented). Only the dismissed flag is seeded, so the dialog's counters are kept.
		"autoModeEnvSetup": map[string]any{"dismissed": true},
	}
	if claudeCodeModeOn(own) {
		for _, k := range ClaudeCodeModeAcceptedKeys {
			seed[k] = true
		}
	}
	return seed
}

// claudeCodeModeOn reports whether the run's settings env sets ClaudeCodeModeEnv. Claude Code asks its opt-in question
// whenever the variable is present, whatever its value, and the accepted flags change nothing when it is absent.
func claudeCodeModeOn(own map[string]any) bool {
	env, _ := own["env"].(map[string]any)
	_, set := env[ClaudeCodeModeEnv]
	return set
}

// trustedProjects is the .claude.json projects entry that trusts the run's working directory and, when it has one, the
// memory folder passed with --add-dir: exactly the directories SpaceMan provisions for the run (ADR-0021).
func trustedProjects(c Context) map[string]any {
	projects := map[string]any{c.WorkDir: map[string]any{"hasTrustDialogAccepted": true}}
	if c.MemoryDir != "" {
		projects[c.MemoryDir] = map[string]any{"hasTrustDialogAccepted": true}
	}
	for _, d := range c.ExtraDirs {
		projects[d] = map[string]any{"hasTrustDialogAccepted": true}
	}
	return projects
}
