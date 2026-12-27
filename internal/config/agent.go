package config

import (
	"fmt"

	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// AgentConfig is the node `spaceman-agent` configuration.
type AgentConfig struct {
	// Mode is "production" (default) or "development" (allows a plain http central URL).
	Mode Mode `yaml:"mode"`
	// DataDir holds the node journal, the agent's herdr-core home, space folders and memory (absolute).
	DataDir string        `yaml:"data_dir"`
	Central CentralConfig `yaml:"central"`
	Runner  RunnerConfig  `yaml:"runner"`
	Harness HarnessConfig `yaml:"harness"`
	Log     obs.LogConfig `yaml:"log"`
	// ManagementListen is validated (host:port) but not served by this build: the node agent has no management
	// listener yet (docs/LIMITATIONS.md).
	ManagementListen string `yaml:"management_listen"`
	// Capacity is the maximum number of concurrent runs this node accepts (SM-LIMIT-001; 1-256). It is the default: an
	// admin can override it on central (Nodes).
	Capacity int `yaml:"capacity"`
	// JournalRetention is how long the journal keeps an ended run after its final state: older ended runs are deleted once
	// central acknowledged their final state, their recording is fully shipped and their transcript upload is finished
	// (30 days to 1 year; default 30 days, the harness pin window of ADR-0077).
	JournalRetention Duration `yaml:"journal_retention"`
	// InstanceRetention is how long an ended agent instance's folder (<data_dir>/spaces/<space>/instances/<id>: the harness's
	// configuration, caches and local transcripts) is kept after its last run ended (1h to 1 year; default 24h). 0 turns
	// the deletion off. An hourly pass deletes or reduces at most 50 folders, slowly and at idle I/O priority, and only those central
	// confirms (it needs a central of the same release or later). Kept whatever their age: instances that may run again
	// (control, open knowledge-base sessions, dreams, usage-limit waits, account switches, unfinished tasks), and folders
	// that hold the only full copy of something: a transcript not stored at central or longer than the 64 MiB central
	// keeps, Codex sessions (never uploaded), role memory or a recording central has not acknowledged, and transcripts a
	// scheduled dream has not read yet: when only a dream holds a folder, everything in it but the transcripts is deleted.
	// After the deletion the instance's old conversation can't be resumed. The same setting turns on the removal of the
	// scratch folders of runs that ended for good, which waits for no retention once their task is done or cancelled or their
	// worktree is gone.
	InstanceRetention Duration `yaml:"instance_retention"`
	// DreamUnreadRetention is how long after it was last written a transcript that no dream has read stays evidence (1h to
	// 1 year; default 168h). An older one is skipped: the next dream is not offered it and says how many there were, and it
	// no longer holds its instance's folder. The age counts from no earlier than the first start with a limit, anew after
	// the agent was stopped for more than a day, and for a dream that runs on a schedule the limit is never shorter than two
	// of its intervals plus a day. 0 skips none, so a transcript waits until journal_retention ends.
	DreamUnreadRetention Duration          `yaml:"dream_unread_retention"`
	Memory               AgentMemoryConfig `yaml:"memory"`
	DiskUsage            DiskUsageConfig   `yaml:"disk_usage"`
}

// DiskUsageConfig configures the node's disk usage measurement (ADR-0121): one walk of the data directory per interval,
// at idle I/O priority, reporting each space's size by category to central.
type DiskUsageConfig struct {
	// Interval is how often the node measures its data directory: the next scan starts this long after the previous one
	// started (10m to 24h; default 1h). 0 turns the measurement off; central then shows it as off for this node.
	Interval Duration `yaml:"interval"`
	// Budget bounds one scan: a scan still running after it stops and reports what it measured, marked incomplete (1m to
	// 1h and at most interval; default 10m).
	Budget Duration `yaml:"budget"`
	// MaxEntriesPerSecond caps how many files and folders a scan reads per second, to keep its load low (0: no cap;
	// default 20000).
	MaxEntriesPerSecond int `yaml:"max_entries_per_second"`
}

// AgentMemoryConfig configures role memory on the node (ADR-0025).
type AgentMemoryConfig struct {
	// FastForward moves the memory checkouts of live runs that are between turns onto the role's newest shared memory
	// after another instance or a dream published, and refreshes a checkout at run start under the same checks
	// (ADR-0094). Off: neither, and run start refreshes as before. Default on.
	FastForward bool `yaml:"fast_forward"`
}

// CentralConfig locates the central service and the node credential.
type CentralConfig struct {
	// URL is the central public URL (https://…). The agent connects to <URL>/agent/v1/connect.
	URL string `yaml:"url"`
	// CredentialFile holds the node credential written by `spaceman-agent enroll` (0600).
	CredentialFile string `yaml:"credential_file"`
	// CAFile optionally adds a CA certificate for the central TLS endpoint.
	CAFile string `yaml:"ca_file"`
	// ReconnectMax caps the reconnect backoff (1s to 10m).
	ReconnectMax Duration `yaml:"reconnect_max"`
}

// RunnerMode says who runs herdr-core on the node (ADR-0127).
type RunnerMode string

// Runner modes.
const (
	RunnerEmbedded RunnerMode = "embedded"
	RunnerExternal RunnerMode = "external"
)

// RunnerConfig configures the herdr-core runner (ADR-0007).
type RunnerConfig struct {
	// Mode says who runs herdr-core (ADR-0127). embedded (default): the agent starts it, so stopping the agent's unit or
	// container ends every run. external: `spaceman-agent runner-host` runs it in a unit or container of its own; the
	// agent only connects, waits while it is away and never starts a core, so the agent can be restarted or upgraded
	// without ending runs. Switching a node over ends its runs once.
	Mode RunnerMode `yaml:"mode"`
	// HelpersDir is the root-owned directory of versioned helper binaries (ADR-0127), used with mode external only:
	// `spaceman-agent install-helper` fills it, and every run is launched with the entry of the agent's own binary. The
	// agent refuses to launch without one, or when it could write it. The runner host must see it at the same path.
	// install-helper refuses a path through a symbolic link: name the real folder here, or with its --dir.
	HelpersDir string `yaml:"helpers_dir"`
	// HCBinary is the herdr-core client binary ("hc").
	HCBinary string `yaml:"hc_binary"`
	// Session is the dedicated hc session (lowercase token); never the operator's "default" core.
	Session string `yaml:"session"`
	// Socket is the hc socket path. It must be short (macOS sun_path ≤ 103 bytes); default /run or /tmp based.
	Socket string `yaml:"socket"`
	// TerminalSize is the size programs start at, COLSxROWS (default 160x48; herdr-core's own default is 200x120).
	// Watch-only viewers never resize a program, so this is the size agents lay out for. Programs already running keep
	// their size. With mode external the runner host reads it: a change needs a restart of the runner host, which ends
	// every run.
	TerminalSize string `yaml:"terminal_size"`
}

// HarnessConfig locates harness binaries on the node.
type HarnessConfig struct {
	// ClaudeBinary is the Claude Code executable (name on PATH or absolute path).
	ClaudeBinary string `yaml:"claude_binary"`
	// CodexBinary is the Codex executable (name on PATH or absolute path).
	CodexBinary string `yaml:"codex_binary"`
	// GitBinary is accepted but not read by this build: the agent runs "git" from PATH.
	GitBinary string           `yaml:"git_binary"`
	Claude    ClaudeCodeConfig `yaml:"claude"`
	// EnvPassthrough names extra environment variables the agent copies from its own environment into harness
	// processes (Claude Code and Codex), when the agent has them set. Default: none. Only exact names are accepted
	// (no patterns; an entry must be a plain name of letters, digits and "_"). The config refuses names the agent sets
	// or reserves itself (SPACEMAN_*, HC_*, HALLPASS_*, XDG_*, CLAUDE_CONFIG_*, HOME, PATH, TERM, COLORTERM, PWD, USER,
	// LOGNAME, SHELL, CLAUDECODE, CLAUDE_PID, CLAUDE_EFFORT, DISABLE_AUTOUPDATER, DISABLE_UPDATES), credential variables
	// (CLAUDE_CODE_OAUTH_TOKEN, HARBOR_PILOT_TOKEN), anything a gateway run's profile
	// can't set (ANTHROPIC_*, every CLAUDE_CODE_* outside a short safe list such as CLAUDE_CODE_TMPDIR, proxy and TLS
	// variables such as HTTPS_PROXY, NODE_OPTIONS, SSL_CERT_FILE and SSL_CERT_DIR), other providers' variables (AWS_*, GOOGLE_*,
	// CLOUD_ML_*, VERTEX_*, AZURE_*, OPENAI_*, CODEX_*) and loader or shell hooks (LD_*, BASH_ENV, ENV): a run's credentials
	// come from its account, never from the node's environment. The value reaches the harness through the launcher shim after its scrub of
	// inherited variables, so a CLAUDE_CODE_* variable such as CLAUDE_CODE_TMPDIR can be passed. A profile's
	// claude_settings.env is a separate, per-profile way to set variables for Claude Code only, applied by Claude Code
	// itself from the profile's settings; use it for a value that differs per profile, and this option for a value
	// every harness process on the node should inherit. Don't set the same name in both.
	EnvPassthrough []string `yaml:"env_passthrough"`
}

// ClaudeCodeConfig configures node-managed Claude Code (ADR-0077): the node resolves a version, downloads it into a
// verified per-version cache under data_dir, keeps the newest few, and launches runs from it by absolute path.
type ClaudeCodeConfig struct {
	// Manage turns node-managed Claude Code on: runs launch the verified cached binary by absolute path. Off (default):
	// runs use claude_binary through the herdr-core core's PATH.
	Manage bool `yaml:"manage"`
	// Channel is the node's default version: latest (default), stable or an exact X.Y.Z.
	Channel string `yaml:"channel"`
	// BaseURL is the release server (https only; redirects must stay on its host); change it only to use a mirror.
	BaseURL string `yaml:"base_url"`
	// CacheKeep is how many of the newest versions the cache keeps besides pinned and in-use ones (1-50).
	CacheKeep int `yaml:"cache_keep"`
	// CacheKeepPinned is how many versions profiles pinned the cache keeps at most, the most recently launched ones
	// within 30 days (1-50). A version a live or adoptable run uses is always kept, whatever the cap.
	CacheKeepPinned int `yaml:"cache_keep_pinned"`
	// Refresh is how long a channel is memoised and how often the node re-resolves, prefetches it and collects the
	// cache's garbage (1m to 24h).
	Refresh Duration `yaml:"refresh"`
	// DownloadTimeout bounds one version download, and how long a launch waits in starting when no version it may run
	// is cached (30s to 2h).
	DownloadTimeout Duration `yaml:"download_timeout"`
	// SelfUpdate lets Claude Code update itself in runs when manage is off. Off (default): every Claude Code run gets
	// DISABLE_AUTOUPDATER=1 and DISABLE_UPDATES=1. It can't be on with manage, whose runs never update themselves.
	SelfUpdate bool `yaml:"self_update"`
	// TrustedManagedSettings are the organisation's server-managed settings the operator accepts on the runs' behalf
	// (ADR-0112). Claude Code stops at "Managed settings require approval" before it applies server-managed settings
	// that can run code or redirect traffic, and with a `claude setup-token` login it asks at every session start. Write
	// each setting exactly as that dialog lists it, for example
	// `OTEL_EXPORTER_OTLP_ENDPOINT=https://otel.example.com/prod` or
	// `extraKnownMarketplaces["acme"].listedMods: code from your organization will run`. The node answers "Yes, I trust
	// these settings" only when every setting the dialog lists is one of these (compared without whitespace, so a
	// wrapped line still matches); a dialog with any other setting keeps the run flagged blocked_on_dialog. Empty
	// (default): the dialog is always flagged. At most 20 entries, one line of at most 500 characters each.
	TrustedManagedSettings []string `yaml:"trusted_managed_settings"`
}

// IsProduction reports whether the agent runs in production mode.
func (c *AgentConfig) IsProduction() bool { return c.Mode != ModeDevelopment }

// LoadAgent reads the node agent configuration.
func LoadAgent(path string, environ []string) (*AgentConfig, error) {
	cfg := DefaultAgent()
	if err := load(path, environ, AgentEnvPrefix, nonConfigAgentEnv, cfg); err != nil {
		return nil, err
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// LoadRunnerHost reads the configuration for `spaceman-agent runner-host`: the same file and variables as the agent, of
// which it uses (and checks) only data_dir, runner and log. A file with just those is enough.
func LoadRunnerHost(path string, environ []string) (*AgentConfig, error) {
	cfg := DefaultAgent()
	if err := load(path, environ, AgentEnvPrefix, nonConfigAgentEnv, cfg); err != nil {
		return nil, err
	}
	v := &validator{}
	v.dataDir(cfg.DataDir)
	v.runner(cfg.Runner)
	if cfg.Runner.Mode == RunnerEmbedded {
		v.add("runner.mode must be \"external\" for a runner host: with \"embedded\" the agent runs herdr-core itself")
	}
	v.logConfig(cfg.Log)
	if err := v.err(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// LoadHelpersDir reads runner.helpers_dir for `spaceman-agent install-helper`, which runs before the node has a
// configuration that the agent would accept, so it checks nothing else.
func LoadHelpersDir(path string, environ []string) (string, error) {
	cfg := DefaultAgent()
	if err := load(path, environ, AgentEnvPrefix, nonConfigAgentEnv, cfg); err != nil {
		return "", err
	}
	v := &validator{}
	v.helpersDir(cfg.Runner.HelpersDir)
	return cfg.Runner.HelpersDir, v.err()
}

// ParseTerminalSize reads a COLSxROWS terminal size (runner.terminal_size): 40-400 columns and 10-200 rows.
func ParseTerminalSize(s string) (cols, rows int, err error) {
	if _, err := fmt.Sscanf(s, "%dx%d", &cols, &rows); err != nil || fmt.Sprintf("%dx%d", cols, rows) != s {
		return 0, 0, fmt.Errorf("must be COLSxROWS, like 160x48 (got %q)", s)
	}
	if proto.CheckTerminalSize(cols, rows) != nil {
		return 0, 0, fmt.Errorf("must be %d-%d columns and %d-%d rows (got %s)", proto.TerminalMinCols, proto.TerminalMaxCols,
			proto.TerminalMinRows, proto.TerminalMaxRows, s)
	}
	return cols, rows, nil
}
