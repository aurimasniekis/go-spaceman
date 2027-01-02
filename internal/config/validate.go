package config

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/aurimasniekis/go-spaceman/internal/harness"
	"github.com/aurimasniekis/go-spaceman/internal/harness/dist"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/telegram/botapi"
	"github.com/aurimasniekis/go-spaceman/internal/telegram/tghost"
)

// ValidationError aggregates every configuration problem found.
type ValidationError struct{ Problems []string }

func (e *ValidationError) Error() string {
	return "invalid configuration:\n  - " + strings.Join(e.Problems, "\n  - ")
}

// Validate checks the central configuration, including production-mode restrictions.
func (c *Config) Validate() error {
	v := &validator{}
	v.mode(c.Mode)
	prod := c.IsProduction()
	if !filepath.IsAbs(c.DataDir) {
		v.add("data_dir must be an absolute path")
	}
	v.publicURL("public_url", c.PublicURL, prod)
	switch c.KEK.Source {
	case "file":
		if prod && !filepath.IsAbs(c.KEK.File) {
			v.add("kek.file must be an absolute path in production")
		}
	case "env":
	default:
		v.add("kek.source must be \"file\" or \"env\", got %q", c.KEK.Source)
	}
	v.listen("http.listen", c.HTTP.Listen)
	if c.HTTP.ManagementListen != "" {
		v.listen("http.management_listen", c.HTTP.ManagementListen)
		if c.HTTP.ManagementListen == c.HTTP.Listen {
			v.add("http.management_listen must differ from http.listen (SM-OBS-002)")
		}
	}
	if (c.HTTP.TLSCertFile == "") != (c.HTTP.TLSKeyFile == "") {
		v.add("http.tls_cert_file and http.tls_key_file must be set together")
	}
	for _, p := range c.HTTP.TrustedProxies {
		v.prefix("http.trusted_proxies", p)
	}
	v.positive64("http.max_body_bytes", c.HTTP.MaxBodyBytes)
	v.positive64("http.max_upload_bytes", c.HTTP.MaxUploadBytes)
	v.durationRange("http.write_idle_timeout", c.HTTP.WriteIdleTimeout, time.Second, 10*time.Minute)
	v.durationRange("http.stream_heartbeat", c.HTTP.StreamHeartbeat, time.Second, 45*time.Second)
	if c.HTTP.CatchUpConcurrency < 1 || c.HTTP.CatchUpConcurrency > 256 {
		v.add("http.catch_up_concurrency must be within 1..256, got %d", c.HTTP.CatchUpConcurrency)
	}
	v.durationRange("http.catch_up_wait", c.HTTP.CatchUpWait, 0, time.Minute)
	v.durationRange("http.read_idle_timeout", c.HTTP.ReadIdleTimeout, time.Second, 10*time.Minute)
	v.durationRange("http.idle_timeout", c.HTTP.IdleTimeout, time.Second, time.Hour)
	v.logConfig(c.Log)

	v.durationRange("auth.session_idle", c.Auth.SessionIdle, time.Minute, 24*time.Hour)
	v.durationRange("auth.session_absolute", c.Auth.SessionAbsolute, c.Auth.SessionIdle.D(), 30*24*time.Hour)
	v.durationRange("auth.reauth_window", c.Auth.ReauthWindow, time.Minute, time.Hour)
	v.durationRange("auth.stream_revalidate", c.Auth.StreamRevalidate, time.Second, time.Minute)
	if c.Auth.PasswordMinLength < 12 && prod {
		v.add("auth.password_min_length must be at least 12 in production")
	}
	if !c.Auth.RequireTOTP && prod {
		v.add("auth.require_totp may only be disabled in development mode")
	}

	v.durationRange("nodes.heartbeat_interval", c.Nodes.HeartbeatInterval, time.Second, time.Minute)
	if c.Nodes.LeaseTTL.D() < 3*c.Nodes.HeartbeatInterval.D() {
		v.add("nodes.lease_ttl must be at least 3× nodes.heartbeat_interval so one missed heartbeat does not expire leases")
	}
	if c.Nodes.LeaseTTL.D() > MaxLeaseTTL {
		v.add("nodes.lease_ttl must be at most %s: a node holds a lease that long after central last renewed or revoked it", MaxLeaseTTL)
	}
	v.durationRange("nodes.disconnect_grace", c.Nodes.DisconnectGrace, 0, time.Hour)
	v.durationRange("nodes.enrollment_ttl", c.Nodes.EnrollmentTTL, time.Minute, 30*24*time.Hour)
	v.durationRange("nodes.command_timeout", c.Nodes.CommandTimeout, time.Second, 10*time.Minute)
	v.durationRange("nodes.offline_event_grace", c.Nodes.OfflineEventGrace, time.Second, 24*time.Hour)

	switch c.Harness.MaxPermissionMode {
	case "plan", "default", "dontAsk", "acceptEdits", "auto", "bypassPermissions":
	default:
		v.add("harness.max_permission_mode must be plan, default, dontAsk, acceptEdits, auto or bypassPermissions, got %q", c.Harness.MaxPermissionMode)
	}

	switch c.Artifacts.Backend {
	case "local":
		if c.Artifacts.LocalDir != "" && !filepath.IsAbs(c.Artifacts.LocalDir) {
			v.add("artifacts.local_dir must be an absolute path")
		}
	case "s3":
		s := c.Artifacts.S3
		if s.Bucket == "" || s.Endpoint == "" {
			v.add("artifacts.s3.bucket and artifacts.s3.endpoint are required for the s3 backend")
		}
		if !filepath.IsAbs(s.AccessKeyFile) || !filepath.IsAbs(s.SecretKeyFile) {
			v.add("artifacts.s3.access_key_file and artifacts.s3.secret_key_file must be absolute paths")
		}
		if s.CAFile != "" && !filepath.IsAbs(s.CAFile) {
			v.add("artifacts.s3.ca_file must be an absolute path")
		}
		if !validS3Prefix(s.Prefix) {
			v.add("artifacts.s3.prefix must be empty or like spaceman/artifacts/ (letters, digits, - _ . /; ends with a slash)")
		}
		if s.InsecureAllowed && prod {
			v.add("artifacts.s3.insecure_allowed is development-only")
		}
		if b := c.Backups.S3; c.Backups.Target == "s3" && b.Bucket == s.Bucket && b.Endpoint == s.Endpoint &&
			(strings.HasPrefix(b.Prefix, s.Prefix) || strings.HasPrefix(s.Prefix, b.Prefix)) {
			v.add("artifacts.s3.prefix and backups.s3.prefix overlap in the same bucket: give each its own prefix")
		}
	default:
		v.add("artifacts.backend must be \"local\" or \"s3\", got %q", c.Artifacts.Backend)
	}
	if d := c.Artifacts.RecordingReconcileInterval.D(); d != 0 {
		v.durationRange("artifacts.recording_reconcile_interval", c.Artifacts.RecordingReconcileInterval, time.Hour, 168*time.Hour)
	}
	v.outbound(c.Events.Outbound, prod)
	v.backups(c.Backups, prod)
	v.limits(c)
	if a := c.Retention.AuditDays; a != 0 && (a < 30 || a > 36_500) {
		v.add("retention.audit_days must be 0 (keep forever) or within 30..36500, got %d", a)
	}
	v.durationRange("shutdown.timeout", c.Shutdown.Timeout, time.Second, 10*time.Minute)
	if _, err := botapi.ParseBaseURL(c.Telegram.APIBaseURL); err != nil {
		v.add("telegram.api_base_url %v", err)
	}
	if err := checkWebhookBaseURL(c.Telegram.WebhookBaseURL); err != nil {
		v.add("telegram.webhook_base_url %v", err)
	}
	if err := checkWebhookBaseURL(c.Webhooks.PublicBaseURL); err != nil {
		v.add("webhooks.public_base_url %v", err)
	}
	if err := tghost.Check(c.Telegram.MiniAppHost, c.PublicURL); err != nil {
		v.add("telegram.miniapp_host %v", err)
	}
	for _, w := range []struct{ name, url string }{{"telegram.webhook_base_url", c.Telegram.WebhookBaseURL}, {"webhooks.public_base_url", c.Webhooks.PublicBaseURL}} {
		h := c.Telegram.MiniAppHost
		if h == "" || w.url == "" {
			continue
		}
		if u, err := url.Parse(w.url); err == nil && strings.EqualFold(strings.TrimSuffix(u.Hostname(), "."), h) {
			v.add("%s must not use the host of telegram.miniapp_host (%s): central would route the webhook to the Mini App, which answers 404", w.name, h)
		}
	}
	v.mcpOAuth(c)
	return v.err()
}

// mcpOAuth validates mcp.oauth (ADR-0135). The lists are checked even while it is off.
func (v *validator) mcpOAuth(c *Config) {
	o := c.MCP.OAuth
	seen := map[string]bool{}
	for _, raw := range o.ClientMetadataURLs {
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || strings.Trim(u.Path, "/") == "" || strings.ContainsAny(raw, "?# \\") {
			v.add("mcp.oauth.client_metadata_urls must be https URLs with a path and no credentials, query or fragment, got %q", raw)
		}
		if seen[raw] {
			v.add("mcp.oauth.client_metadata_urls lists %q twice", raw)
		}
		seen[raw] = true
	}
	for i, cl := range o.Clients {
		name := strings.TrimSpace(cl.Name)
		switch {
		case !reMCPClientID.MatchString(cl.ID):
			v.add("mcp.oauth.clients[%d].id must match %s, got %q", i, reMCPClientID, cl.ID)
		case seen[cl.ID]:
			v.add("mcp.oauth.clients has the id %q twice", cl.ID)
		}
		seen[cl.ID] = true
		if name == "" || utf8.RuneCountInString(name) > 100 || strings.ContainsFunc(name, unicode.IsControl) {
			v.add("mcp.oauth.clients[%d].name must be 1-100 characters without control characters", i)
		}
		if len(cl.RedirectURIs) == 0 {
			v.add("mcp.oauth.clients[%d].redirect_uris needs at least one URI", i)
		}
		for _, raw := range cl.RedirectURIs {
			u, err := url.Parse(raw)
			if err != nil || u.Host == "" || u.User != nil || strings.Contains(raw, "#") ||
				(u.Scheme != "https" && (u.Scheme != "http" || !slices.Contains([]string{"localhost", "127.0.0.1", "::1"}, u.Hostname()))) {
				v.add("mcp.oauth.clients[%d].redirect_uris must be https, or http on localhost, 127.0.0.1 or [::1], without credentials or a fragment, got %q", i, raw)
			}
		}
	}
	if !o.Enabled {
		return
	}
	// The address is the identity of the authorization server and part of every connection.
	if u, err := url.Parse(c.PublicURL); err != nil || strings.Trim(u.Path, "/") != "" || (u.Scheme != "https" && !isLoopback(u.Hostname())) {
		v.add("mcp.oauth.enabled needs a public_url without a path, over https (http only on localhost)")
	}
	if len(o.ClientMetadataURLs)+len(o.Clients) == 0 {
		v.add("mcp.oauth.enabled needs a client in client_metadata_urls or clients")
	}
}

// reMCPClientID bounds the ID of an OAuth client entered by hand.
var reMCPClientID = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// reSource bounds events.outbound.source: it is sent as ce-source and as a header value.
var reSource = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

func (v *validator) outbound(o OutboundConfig, prod bool) {
	if !reSource.MatchString(o.Source) {
		v.add("events.outbound.source must match %s, got %q", reSource, o.Source)
	}
	v.durationRange("events.outbound.retention", o.Retention, time.Hour, 90*24*time.Hour)
	if !o.Enabled {
		return
	}
	u, err := url.Parse(o.URL)
	switch {
	case o.URL == "":
		v.add("events.outbound.url is required when events.outbound.enabled is true")
	case err != nil || u.Host == "" || (u.Scheme != "nats" && u.Scheme != "tls"):
		v.add("events.outbound.url must be nats://host:port or tls://host:port, got %q", o.URL)
	case u.User != nil:
		v.add("events.outbound.url must not contain credentials; use events.outbound.creds_file")
	case prod && u.Scheme != "tls" && !isLoopback(u.Hostname()):
		v.add("events.outbound.url must use tls:// in production")
	}
	if !filepath.IsAbs(o.CredsFile) {
		v.add("events.outbound.creds_file must be an absolute path when events.outbound.enabled is true")
	}
	if o.CAFile != "" && !filepath.IsAbs(o.CAFile) {
		v.add("events.outbound.ca_file must be an absolute path")
	}
}

func (v *validator) backups(b BackupsConfig, prod bool) {
	v.durationRange("backups.interval", b.Interval, 15*time.Minute, 7*24*time.Hour)
	if b.KeepLast < 1 || b.KeepLast > 1000 {
		v.add("backups.keep_last must be within 1..1000, got %d", b.KeepLast)
	}
	v.durationRange("backups.stall_timeout", b.StallTimeout, time.Minute, 24*time.Hour)
	v.durationRange("backups.max_duration", b.MaxDuration, 10*time.Minute, 72*time.Hour)
	if b.MaxAge != 0 && b.MaxAge.D() < b.Interval.D() {
		v.add("backups.max_age must be 0 (no age limit) or at least backups.interval")
	}
	switch b.Target {
	case "local":
		if b.LocalDir != "" && !filepath.IsAbs(b.LocalDir) {
			v.add("backups.local_dir must be an absolute path")
		}
	case "s3":
		s := b.S3
		if s.Bucket == "" || s.Endpoint == "" {
			v.add("backups.s3.bucket and backups.s3.endpoint are required for the s3 target")
		}
		if !filepath.IsAbs(s.AccessKeyFile) || !filepath.IsAbs(s.SecretKeyFile) {
			v.add("backups.s3.access_key_file and backups.s3.secret_key_file must be absolute paths")
		}
		if s.CAFile != "" && !filepath.IsAbs(s.CAFile) {
			v.add("backups.s3.ca_file must be an absolute path")
		}
		if s.InsecureAllowed && prod {
			v.add("backups.s3.insecure_allowed is development-only")
		}
	default:
		v.add("backups.target must be \"local\" or \"s3\", got %q", b.Target)
	}
}

var reS3Prefix = regexp.MustCompile(`^([A-Za-z0-9._-]+/)*$`)

// validS3Prefix accepts "" or a slash-terminated prefix of safe segments (no . or .. segments).
func validS3Prefix(p string) bool {
	if len(p) > 256 || !reS3Prefix.MatchString(p) {
		return false
	}
	for _, part := range strings.Split(strings.TrimSuffix(p, "/"), "/") {
		if part == "." || part == ".." {
			return false
		}
	}
	return true
}

// LimitRanges are the bounds of every limit in the limits model, keyed by its limits.* key: installation defaults and
// space overrides are both checked against them (ADR-0036). 0 is allowed only where the lower bound is 0 ("no limit").
var LimitRanges = map[string][2]int64{
	"max_concurrent_runs":       {1, 256},
	"max_top_level_tasks":       {1, 20},
	"max_kb_sessions":           {1, 64},
	"support_depth":             {1, 3},
	"max_human_pending":         {1, 5000},
	"max_human_pending_per_run": {1, 500},
	"max_tool_calls_per_run":    {0, 1_000_000},
	"ingest_per_minute":         {1, 60_000},
	"event_depth":               {1, 64},
	"task_deadline_minutes":     {0, 43_200},
	"storage_quota_bytes":       {1 << 20, 1 << 40},
	"budget_tokens_24h":         {0, 1 << 40},
	"budget_cost_cents_24h":     {0, 100_000_000},
	"budget_tokens_per_run":     {0, 1 << 40},
	"budget_warn_percent":       {1, 100},
	// Retention periods in days (0: keep) and storage bounds (ADR-0045).
	"retention_recordings_days":    {0, 36_500},
	"retention_transcripts_days":   {0, 36_500},
	"retention_attachments_days":   {0, 36_500},
	"retention_human_actions_days": {0, 36_500},
	// Worktree pruning period in days (ADR-0107): 0 never prunes, the default.
	"worktree_retention_days": {0, 36_500},
	// Days between the messages asking control to tidy its worktrees (ADR-0107 decision 5): 0 never sends them.
	"worktree_cleanup_message_days": {0, 365},
	"recording_quota_bytes":         {1 << 20, 64 << 30},
	"export_max_bytes":              {1 << 20, 64 << 30},
	// Control lifecycle (ADR-0056): a switch (0 off, 1 on) and minutes (0: never).
	"control_autostart":         {0, 1},
	"control_idle_stop_minutes": {0, 10_080},
	// Control watchdog (ADR-0099): minutes (0: off), unanswered nudges (0: never escalate) and a switch.
	"control_watchdog_minutes": {0, 1440},
	"control_watchdog_nudges":  {0, 20},
	"control_watchdog_restart": {0, 1},
	// Notices while working (ADR-0110): a switch.
	"notice_while_working": {0, 1},
	// Worker start watchdog: minutes a worker's program may go without connecting to SpaceMan before control is told (0: off).
	"worker_start_watchdog_minutes": {0, 1440},
	// Worker hand-back watchdog: minutes an idle worker may keep its task running before it is reminded (0: off).
	"worker_idle_watchdog_minutes": {0, 1440},
	// Worker auto-stop: minutes a handed-back worker may sit idle before it is stopped (0: never).
	"worker_stop_after_handback_minutes": {0, 1440},
	// A new run's terminal size (ADR-0075): 0 is the node's runner.terminal_size; otherwise the terminal size bounds
	// (TerminalLimitFloor).
	"terminal_cols": {0, proto.TerminalMaxCols},
	"terminal_rows": {0, proto.TerminalMaxRows},
	// Usage limits (ADR-0079): a switch, and minutes a limited run is kept alive (at most a day: Claude Code's own
	// auto-continue never arms for longer waits).
	"usage_limit_failover":               {0, 1},
	"usage_limit_keep_alive_max_minutes": {1, 1440},
	// Hours a parked worker waits before its task is released (at most 30 days).
	"usage_limit_max_wait_hours": {1, 720},
	// Hours a hold's reset must be away for the space's people to be told (0: never).
	"usage_limit_notify_after_hours": {0, 720},
	// Account switching (ADR-0090): minutes of a near reset that a run waits for, and switches per instance per day.
	"usage_limit_wait_if_reset_within": {0, 1440},
	"usage_limit_switch_max_per_day":   {0, 50},
	// Launch-time headroom gate (ADR-0090): the percentage of every known window a new run needs free (0: off).
	"usage_limit_min_headroom_percent": {0, 100},
	// Switch back to the original account after its reset (ADR-0105).
	"usage_limit_switch_back": {0, 1},
	// Minutes a run idles at a transient API error before its retry prompt (ADR-0111; 0: never).
	"usage_limit_failure_retry_after_minutes": {0, 240},
	// Event waits (ADR-0123 §8).
	"event_wait_max_minutes":   {1, 10080},
	"event_waits_per_instance": {1, 100},
	"event_waits_per_space":    {1, 1000},
}

// TerminalLimitFloor is the smallest value other than 0 that the terminal_cols and terminal_rows limits accept.
var TerminalLimitFloor = map[string]int64{"terminal_cols": proto.TerminalMinCols, "terminal_rows": proto.TerminalMinRows}

// LimitValues returns the installation default of every limit, keyed like LimitRanges.
func (c *Config) LimitValues() map[string]int64 {
	l := c.Limits
	return map[string]int64{"max_concurrent_runs": l.MaxConcurrentRuns, "max_top_level_tasks": l.MaxTopLevelTasks,
		"max_kb_sessions": l.MaxKBSessions, "support_depth": l.SupportDepth, "max_human_pending": l.MaxHumanPending,
		"max_human_pending_per_run": l.MaxHumanPendingPerRun, "max_tool_calls_per_run": l.MaxToolCallsPerRun,
		"ingest_per_minute": l.IngestPerMinute, "event_depth": l.EventDepth, "task_deadline_minutes": l.TaskDeadlineMinutes,
		"storage_quota_bytes": c.Artifacts.SpaceQuotaBytes, "budget_tokens_24h": l.BudgetTokens24h,
		"budget_cost_cents_24h": l.BudgetCostCents24h, "budget_tokens_per_run": l.BudgetTokensPerRun, "budget_warn_percent": l.BudgetWarnPercent,
		"retention_recordings_days": l.RetentionRecordingsDays, "retention_transcripts_days": l.RetentionTranscriptsDays,
		"retention_attachments_days": l.RetentionAttachmentsDays, "retention_human_actions_days": l.RetentionHumanActionsDays,
		"worktree_retention_days": l.WorktreeRetentionDays, "worktree_cleanup_message_days": l.WorktreeCleanupMessageDays,
		"recording_quota_bytes": l.RecordingQuotaBytes, "export_max_bytes": l.ExportMaxBytes,
		"control_autostart": l.ControlAutostart, "control_idle_stop_minutes": l.ControlIdleStopMinutes,
		"control_watchdog_minutes": l.ControlWatchdogMinutes, "control_watchdog_nudges": l.ControlWatchdogNudges,
		"control_watchdog_restart": l.ControlWatchdogRestart, "notice_while_working": l.NoticeWhileWorking, "worker_start_watchdog_minutes": l.WorkerStartWatchdogMinutes,
		"worker_idle_watchdog_minutes": l.WorkerIdleWatchdogMinutes, "worker_stop_after_handback_minutes": l.WorkerStopAfterHandbackMinutes, "terminal_cols": l.TerminalCols, "terminal_rows": l.TerminalRows,
		"usage_limit_failover": l.UsageLimitFailover, "usage_limit_keep_alive_max_minutes": l.UsageLimitKeepAliveMaxMinutes,
		"usage_limit_max_wait_hours": l.UsageLimitMaxWaitHours, "usage_limit_notify_after_hours": l.UsageLimitNotifyAfterHours,
		"usage_limit_wait_if_reset_within": l.UsageLimitWaitIfResetWithin, "usage_limit_switch_max_per_day": l.UsageLimitSwitchMaxPerDay,
		"usage_limit_min_headroom_percent": l.UsageLimitMinHeadroomPercent, "usage_limit_switch_back": l.UsageLimitSwitchBack,
		"usage_limit_failure_retry_after_minutes": l.UsageLimitFailureRetryAfterMinutes,
		"event_wait_max_minutes":                  l.EventWaitMaxMinutes, "event_waits_per_instance": l.EventWaitsPerInstance, "event_waits_per_space": l.EventWaitsPerSpace}
}

func (v *validator) limits(c *Config) {
	vals := c.LimitValues()
	for _, k := range slices.Sorted(maps.Keys(vals)) {
		n, r := vals[k], LimitRanges[k]
		name := "limits." + k
		if k == "storage_quota_bytes" {
			name = "artifacts.space_quota_bytes"
		}
		if n < r[0] || n > r[1] {
			v.add("%s must be within %d..%d, got %d", name, r[0], r[1], n)
		} else if floor := TerminalLimitFloor[k]; n != 0 && n < floor {
			v.add("%s must be 0 (the node's default) or within %d..%d, got %d", name, floor, r[1], n)
		}
	}
}

// hcSessionRe mirrors herdr-core session naming (lowercase token).
var hcSessionRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// MaxSocketPath is the longest unix socket path accepted on every supported platform (macOS sun_path is 104 bytes
// including the terminating NUL; herdr-core reports "this system allows 103").
const MaxSocketPath = 103

// Validate checks the node agent configuration.
func (c *AgentConfig) Validate() error {
	v := &validator{}
	v.mode(c.Mode)
	prod := c.IsProduction()
	v.dataDir(c.DataDir)
	v.publicURL("central.url", c.Central.URL, prod)
	if !filepath.IsAbs(c.Central.CredentialFile) {
		v.add("central.credential_file must be an absolute path")
	}
	v.durationRange("central.reconnect_max", c.Central.ReconnectMax, time.Second, 10*time.Minute)
	v.runner(c.Runner)
	if c.ManagementListen != "" {
		v.listen("management_listen", c.ManagementListen)
	}
	v.durationRange("journal_retention", c.JournalRetention, 30*24*time.Hour, 365*24*time.Hour)
	if c.InstanceRetention != 0 {
		v.durationRange("instance_retention", c.InstanceRetention, time.Hour, 365*24*time.Hour)
	}
	if c.DreamUnreadRetention != 0 {
		v.durationRange("dream_unread_retention", c.DreamUnreadRetention, time.Hour, 365*24*time.Hour)
	}
	if c.Capacity < 1 || c.Capacity > 256 {
		v.add("capacity must be within 1..256")
	}
	v.claudeCode(c.Harness.Claude)
	v.envPassthrough(c.Harness.EnvPassthrough)
	v.diskUsage(c.DiskUsage)
	v.logConfig(c.Log)
	return v.err()
}

func (v *validator) dataDir(dir string) {
	if !filepath.IsAbs(dir) {
		v.add("data_dir must be an absolute path")
	}
}

func (v *validator) runner(c RunnerConfig) {
	if c.Mode != RunnerEmbedded && c.Mode != RunnerExternal {
		v.add("runner.mode must be %q or %q, got %q", RunnerEmbedded, RunnerExternal, c.Mode)
	}
	if c.Mode == RunnerExternal {
		v.helpersDir(c.HelpersDir)
	}
	if c.HCBinary == "" {
		v.add("runner.hc_binary is required")
	}
	if !hcSessionRe.MatchString(c.Session) {
		v.add("runner.session must match %s", hcSessionRe)
	} else if c.Session == "default" {
		v.add("runner.session must not be \"default\": SpaceMan never shares the operator's herdr-core core")
	}
	if !filepath.IsAbs(c.Socket) {
		v.add("runner.socket must be an absolute path")
	} else if len(c.Socket) > MaxSocketPath {
		v.add("runner.socket is %d bytes; unix socket paths must be at most %d bytes", len(c.Socket), MaxSocketPath)
	}
	if _, _, err := ParseTerminalSize(c.TerminalSize); err != nil {
		v.add("runner.terminal_size: %v", err)
	}
}

func (v *validator) helpersDir(dir string) {
	if !filepath.IsAbs(dir) {
		v.add("runner.helpers_dir must be an absolute path")
	}
}

// MaxDiskEntriesPerSecond bounds disk_usage.max_entries_per_second.
const MaxDiskEntriesPerSecond = 10_000_000

func (v *validator) diskUsage(c DiskUsageConfig) {
	if c.Interval != 0 {
		v.durationRange("disk_usage.interval", c.Interval, 10*time.Minute, 24*time.Hour)
	}
	v.durationRange("disk_usage.budget", c.Budget, time.Minute, time.Hour)
	if c.Interval != 0 && c.Budget > c.Interval {
		v.add("disk_usage.budget (%s) must be at most disk_usage.interval (%s)", c.Budget.D(), c.Interval.D())
	}
	if c.MaxEntriesPerSecond < 0 || c.MaxEntriesPerSecond > MaxDiskEntriesPerSecond {
		v.add("disk_usage.max_entries_per_second must be within 0..%d, got %d", MaxDiskEntriesPerSecond, c.MaxEntriesPerSecond)
	}
}

func (v *validator) claudeCode(c ClaudeCodeConfig) {
	if !dist.ValidTarget(c.Channel) {
		v.add("harness.claude.channel must be latest, stable or an exact X.Y.Z version, got %q", c.Channel)
	}
	if _, err := dist.ParseBaseURL(c.BaseURL); err != nil {
		v.add("harness.claude.base_url: %v", err)
	}
	if c.CacheKeep < 1 || c.CacheKeep > 50 {
		v.add("harness.claude.cache_keep must be within 1..50, got %d", c.CacheKeep)
	}
	if c.CacheKeepPinned < 1 || c.CacheKeepPinned > 50 {
		v.add("harness.claude.cache_keep_pinned must be within 1..50, got %d", c.CacheKeepPinned)
	}
	v.durationRange("harness.claude.refresh", c.Refresh, time.Minute, 24*time.Hour)
	v.durationRange("harness.claude.download_timeout", c.DownloadTimeout, 30*time.Second, 2*time.Hour)
	if c.Manage && c.SelfUpdate {
		v.add("harness.claude.self_update can't be on with harness.claude.manage: managed runs never update themselves")
	}
	if n := len(c.TrustedManagedSettings); n > 20 {
		v.add("harness.claude.trusted_managed_settings holds at most 20 settings, got %d", n)
	}
	for _, s := range c.TrustedManagedSettings {
		if strings.TrimSpace(s) == "" || len(s) > 500 || strings.ContainsFunc(s, unicode.IsControl) {
			v.add("harness.claude.trusted_managed_settings: %q must be one non-empty line of at most 500 characters", s)
		}
	}
}

// protectedPassthroughPrefixes and protectedPassthroughNames are variables harness.env_passthrough refuses: the ones
// the agent sets for a run itself, the ones that locate state, and provider or gateway credentials.
var protectedPassthroughPrefixes = []string{"SPACEMAN_", "HC_", "HALLPASS_", "XDG_", "ANTHROPIC_", "CODEX_", "CLAUDE_CONFIG_"}

var protectedPassthroughNames = map[string]bool{
	"HOME": true, "PATH": true, "TERM": true, "COLORTERM": true, "PWD": true, "USER": true, "LOGNAME": true, "SHELL": true,
	"CLAUDE_CODE_OAUTH_TOKEN": true, "CLAUDECODE": true, "CLAUDE_PID": true, "CLAUDE_EFFORT": true,
	"OPENAI_API_KEY": true, "HARBOR_PILOT_TOKEN": true, "DISABLE_AUTOUPDATER": true, "DISABLE_UPDATES": true,
}

var passthroughNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func protectedPassthrough(name string) bool {
	if protectedPassthroughNames[name] {
		return true
	}
	for _, p := range protectedPassthroughPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

func (v *validator) envPassthrough(names []string) {
	seen := map[string]bool{}
	for _, n := range names {
		switch {
		case !passthroughNameRe.MatchString(n):
			v.add("harness.env_passthrough: %q is not an exact variable name (letters, digits and _, not starting with a digit)", n)
		case protectedPassthrough(n) || harness.PassthroughRefused(n):
			v.add("harness.env_passthrough: %q is set by the agent, or is a credential, provider, proxy/TLS, loader or CLAUDE_CODE_* variable outside the safe list, and can't be passed through", n)
		case seen[n]:
			v.add("harness.env_passthrough: %q is listed twice", n)
		}
		seen[n] = true
	}
}

func defaultLog() obs.LogConfig { return obs.LogConfig{Level: "info", Format: "json"} }

type validator struct{ problems []string }

func (v *validator) add(format string, args ...any) {
	v.problems = append(v.problems, fmt.Sprintf(format, args...))
}

func (v *validator) mode(m Mode) {
	switch m {
	case ModeProduction, ModeDevelopment:
	default:
		v.add("mode must be %q or %q, got %q", ModeProduction, ModeDevelopment, m)
	}
}

// publicURL requires an absolute http(s) URL without credentials, query or fragment; production requires https,
// except for loopback hosts.
func (v *validator) publicURL(name, raw string, prod bool) {
	if raw == "" {
		v.add("%s is required", name)
		return
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		v.add("%s must be an absolute http(s) URL, got %q", name, raw)
		return
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		v.add("%s must not contain credentials, a query or a fragment", name)
	}
	if prod && u.Scheme != "https" && !isLoopback(u.Hostname()) {
		v.add("%s must use https in production", name)
	}
}

// checkWebhookBaseURL validates telegram.webhook_base_url and webhooks.public_base_url: empty, or an absolute https URL
// (Telegram only calls HTTPS webhooks, and a GitLab secret token must not travel in the clear) with a lower-case host and
// no credentials, query or fragment.
func checkWebhookBaseURL(raw string) error {
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Scheme != "https" || !strings.HasPrefix(raw, "https://") {
		return fmt.Errorf("must be an absolute URL starting with lower-case https:// (webhooks need HTTPS), got %q", raw)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.Contains(raw, "?") || strings.Contains(raw, "#") {
		return errors.New("must not contain credentials, a query or a fragment")
	}
	if u.Host != strings.ToLower(u.Host) {
		return errors.New("must have a lower-case host")
	}
	if strings.ContainsFunc(raw, unicode.IsSpace) {
		return errors.New("must not contain whitespace")
	}
	for _, seg := range strings.Split(u.Path, "/") {
		if seg == "." || seg == ".." {
			return errors.New("must not contain dot segments (. or ..) in the path")
		}
	}
	return nil
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}

func (v *validator) logConfig(l obs.LogConfig) {
	switch l.Level {
	case "debug", "info", "warn", "error":
	default:
		v.add("log.level must be debug, info, warn or error, got %q", l.Level)
	}
	switch l.Format {
	case "json", "text":
	default:
		v.add("log.format must be json or text, got %q", l.Format)
	}
}

func (v *validator) positive64(name string, n int64) {
	if n <= 0 {
		v.add("%s must be positive", name)
	}
}

func (v *validator) durationRange(name string, d Duration, lo, hi time.Duration) {
	if d.D() < lo || d.D() > hi {
		v.add("%s must be within %s..%s, got %s", name, lo, hi, d.D())
	}
}

func (v *validator) listen(name, addr string) {
	if _, port, err := net.SplitHostPort(addr); err != nil || port == "" {
		v.add("%s must be host:port, got %q", name, addr)
	}
}

func (v *validator) prefix(name, s string) {
	if _, err := netip.ParsePrefix(s); err != nil {
		v.add("%s entry %q is not a CIDR prefix", name, s)
	}
}

func (v *validator) err() error {
	if len(v.problems) == 0 {
		return nil
	}
	return &ValidationError{Problems: v.problems}
}
