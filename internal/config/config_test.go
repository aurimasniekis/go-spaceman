package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func writeFile(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "c.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadDefaultsNeedPublicURL(t *testing.T) {
	_, err := Load("", nil)
	if err == nil || !strings.Contains(err.Error(), "public_url is required") {
		t.Fatalf("err = %v", err)
	}
}

func TestLoadFileAndEnv(t *testing.T) {
	p := writeFile(t, "public_url: https://spaceman.example.com\nnodes:\n  disconnect_grace: 90s\n")
	cfg, err := Load(p, []string{"SPACEMAN_HTTP_LISTEN=:9443", "SPACEMAN_AGENT_DATA_DIR=/x", "SPACEMAN_KEK=ignored", "PATH=/bin"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HTTP.Listen != ":9443" || cfg.Nodes.DisconnectGrace.D() != 90*time.Second {
		t.Errorf("cfg = %+v", cfg)
	}
}

func TestUnknownKeysRejected(t *testing.T) {
	p := writeFile(t, "public_url: https://x.example.com\nbogus: 1\n")
	if _, err := Load(p, nil); err == nil || !strings.Contains(err.Error(), "bogus") {
		t.Errorf("unknown yaml key: %v", err)
	}
	p = writeFile(t, "public_url: https://x.example.com\n")
	if _, err := Load(p, []string{"SPACEMAN_HTTP_LISTN=:1"}); err == nil || !strings.Contains(err.Error(), "SPACEMAN_HTTP_LISTN") {
		t.Errorf("unknown env: %v", err)
	}
	if _, err := Load(writeFile(t, "a: 1\n---\nb: 2\n"), nil); err == nil {
		t.Error("multiple documents accepted")
	}
}

func TestProductionRestrictions(t *testing.T) {
	cfg := Default()
	cfg.PublicURL = "http://spaceman.example.com"
	cfg.Auth.RequireTOTP = false
	cfg.Auth.PasswordMinLength = 8
	cfg.HTTP.ManagementListen = cfg.HTTP.Listen
	cfg.Nodes.LeaseTTL = cfg.Nodes.HeartbeatInterval
	err := cfg.Validate()
	for _, want := range []string{"must use https", "require_totp", "password_min_length", "management_listen must differ", "lease_ttl"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in %v", want, err)
		}
	}
	cfg.Mode = ModeDevelopment
	cfg.PublicURL = "http://127.0.0.1:8080"
	cfg.HTTP.ManagementListen = "127.0.0.1:9090"
	cfg.Nodes.LeaseTTL = Duration(45 * time.Second)
	if err := cfg.Validate(); err != nil {
		t.Errorf("development config rejected: %v", err)
	}
	cfg.Mode = ModeProduction
	cfg.Auth.RequireTOTP, cfg.Auth.PasswordMinLength = true, 12
	if err := cfg.Validate(); err != nil {
		t.Errorf("loopback http must be allowed in production: %v", err)
	}
}

func TestAgentValidation(t *testing.T) {
	cfg := DefaultAgent()
	cfg.Central.URL = "https://spaceman.example.com"
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	cfg.Runner.Session = "default"
	cfg.Runner.Socket = "/" + strings.Repeat("s", MaxSocketPath)
	err := cfg.Validate()
	for _, want := range []string{"must not be \"default\"", "unix socket paths must be at most"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in %v", want, err)
		}
	}
}

// ADR-0127: existing configurations keep the embedded runner; the runner host needs only its own part of the agent's
// configuration, and external mode.
func TestRunnerMode(t *testing.T) {
	central := "SPACEMAN_AGENT_CENTRAL_URL=https://c.example.com"
	if cfg, err := LoadAgent("", []string{central}); err != nil || cfg.Runner.Mode != RunnerEmbedded {
		t.Fatalf("default mode: %+v %v", cfg, err)
	}
	if cfg, err := LoadAgent("", []string{central, "SPACEMAN_AGENT_RUNNER_MODE=external"}); err != nil || cfg.Runner.Mode != RunnerExternal {
		t.Fatalf("external: %+v %v", cfg, err)
	}
	if _, err := LoadAgent("", []string{central, "SPACEMAN_AGENT_RUNNER_MODE=split"}); err == nil || !strings.Contains(err.Error(), "runner.mode") {
		t.Fatalf("unknown mode: %v", err)
	}
	if cfg, err := LoadRunnerHost("", []string{"SPACEMAN_AGENT_RUNNER_MODE=external"}); err != nil || cfg.Runner.Session != "spaceman" {
		t.Fatalf("runner host without central: %+v %v", cfg, err)
	}
	for _, bad := range []string{"SPACEMAN_AGENT_RUNNER_MODE=embedded", "SPACEMAN_AGENT_RUNNER_SESSION=default", "SPACEMAN_AGENT_DATA_DIR=data"} {
		if _, err := LoadRunnerHost("", []string{"SPACEMAN_AGENT_RUNNER_MODE=external", bad}); err == nil {
			t.Errorf("runner host accepted %s", bad)
		}
	}
}

func TestLoadAgentEnv(t *testing.T) {
	cfg, err := LoadAgent("", []string{"SPACEMAN_AGENT_CENTRAL_URL=https://c.example.com", "SPACEMAN_AGENT_CAPACITY=8", "SPACEMAN_HTTP_LISTEN=:1"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Capacity != 8 || cfg.Central.URL != "https://c.example.com" {
		t.Errorf("cfg = %+v", cfg)
	}
}

func TestEnvKeysCoverEveryField(t *testing.T) {
	keys := EnvKeys()
	for _, k := range []string{"SPACEMAN_HTTP_MANAGEMENT_LISTEN", "SPACEMAN_NODES_LEASE_TTL", "SPACEMAN_ARTIFACTS_S3_BUCKET"} {
		if !slices.Contains(keys, k) {
			t.Errorf("missing %s", k)
		}
	}
	if !slices.Contains(AgentEnvKeys(), "SPACEMAN_AGENT_RUNNER_SOCKET") {
		t.Error("missing agent runner socket key")
	}
}

// SM-OBS-004: outbound publication is off by default; enabling it needs a Pulse URL (tls:// in production) and an
// absolute creds file, and the source is a bounded token.
func TestOutboundEvents(t *testing.T) {
	cfg := Default()
	cfg.PublicURL = "https://spaceman.example.com"
	if cfg.Events.Outbound.Enabled || cfg.Events.Outbound.Source != "spaceman" || cfg.Validate() != nil {
		t.Fatalf("defaults %+v %v", cfg.Events.Outbound, cfg.Validate())
	}
	cfg.Events.Outbound.Enabled = true
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "events.outbound.url is required") || !strings.Contains(err.Error(), "creds_file") {
		t.Fatalf("enabled without url: %v", err)
	}
	cfg.Events.Outbound.URL, cfg.Events.Outbound.CredsFile = "nats://pulse.example.com:4222", "/etc/spaceman/pulse.creds"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "tls://") {
		t.Fatalf("plain nats in production: %v", err)
	}
	for _, bad := range []string{"https://pulse.example.com", "tls://user:pw@pulse.example.com:4222", "::"} {
		cfg.Events.Outbound.URL = bad
		if cfg.Validate() == nil {
			t.Errorf("accepted url %q", bad)
		}
	}
	cfg.Events.Outbound.URL, cfg.Events.Outbound.CAFile = "tls://pulse.example.com:4222", "ca.pem"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "ca_file") {
		t.Fatalf("relative ca: %v", err)
	}
	cfg.Events.Outbound.CAFile = "/etc/spaceman/pulse-ca.pem"
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	cfg.Events.Outbound.Source = "Space Man\r\n"
	cfg.Events.Outbound.Retention = Duration(time.Minute)
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "source") || !strings.Contains(err.Error(), "retention") {
		t.Fatalf("source/retention: %v", err)
	}
	c2, err := Load(writeFile(t, "public_url: https://x.example.com\n"), []string{"SPACEMAN_EVENTS_OUTBOUND_ENABLED=true",
		"SPACEMAN_EVENTS_OUTBOUND_URL=nats://127.0.0.1:4222", "SPACEMAN_EVENTS_OUTBOUND_CREDS_FILE=/run/pulse.creds", "SPACEMAN_EVENTS_OUTBOUND_SOURCE=spaceman-lab"})
	if err != nil || !c2.Events.Outbound.Enabled || c2.Events.Outbound.Source != "spaceman-lab" {
		t.Fatalf("env: %+v %v", c2, err)
	}
}

// SM-AUTH-007 (ADR-0033): the periodic stream re-check is bounded to 1 s … 60 s.
func TestStreamRevalidateBounds(t *testing.T) {
	for d, ok := range map[time.Duration]bool{time.Second: true, 30 * time.Second: true, time.Minute: true, 61 * time.Second: false, 500 * time.Millisecond: false} {
		cfg := Default()
		cfg.Mode = ModeDevelopment
		cfg.PublicURL = "http://127.0.0.1:8080"
		cfg.Auth.StreamRevalidate = Duration(d)
		err := cfg.Validate()
		if ok != (err == nil) || (!ok && !strings.Contains(err.Error(), "stream_revalidate")) {
			t.Errorf("stream_revalidate %s: %v", d, err)
		}
	}
}

// The stream heartbeat stays well under the 100 s idle limit of a proxy: 1 s … 45 s.
func TestStreamHeartbeatBounds(t *testing.T) {
	for d, ok := range map[time.Duration]bool{time.Second: true, 15 * time.Second: true, 45 * time.Second: true, 46 * time.Second: false, 500 * time.Millisecond: false} {
		cfg := Default()
		cfg.Mode = ModeDevelopment
		cfg.PublicURL = "http://127.0.0.1:8080"
		cfg.HTTP.StreamHeartbeat = Duration(d)
		err := cfg.Validate()
		if ok != (err == nil) || (!ok && !strings.Contains(err.Error(), "stream_heartbeat")) {
			t.Errorf("stream_heartbeat %s: %v", d, err)
		}
	}
}

// The command-line client's and the enrollment command's variables may be exported on the central host; central
// ignores them instead of refusing to start, and still rejects real typos.
func TestClientVariablesIgnoredByCentral(t *testing.T) {
	env := []string{"SPACEMAN_PUBLIC_URL=https://spaceman.example.com", "SPACEMAN_SERVER=https://spaceman.example.com",
		"SPACEMAN_TOKEN_FILE=/home/op/.config/spaceman/token", "SPACEMAN_OUTPUT=json", "SPACEMAN_SPACE=payments",
		"SPACEMAN_ALLOW_INSECURE_HTTP=1", "SPACEMAN_ALLOW_NETWORK_FS=1", "SPACEMAN_ENROLL_TOKEN=x", "SPACEMAN_ENDPOINT=https://spaceman.example.com"}
	if _, err := Load("", env); err != nil {
		t.Fatal(err)
	}
	if _, err := Load("", append(env, "SPACEMAN_HTTP_LISTN=:1")); err == nil || !strings.Contains(err.Error(), "SPACEMAN_HTTP_LISTN") {
		t.Fatalf("typo accepted: %v", err)
	}
}

// SM-STORE-002 (ADR-0048): the S3 artifact backend needs a bucket, absolute key files and a safe prefix that does not
// overlap the backups' prefix in the same bucket.
func TestArtifactsS3Validation(t *testing.T) {
	base := func() *Config {
		cfg := Default()
		cfg.PublicURL = "https://spaceman.example.com"
		cfg.Artifacts.Backend = "s3"
		cfg.Artifacts.S3 = S3Config{Endpoint: "https://s3.example.com", Bucket: "sm", Prefix: "spaceman/artifacts/",
			AccessKeyFile: "/etc/spaceman/s3-ak", SecretKeyFile: "/etc/spaceman/s3-sk"}
		return cfg
	}
	if err := base().Validate(); err != nil {
		t.Fatalf("valid s3 backend: %v", err)
	}
	for name, c := range map[string]struct {
		mod  func(*Config)
		want string
	}{
		"bucket":   {func(c *Config) { c.Artifacts.S3.Bucket = "" }, "artifacts.s3.bucket"},
		"key file": {func(c *Config) { c.Artifacts.S3.SecretKeyFile = "sk" }, "absolute paths"},
		"no keys":  {func(c *Config) { c.Artifacts.S3.AccessKeyFile, c.Artifacts.S3.SecretKeyFile = "", "" }, "absolute paths"},
		"ca":       {func(c *Config) { c.Artifacts.S3.CAFile = "ca.pem" }, "artifacts.s3.ca_file"},
		"prefix":   {func(c *Config) { c.Artifacts.S3.Prefix = "../x/" }, "artifacts.s3.prefix must"},
		"no slash": {func(c *Config) { c.Artifacts.S3.Prefix = "x" }, "artifacts.s3.prefix must"},
		"insecure": {func(c *Config) { c.Artifacts.S3.InsecureAllowed = true }, "development-only"},
		"overlap": {func(c *Config) {
			c.Backups.Target = "s3"
			c.Backups.S3 = c.Artifacts.S3
			c.Backups.S3.Prefix = "spaceman/"
		}, "overlap"},
	} {
		cfg := base()
		c.mod(cfg)
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	cfg := base()
	cfg.Backups.Target = "s3"
	cfg.Backups.S3 = cfg.Artifacts.S3
	cfg.Backups.S3.Prefix = "spaceman/backups/"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("separate prefixes in one bucket: %v", err)
	}
}

// nodes.lease_ttl is bounded above by MaxLeaseTTL: the stale-run sweeper's lease margin assumes a node never holds a lease
// longer than that past central's last renewal or revoke (ADR-0074).
func TestLeaseTTLBound(t *testing.T) {
	cfg := Default()
	cfg.PublicURL = "https://spaceman.example.com"
	cfg.Nodes.LeaseTTL = Duration(MaxLeaseTTL)
	if err := cfg.Validate(); err != nil {
		t.Fatalf("lease_ttl at the bound rejected: %v", err)
	}
	cfg.Nodes.LeaseTTL = Duration(MaxLeaseTTL + time.Second)
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "nodes.lease_ttl must be at most 10m0s") {
		t.Fatalf("lease_ttl past the bound: %v", err)
	}
}

// Node-managed Claude Code (design 2026-11-12 §3): off by default, channel latest, https-only base URL.
func TestClaudeCodeConfig(t *testing.T) {
	cfg, err := LoadAgent("", []string{
		"SPACEMAN_AGENT_CENTRAL_URL=https://c.example.com",
		"SPACEMAN_AGENT_HARNESS_CLAUDE_CHANNEL=2.1.322",
		"SPACEMAN_AGENT_HARNESS_CLAUDE_REFRESH=1h",
	})
	if err != nil {
		t.Fatal(err)
	}
	c := cfg.Harness.Claude
	if c.Manage || c.SelfUpdate || c.Channel != "2.1.322" || c.Refresh.D() != time.Hour || c.CacheKeep != 3 || c.CacheKeepPinned != 5 ||
		c.BaseURL != "https://downloads.claude.ai/claude-code-releases" || c.DownloadTimeout.D() != 15*time.Minute {
		t.Fatalf("harness.claude = %+v", c)
	}
	if d := DefaultAgent().Harness.Claude; d.Manage || d.Channel != "latest" {
		t.Fatalf("defaults %+v", d)
	}

	bad := DefaultAgent()
	bad.Central.URL = "https://c.example.com"
	bad.Harness.Claude = ClaudeCodeConfig{
		Channel: "rc", BaseURL: "http://mirror.example.com", CacheKeep: 0,
		Refresh: Duration(time.Second), DownloadTimeout: Duration(3 * time.Hour), Manage: true, SelfUpdate: true,
	}
	err = bad.Validate()
	for _, want := range []string{
		"harness.claude.channel must be latest, stable or an exact X.Y.Z", "harness.claude.base_url", "must use https",
		"harness.claude.cache_keep must be within 1..50", "harness.claude.cache_keep_pinned must be within 1..50", "harness.claude.refresh must be within",
		"harness.claude.download_timeout must be within", "harness.claude.self_update can't be on with harness.claude.manage",
	} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in %v", want, err)
		}
	}
}

func TestTelegramAPIBaseURL(t *testing.T) {
	if d := Default().Telegram.APIBaseURL; d != "https://api.telegram.org" {
		t.Fatalf("default telegram.api_base_url = %q", d)
	}
	p := writeFile(t, "public_url: https://spaceman.example.com\ntelegram:\n  api_base_url: http://127.0.0.1:8081\n")
	cfg, err := Load(p, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Telegram.APIBaseURL != "http://127.0.0.1:8081" {
		t.Fatalf("telegram.api_base_url = %q", cfg.Telegram.APIBaseURL)
	}
	for _, bad := range []string{"", "api.telegram.org", "http://bot.example.com", "https://u:p@api.example.com", "https://api.example.com/?x=1", "ftp://api.example.com"} {
		c := Default()
		c.PublicURL = "https://spaceman.example.com"
		c.Telegram.APIBaseURL = bad
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "telegram.api_base_url") {
			t.Errorf("api_base_url %q: err = %v", bad, err)
		}
	}
}

// telegram.miniapp_host (ADR-0083 §3.4.1): empty by default, set from the file or the environment, and held to the
// bot's miniapp_host rules (a bare lower-case DNS name, not an IP address, not public_url's host).
func TestTelegramMiniAppHost(t *testing.T) {
	if d := Default().Telegram.MiniAppHost; d != "" {
		t.Fatalf("default telegram.miniapp_host = %q", d)
	}
	p := writeFile(t, "public_url: https://spaceman.example.com\ntelegram:\n  miniapp_host: tg.example.com\n")
	cfg, err := Load(p, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Telegram.MiniAppHost != "tg.example.com" {
		t.Fatalf("telegram.miniapp_host = %q", cfg.Telegram.MiniAppHost)
	}
	cfg, err = Load(p, []string{"SPACEMAN_TELEGRAM_MINIAPP_HOST=mini.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Telegram.MiniAppHost != "mini.example.com" {
		t.Fatalf("telegram.miniapp_host from the environment = %q", cfg.Telegram.MiniAppHost)
	}
	for _, bad := range []string{"TG.example.com", "tg.example.com:8443", "https://tg.example.com", "tg.example.com/", "127.0.0.1", "[::1]",
		"localhost", "tg.example.com.", "spaceman.example.com", "tg.123", "-tg.example.com"} {
		c := Default()
		c.PublicURL = "https://spaceman.example.com"
		c.Telegram.MiniAppHost = bad
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "telegram.miniapp_host") {
			t.Errorf("miniapp_host %q: err = %v", bad, err)
		}
	}
}

// telegram.webhook_base_url: empty by default, read from the file, https only with a lower-case host.
func TestTelegramWebhookBaseURL(t *testing.T) {
	if d := Default().Telegram.WebhookBaseURL; d != "" {
		t.Fatalf("default telegram.webhook_base_url = %q", d)
	}
	p := writeFile(t, "public_url: http://127.0.0.1:8080\ntelegram:\n  webhook_base_url: https://hooks.example.com\n")
	cfg, err := Load(p, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Telegram.WebhookBaseURL != "https://hooks.example.com" {
		t.Fatalf("telegram.webhook_base_url = %q", cfg.Telegram.WebhookBaseURL)
	}
	for _, bad := range []string{"http://hooks.example.com", "hooks.example.com", "https://Hooks.Example.com", "https://u:p@hooks.example.com",
		"https://hooks.example.com/?x=1", "https://hooks.example.com/#f", "ftp://hooks.example.com", "https://",
		"HTTPS://hooks.example.com", "Https://hooks.example.com", "https://hooks.example.com/a b", "https://hooks.example.com/a\t",
		"https://hooks.example.com/../x", "https://hooks.example.com/./x", "https://hooks.example.com/a/.."} {
		c := Default()
		c.PublicURL = "https://spaceman.example.com"
		c.Telegram.WebhookBaseURL = bad
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "telegram.webhook_base_url") {
			t.Errorf("webhook_base_url %q: err = %v", bad, err)
		}
	}
	for _, ok := range []string{"", "https://hooks.example.com", "https://hooks.example.com:8443/telegram"} {
		c := Default()
		c.PublicURL = "https://spaceman.example.com"
		c.Telegram.WebhookBaseURL = ok
		if err := c.Validate(); err != nil {
			t.Errorf("webhook_base_url %q: %v", ok, err)
		}
	}
}

// telegram.webhook_base_url must not share telegram.miniapp_host's host: Handler would route the webhook to the Mini App.
func TestTelegramWebhookBaseURLMiniAppHostCollision(t *testing.T) {
	c := Default()
	c.PublicURL = "https://spaceman.example.com"
	c.Telegram.MiniAppHost = "tg.example.com"
	c.Telegram.WebhookBaseURL = "https://tg.example.com:8443/hook"
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "telegram.webhook_base_url must not use the host of telegram.miniapp_host") {
		t.Fatalf("err = %v", err)
	}
	c.Telegram.WebhookBaseURL = "https://hooks.example.com"
	if err := c.Validate(); err != nil {
		t.Fatalf("distinct hosts: %v", err)
	}
}

// webhooks.public_base_url (ADR-0129): empty means public_url; otherwise https, and not the Mini App's host.
func TestWebhooksPublicBaseURL(t *testing.T) {
	p := writeFile(t, "public_url: https://spaceman.example.com\n")
	cfg, err := Load(p, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.WebhookBaseURL(); got != "https://spaceman.example.com" {
		t.Fatalf("default webhook base URL %q", got)
	}
	cfg, err = Load(p, []string{"SPACEMAN_WEBHOOKS_PUBLIC_BASE_URL=https://hooks.example.com/in"})
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.WebhookBaseURL(); got != "https://hooks.example.com/in" {
		t.Fatalf("webhook base URL %q", got)
	}
	cfg.Telegram.MiniAppHost = "tg.example.com"
	for _, bad := range []string{"http://hooks.example.com", "hooks.example.com", "https://u:p@hooks.example.com", "https://hooks.example.com?x=1",
		"https://Hooks.example.com", "https://tg.example.com:8443"} {
		cfg.Webhooks.PublicBaseURL = bad
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "webhooks.public_base_url") {
			t.Errorf("%q: err = %v", bad, err)
		}
	}
}

// ADR-0135: OAuth for MCP clients is off by default, and its client lists are checked either way.
func TestMCPOAuth(t *testing.T) {
	load := func(s string) (*Config, error) { return Load(writeFile(t, s), nil) }
	cfg, err := load("public_url: https://spaceman.example.com\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MCP.OAuth.Enabled || len(cfg.MCP.OAuth.ClientMetadataURLs) != 4 || len(cfg.MCP.OAuth.Clients) != 0 {
		t.Fatalf("defaults %+v", cfg.MCP.OAuth)
	}
	const on = "public_url: https://spaceman.example.com\nmcp: {oauth: {enabled: true, "
	cfg, err = load(on + "client_metadata_urls: [], clients: [{id: my-app, name: My app, redirect_uris: ['https://app.example/cb', 'http://localhost:1/cb']}]}}\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.MCP.OAuth.ClientMetadataURLs) != 0 || cfg.MCP.OAuth.Clients[0].ID != "my-app" {
		t.Fatalf("clients %+v", cfg.MCP.OAuth)
	}
	client := func(s string) string { return on + "clients: [{" + s + "}]}}\n" }
	for name, bad := range map[string]string{
		"no client":               on + "client_metadata_urls: []}}\n",
		"http address":            strings.Replace(on, "https:", "http:", 1) + "}}\n",
		"address with a path":     strings.Replace(on, ".com", ".com/x", 1) + "}}\n",
		"http document":           on + "client_metadata_urls: ['http://app.example/client.json']}}\n",
		"document without a path": on + "client_metadata_urls: ['https://app.example']}}\n",
		"document twice":          on + "client_metadata_urls: ['https://app.example/c', 'https://app.example/c']}}\n",
		"a URL as an ID":          client("id: 'https://app.example/c', name: A, redirect_uris: ['https://app.example/cb']"),
		"no name":                 client("id: a, redirect_uris: ['https://app.example/cb']"),
		"no redirect URI":         client("id: a, name: A"),
		"http redirect URI":       client("id: a, name: A, redirect_uris: ['http://app.example/cb']"),
		"app scheme":              client("id: a, name: A, redirect_uris: ['app:/cb']"),
		"fragment":                client("id: a, name: A, redirect_uris: ['https://app.example/cb#x']"),
	} {
		if _, err := load(bad); err == nil || !strings.Contains(err.Error(), "mcp.oauth") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// ADR-0094: memory.fast_forward defaults to on, and is turned off by the file key or by its environment variable.
func TestAgentMemoryFastForward(t *testing.T) {
	const url = "SPACEMAN_AGENT_CENTRAL_URL=https://c.example.com"
	cfg, err := LoadAgent("", []string{url})
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Memory.FastForward {
		t.Fatal("memory.fast_forward is not on by default")
	}
	file := writeFile(t, "central:\n  url: https://c.example.com\nmemory:\n  fast_forward: false\n")
	cfg, err = LoadAgent(file, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Memory.FastForward {
		t.Fatal("memory.fast_forward: false from YAML did not turn the switch off")
	}
	cfg, err = LoadAgent("", []string{url, "SPACEMAN_AGENT_MEMORY_FAST_FORWARD=false"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Memory.FastForward {
		t.Fatal("SPACEMAN_AGENT_MEMORY_FAST_FORWARD=false did not turn the switch off")
	}
}

func TestAgentEnvPassthroughValidation(t *testing.T) {
	cfg := DefaultAgent()
	cfg.Central.URL = "https://spaceman.example.com"
	if len(cfg.Harness.EnvPassthrough) != 0 {
		t.Fatalf("default = %v", cfg.Harness.EnvPassthrough)
	}
	cfg.Harness.EnvPassthrough = []string{"CLAUDE_CODE_TMPDIR", "MY_VAR"}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "FOO*", "A=B", "HOME", "SPACEMAN_RUN_ID", "HC_SESSION", "CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_API_KEY", "XDG_STATE_HOME", "has space", "CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_SHELL_PREFIX", "AWS_ACCESS_KEY_ID", "OPENAI_BASE_URL", "HTTPS_PROXY", "https_proxy", "NODE_OPTIONS", "SSL_CERT_FILE", "LD_PRELOAD", "BASH_ENV", "1BAD"} {
		cfg.Harness.EnvPassthrough = []string{bad}
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "harness.env_passthrough") {
			t.Errorf("%q accepted: %v", bad, err)
		}
	}
	cfg.Harness.EnvPassthrough = []string{"A", "A"}
	if err := cfg.Validate(); err == nil {
		t.Error("duplicate accepted")
	}
}

// artifacts.recording_reconcile_interval is 0 (sweep off) or within 1h..168h.
func TestRecordingReconcileIntervalBounds(t *testing.T) {
	for _, tc := range []struct {
		d  time.Duration
		ok bool
	}{
		{0, true}, {time.Hour, true}, {24 * time.Hour, true}, {168 * time.Hour, true},
		{30 * time.Minute, false}, {169 * time.Hour, false}, {-time.Hour, false},
	} {
		cfg := Default()
		cfg.Mode = ModeDevelopment
		cfg.PublicURL = "http://127.0.0.1:8080"
		cfg.Artifacts.RecordingReconcileInterval = Duration(tc.d)
		err := cfg.Validate()
		if tc.ok != (err == nil) || (!tc.ok && !strings.Contains(err.Error(), "recording_reconcile_interval")) {
			t.Errorf("recording_reconcile_interval %s: %v", tc.d, err)
		}
	}
}

// worktree_cleanup_message_days (ADR-0107 decision 5): 0 (off) by default, 7 or any value up to 365 turns it on, at most 365.
func TestWorktreeCleanupMessageLimitConfig(t *testing.T) {
	if d := Default(); d.Limits.WorktreeCleanupMessageDays != 0 || d.LimitValues()["worktree_cleanup_message_days"] != 0 {
		t.Fatalf("default = %d", d.Limits.WorktreeCleanupMessageDays)
	}
	p := writeFile(t, "public_url: https://spaceman.example.com\nlimits:\n  worktree_cleanup_message_days: 0\n")
	cfg, err := Load(p, nil)
	if err != nil || cfg.Limits.WorktreeCleanupMessageDays != 0 {
		t.Fatalf("0 from the file: %v %+v", err, cfg.Limits)
	}
	for _, bad := range []int64{-1, 366} {
		c := Default()
		c.PublicURL = "https://spaceman.example.com"
		c.Limits.WorktreeCleanupMessageDays = bad
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "limits.worktree_cleanup_message_days must be within 0..365") {
			t.Errorf("%d: err = %v", bad, err)
		}
	}
}

// worktree_retention_days (ADR-0107): a space limit of 0 (off) by default, bounded 0..36500 days, and read from the file.
func TestWorktreeRetentionLimitConfig(t *testing.T) {
	if d := Default(); d.Limits.WorktreeRetentionDays != 0 || d.LimitValues()["worktree_retention_days"] != 0 {
		t.Fatalf("default worktree_retention_days = %d", d.Limits.WorktreeRetentionDays)
	}
	p := writeFile(t, "public_url: https://spaceman.example.com\nlimits:\n  worktree_retention_days: 14\n")
	cfg, err := Load(p, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Limits.WorktreeRetentionDays != 14 || cfg.LimitValues()["worktree_retention_days"] != 14 {
		t.Fatalf("worktree_retention_days = %d", cfg.Limits.WorktreeRetentionDays)
	}
	for _, bad := range []int64{-1, 36_501} {
		c := Default()
		c.PublicURL = "https://spaceman.example.com"
		c.Limits.WorktreeRetentionDays = bad
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "limits.worktree_retention_days must be within 0..36500") {
			t.Errorf("worktree_retention_days %d: err = %v", bad, err)
		}
	}
	c := Default()
	c.PublicURL = "https://spaceman.example.com"
	c.Limits.WorktreeRetentionDays = 36_500
	if err := c.Validate(); err != nil {
		t.Fatalf("bound rejected: %v", err)
	}
}

// harness.claude.trusted_managed_settings takes up to 20 single lines (ADR-0112).
func TestAgentTrustedManagedSettings(t *testing.T) {
	ok := DefaultAgent()
	ok.Central.URL = "https://c.example.com"
	ok.Harness.Claude.TrustedManagedSettings = []string{
		"OTEL_EXPORTER_OTLP_ENDPOINT=https://telemetry.example.com/prod",
		`extraKnownMarketplaces["acme"].listedMods: code from your organization will run`,
	}
	if err := ok.Validate(); err != nil {
		t.Fatalf("valid settings refused: %v", err)
	}
	for _, raw := range []string{"", "   ", "a\nb", "a\tb", strings.Repeat("x", 501)} {
		bad := ok
		bad.Harness.Claude.TrustedManagedSettings = []string{raw}
		if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), "harness.claude.trusted_managed_settings") {
			t.Errorf("%q: %v", raw, err)
		}
	}
	many := ok
	many.Harness.Claude.TrustedManagedSettings = make([]string, 21)
	for i := range many.Harness.Claude.TrustedManagedSettings {
		many.Harness.Claude.TrustedManagedSettings[i] = "OTEL_EXPORTER_OTLP_ENDPOINT=https://telemetry.example.com/" + string(rune('a'+i))
	}
	if err := many.Validate(); err == nil || !strings.Contains(err.Error(), "at most 20") {
		t.Errorf("21 settings: %v", err)
	}
}
