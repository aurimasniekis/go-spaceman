// Package app is the composition root of the central `spaceman` service: it opens storage and the keyring, builds the
// services, and runs the API, web UI and management listeners with graceful shutdown.
package app

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.yaml.in/yaml/v3"

	"github.com/aurimasniekis/go-x/netpolicy"

	"github.com/aurimasniekis/go-spaceman/internal/accounts"
	"github.com/aurimasniekis/go-spaceman/internal/agenttools"
	"github.com/aurimasniekis/go-spaceman/internal/api"
	"github.com/aurimasniekis/go-spaceman/internal/approvals"
	"github.com/aurimasniekis/go-spaceman/internal/artifacts"
	"github.com/aurimasniekis/go-spaceman/internal/attachments"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/auth"
	"github.com/aurimasniekis/go-spaceman/internal/authz"
	"github.com/aurimasniekis/go-spaceman/internal/backup"
	"github.com/aurimasniekis/go-spaceman/internal/catalog"
	"github.com/aurimasniekis/go-spaceman/internal/changefeed"
	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/config"
	"github.com/aurimasniekis/go-spaceman/internal/control"
	"github.com/aurimasniekis/go-spaceman/internal/diskusage"
	"github.com/aurimasniekis/go-spaceman/internal/dream"
	"github.com/aurimasniekis/go-spaceman/internal/eventbus"
	"github.com/aurimasniekis/go-spaceman/internal/events"
	eventtemplate "github.com/aurimasniekis/go-spaceman/internal/events/template"
	"github.com/aurimasniekis/go-spaceman/internal/eventwaits"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/gateway"
	"github.com/aurimasniekis/go-spaceman/internal/gitkeys"
	"github.com/aurimasniekis/go-spaceman/internal/harborpilot"
	"github.com/aurimasniekis/go-spaceman/internal/httpguard"
	"github.com/aurimasniekis/go-spaceman/internal/human"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/inbox"
	"github.com/aurimasniekis/go-spaceman/internal/inquiries"
	"github.com/aurimasniekis/go-spaceman/internal/instanceprune"
	"github.com/aurimasniekis/go-spaceman/internal/kb"
	"github.com/aurimasniekis/go-spaceman/internal/keyring"
	"github.com/aurimasniekis/go-spaceman/internal/limits"
	"github.com/aurimasniekis/go-spaceman/internal/mcpoauth"
	"github.com/aurimasniekis/go-spaceman/internal/memory"
	"github.com/aurimasniekis/go-spaceman/internal/messages"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/obs/health"
	"github.com/aurimasniekis/go-spaceman/internal/obs/metrics"
	"github.com/aurimasniekis/go-spaceman/internal/oidc"
	"github.com/aurimasniekis/go-spaceman/internal/outbox"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/queue"
	"github.com/aurimasniekis/go-spaceman/internal/recording"
	"github.com/aurimasniekis/go-spaceman/internal/repos"
	"github.com/aurimasniekis/go-spaceman/internal/requesterfiles"
	"github.com/aurimasniekis/go-spaceman/internal/retention"
	"github.com/aurimasniekis/go-spaceman/internal/schedule"
	"github.com/aurimasniekis/go-spaceman/internal/spaceexport"
	"github.com/aurimasniekis/go-spaceman/internal/spacemanmcp"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
	"github.com/aurimasniekis/go-spaceman/internal/telegram"
	tglink "github.com/aurimasniekis/go-spaceman/internal/telegram/link"
	"github.com/aurimasniekis/go-spaceman/internal/telegram/miniapp"
	tgnotify "github.com/aurimasniekis/go-spaceman/internal/telegram/notify"
	"github.com/aurimasniekis/go-spaceman/internal/telegram/sender"
	tgsettings "github.com/aurimasniekis/go-spaceman/internal/telegram/settings"
	"github.com/aurimasniekis/go-spaceman/internal/telegram/tgbot"
	tgtopics "github.com/aurimasniekis/go-spaceman/internal/telegram/topics"
	"github.com/aurimasniekis/go-spaceman/internal/telegram/updates"
	"github.com/aurimasniekis/go-spaceman/internal/usage"
	"github.com/aurimasniekis/go-spaceman/internal/webhooks"
	"github.com/aurimasniekis/go-spaceman/internal/worktrees"
	"github.com/aurimasniekis/go-spaceman/internal/xspace"
)

// Central holds the running central service.
type Central struct {
	// StartedAt is when this central opened; BootID identifies this start (the System page, SM-OBS-006).
	StartedAt time.Time
	BootID    string
	Cfg       *config.Config
	Log       *slog.Logger
	Clock     clock.Clock
	Store     *store.Store
	Keyring   *keyring.Keyring
	Audit     *audit.Writer
	Authz     *authz.Engine
	Auth      *auth.Service
	// MCPOAuth connects MCP clients with OAuth (ADR-0135); nil while mcp.oauth is off.
	MCPOAuth *mcpoauth.Service
	Bus      *eventbus.Bus
	Changes  *changefeed.Recorder
	Metrics  *metrics.Metrics
	Health   *health.Checker
	Fleet    *fleet.Service
	// Artifacts is the artifact store (SM-STORE-002, ADR-0048): attachment content, finished recordings and transcripts.
	Artifacts artifacts.Store
	// Attachments stores uploaded files (SM-ATT-*).
	Attachments *attachments.Service
	// RequesterFiles hands files to the requesters of tasks (ADR-0132).
	RequesterFiles *requesterfiles.Service
	// Inbox holds each space's incoming items (SM-INBOX-*).
	Inbox *inbox.Service
	// Events manages Pulse connections, templates and subscriptions (SM-EVT-*).
	Events *events.Service
	// EventWaits records the facts agents' event waits are matched against (ADR-0123).
	EventWaits *eventwaits.Service
	// Queue is each space's execution queue (SM-QUEUE-*).
	Queue *queue.Service
	// Messages is durable communication between agents, control and operators (SM-COMM-*); Notifier delivers notices.
	Messages *messages.Service
	Notifier *messages.Notifier
	// Supervisor wakes control on actionable events and restarts it within bounds (SM-CTRL-002).
	Supervisor *control.Supervisor
	// Watchdog nudges a live control that leaves waiting work alone, and escalates (SM-CTRL-008, ADR-0099).
	Watchdog *control.Watchdog
	// GitKeys holds shared Git SSH keys (ADR-0058).
	GitKeys *gitkeys.Service
	// HarborPilot holds the Harbor Pilot connection and space settings (ADR-0060).
	HarborPilot *harborpilot.Service
	// HarborPilotRuns is the run-token lifecycle: routing, mint-or-reuse at dispatch, revocation (ADR-0060, HP-T3).
	HarborPilotRuns *harborpilot.Lifecycle
	// HarborPilotBudgets reads Harbor Pilot budget status: the early launch refusal and the Limits page (ADR-0060, HP-T5).
	HarborPilotBudgets *harborpilot.Budgets
	// HarborPilotWaits estimates gateway usage-limit holds from the quota board and budget status (ADR-0079 decision 9).
	HarborPilotWaits *harborpilot.GatewayWaits
	// Tools are the built-in agent tools served through the MCP bridge (SM-MCP-003).
	Tools *agenttools.Registry
	// Gateway serves external MCP servers' tools to granted runs (ADR-0023).
	Gateway *gateway.Service
	// mcpEndpoint serves api.MCPPath (ADR-0063); set by wireSpacemanMCP.
	mcpEndpoint *spacemanmcp.Endpoint
	// Approvals gates operations that policies make need a person's approval (ADR-0024).
	Approvals *approvals.Service
	// Memory preserves role memory synced from nodes (ADR-0025).
	Memory *memory.Service
	// KB runs knowledge-base support sessions (ADR-0026).
	KB *kb.Service
	// Dreams runs the dreamer (ADR-0027).
	Dreams *dream.Service
	// Inquiries answers read-only questions from outside (ADR-0130).
	Inquiries *inquiries.Service
	// Usage keeps runs' usage and native transcripts (ADR-0028).
	Usage *usage.Service
	// Catalog holds prompts, harness profiles, role templates and space roles (SM-PROMPT-*).
	Catalog *catalog.Service
	// Accounts holds harness credentials (SM-ACCT-*).
	Accounts *accounts.Service
	// Human holds requests for people: questions, approvals, to-dos and messages (SM-HUM-*).
	Human *human.Service
	// OIDC is sign-in through OpenID Connect providers such as Porch (ADR-0029).
	OIDC *oidc.Service
	// Outbox publishes SpaceMan's own events to Pulse after commit (SM-OBS-004/005, ADR-0030).
	Outbox *outbox.Outbox
	// Backups makes, schedules, verifies and prunes backups (SM-STORE-003…005, ADR-0031).
	Backups *backup.Service
	// XSpace is cross-space collaboration: permissions per peer and requests between spaces (ADR-0038).
	XSpace *xspace.Service
	// Restored is the restore applied at this start, or nil (SM-STORE-006).
	Restored *backup.RestoreState
	// Limits is the limits model: installation defaults, space overrides, admission and budgets (ADR-0036).
	Limits *limits.Service
	// Schedules create inbox items and tasks at cron or interval occurrences (SM-LIMIT-003, ADR-0036).
	Schedules *schedule.Service
	// Repos is a space's configured repositories and the node's reports of them (ADR-0044).
	Repos *repos.Service
	// DiskUsage stores the nodes' disk usage reports (ADR-0121).
	DiskUsage *diskusage.Service
	// Worktrees is the worktree lifecycle service (ADR-0107).
	Worktrees *worktrees.Service
	// Retention deletes what is older than its retention period in one daily pass (ADR-0045).
	Retention *retention.Service
	// Exports writes space export archives (ADR-0045).
	Exports *spaceexport.Service
	// Webhooks is the public endpoint of webhook sources (ADR-0129). Without a source every request is a 404.
	Webhooks *webhooks.Handler
	// TelegramUpdates is the Telegram bot's inbound side (ADR-0083): the webhook route, the shared queue and the
	// dispatcher. Its webhook answers 404 until a bot is configured (TG-3b sets it).
	TelegramUpdates *updates.Service
	// TelegramBot keeps the bot's connection (sealed token, mode, Mini App host) and runs the live bot (ADR-0083).
	TelegramBot *tgbot.Service
	// TelegramSettings keeps the Telegram policy and defaults and each space's Telegram settings, cached in memory and
	// applied to the inbound limits (and, through BindSender, to the outbound sender) without a restart (TG-3c).
	TelegramSettings *tgsettings.Service
	// TelegramConfirmations are the chat's armed confirmations of enforced approvals (ADR-0083 decision 14), shared by
	// the bot (arms them) and the respond rule (consumes them).
	TelegramConfirmations *api.ApprovalConfirmations
	// TelegramLimiter holds each link's inbound limits (plan §3.5).
	TelegramLimiter *updates.Limiter
	// TelegramLink runs the linking protocol (ADR-0083 decision 2): web codes, /start and both confirmations.
	TelegramLink *tglink.Service
	// TelegramLinks is the dispatcher's in-memory view of the active links, kept current by the telegram.link eventbus
	// topic (no change-feed rows): a revoked or re-confirmed link applies to the next update.
	TelegramLinks *tglink.Cache
	// TelegramNotify turns the change feed into Telegram notifications and card edits (ADR-0078, plan §4.2): one
	// consumer, no per-user feeds, nothing written per tick.
	TelegramNotify *tgnotify.Notifier
	// TelegramTopics routes the notifier's messages to topics in topics mode.
	TelegramTopics *tgtopics.Manager
	// TelegramSSOGrants reports the link_sso_grants setting (ADR-0083 Q8; TG-3c wires it): whether a link confirmed
	// from an SSO session acts with the user's SSO grants until that session's absolute expiry. Nil: off, so every
	// Telegram principal acts with the user's local grants only.
	TelegramSSOGrants func() bool
	// TelegramMiniApp exchanges Mini App initData for sessions and resolves them (ADR-0083 §3.4.2).
	TelegramMiniApp *miniapp.Service
	// TelegramDownloads holds the Mini App's signed download links (ADR-0083 §3.4.3).
	TelegramDownloads *miniapp.Downloads

	// UI serves the embedded web UI (set by cmd/spaceman; a notice handler when the UI is not embedded).
	UI http.Handler
	// MiniAppUI serves the Mini App host's tg.html and assets (set by cmd/spaceman; the host answers 404 for pages
	// without it).
	MiniAppUI http.Handler
}

// Options adjust OpenCentral (tests).
type Options struct {
	Clock   clock.Clock
	Environ []string
	// StoreBusyTimeout overrides SQLite's busy timeout (fault tests of lock contention; 0 keeps the default).
	StoreBusyTimeout time.Duration
	// StoreReaders overrides the store's reader pool size (0 keeps the default, max(4, GOMAXPROCS)). Opening the store
	// opens and checks every reader connection, which on a many-core host under the race detector takes seconds.
	StoreReaders int
	// StoreCommitFault sets store.Options.CommitFault (tests).
	StoreCommitFault func() error
	// MCPCatalog lets tests share the SpaceMan MCP catalog between centrals: it receives the function that builds the
	// catalog and returns the catalog to use, so a test binary can build it once instead of once per central (the build
	// marshals the whole API document, which takes seconds under the race detector). nil builds one per central.
	MCPCatalog func(build func() (*spacemanmcp.Catalog, error)) (*spacemanmcp.Catalog, error)
	// MCPOAuthFetch replaces the network policy for OAuth client metadata documents (tests reach a local server; the zero
	// value allows public https addresses only).
	MCPOAuthFetch netpolicy.Policy
	// StaleRunGrace overrides the stale-run sweeper's grace period (tests; 0 keeps the default, ADR-0074).
	StaleRunGrace time.Duration
	// RecordingCreate creates the segment files of central's recording copies (tests inject a failing disk; nil uses
	// the filesystem).
	RecordingCreate func(path string) (recording.File, error)
}

// OpenCentral opens storage (taking the data-directory lock), loads the KEK and keyring, and builds the core services.
func OpenCentral(ctx context.Context, cfg *config.Config, log *slog.Logger, o Options) (*Central, error) {
	if o.Clock == nil {
		o.Clock = clock.System{}
	}
	if o.Environ == nil {
		o.Environ = os.Environ()
	}
	m := metrics.New()
	st, err := store.Open(ctx, store.Options{DataDir: cfg.DataDir, Logger: obs.Component(log, "store"), Clock: o.Clock, Metrics: m,
		BusyTimeout: o.StoreBusyTimeout, Readers: o.StoreReaders, CommitFault: o.StoreCommitFault, AllowNetworkFS: !cfg.IsProduction() && os.Getenv("SPACEMAN_ALLOW_NETWORK_FS") == "1"})
	if err != nil {
		return nil, err
	}
	c := &Central{Cfg: cfg, Log: log, Clock: o.Clock, Store: st, Metrics: m, Bus: eventbus.New(), StartedAt: o.Clock.Now().UTC(), BootID: ids.New(ids.Boot)}
	ob := cfg.Events.Outbound
	c.Outbox = outbox.New(st, outbox.Options{Enabled: ob.Enabled, Source: ob.Source, URL: ob.URL, Clock: o.Clock, Metrics: m, Log: log,
		Retention: ob.Retention.D()})
	if err := c.openKeyring(ctx, o.Environ); err != nil {
		_ = st.Close()
		return nil, err
	}
	c.Audit = audit.NewWriter(c.Keyring)
	if c.Authz, err = authz.New(ctx, st.R()); err != nil {
		_ = st.Close()
		return nil, err
	}
	c.Changes = changefeed.New(c.Bus)
	c.Limits = limits.New(st, c.Audit, c.Changes, cfg.LimitValues(), o.Clock, obs.Component(log, "limits"))
	c.Limits.Metrics = m
	// The first start after a restore pauses every space and renews execution authority before anything else runs.
	if c.Restored, err = backup.ApplyPendingRestore(ctx, st, c.Audit, c.Changes); err != nil {
		_ = st.Close()
		return nil, err
	}
	if rs := c.Restored; rs != nil {
		log.Warn("restored from a backup: every space is paused and execution authority was renewed; resume spaces explicitly",
			slog.String("backup.id", rs.BackupID), slog.Int("spaces_paused", len(rs.PausedSpaces)), slog.Int64("runs_unknown", rs.RunsUnknown),
			slog.Int64("subscriptions_reset", rs.SubscriptionsReset), slog.Int64("webhook_sources_disabled", rs.WebhookSourcesDisabled),
			slog.Int64("approvals_revoked", rs.ApprovalsRevoked), slog.Int64("relocations_ended", rs.RelocationsEnded),
			slog.Int64("mcp_connections_ended", rs.MCPConnectionsEnded))
	}
	c.Auth = auth.New(st, c.Keyring, c.Audit, c.Bus, c.Authz, auth.Options{
		PasswordMinBytes: cfg.Auth.PasswordMinLength, SessionIdle: cfg.Auth.SessionIdle.D(), SessionAbsolute: cfg.Auth.SessionAbsolute.D(),
		ReauthWindow: cfg.Auth.ReauthWindow.D(), RequireTOTP: cfg.Auth.RequireTOTP, Clock: o.Clock, Metrics: m,
	})
	if oc := cfg.MCP.OAuth; oc.Enabled {
		mo := mcpoauth.Options{PublicURL: cfg.PublicURL, ResourcePath: api.MCPPath, MetadataURLs: oc.ClientMetadataURLs, TrustedProxies: c.trustedProxies(),
			Clock: o.Clock, Log: obs.Component(log, "mcp_oauth"), Fetch: o.MCPOAuthFetch}
		for _, cl := range oc.Clients {
			mo.Clients = append(mo.Clients, mcpoauth.Client{ID: cl.ID, Name: cl.Name, RedirectURIs: cl.RedirectURIs})
		}
		if c.MCPOAuth, err = mcpoauth.New(st, c.Keyring, c.Auth, c.Audit, mo); err != nil {
			_ = st.Close()
			return nil, fmt.Errorf("mcp.oauth: %w", err)
		}
	}
	c.OIDC = oidc.New(st, c.Keyring, c.Audit, c.Auth, oidc.Options{PublicURL: cfg.PublicURL, DevMode: !cfg.IsProduction(), Clock: o.Clock,
		Logger: log, Metrics: m})
	c.Catalog = catalog.New(st, c.Audit, c.Changes, catalog.Options{MaxPermissionMode: cfg.Harness.MaxPermissionMode})
	artifactDir := cfg.Artifacts.LocalDir
	if artifactDir == "" {
		artifactDir = st.Path("artifacts")
	}
	if c.Artifacts, err = openArtifacts(cfg, st, artifactDir); err != nil {
		_ = st.Close()
		return nil, err
	}
	// Queued gateway revocations are done on the deadline timer, woken after the commit that queued them.
	wakeDeadlines := func() {
		if c.Human != nil {
			c.Human.Kick()
		}
	}
	c.HarborPilot = harborpilot.New(st, c.Audit, c.Changes, c.Keyring, harborpilot.Options{Log: obs.Component(log, "harborpilot"), Wake: wakeDeadlines})
	c.HarborPilotBudgets = harborpilot.NewBudgets(c.HarborPilot, harborpilot.BudgetsOptions{})
	c.HarborPilotRuns = harborpilot.NewLifecycle(c.HarborPilot, harborpilot.LifecycleOptions{Metrics: m, Budget: c.HarborPilotBudgets})
	c.Fleet = fleet.New(st, c.Keyring, c.Audit, c.Bus, c.Changes, fleet.Options{HeartbeatInterval: cfg.Nodes.HeartbeatInterval.D(),
		LeaseTTL: cfg.Nodes.LeaseTTL.D(), DisconnectGrace: cfg.Nodes.DisconnectGrace.D(), EnrollmentTTL: cfg.Nodes.EnrollmentTTL.D(),
		NodeOfflineGrace:  cfg.Nodes.OfflineEventGrace.D(),
		CredentialRecheck: cfg.Auth.StreamRevalidate.D(), Clock: o.Clock, WakeDeadlines: wakeDeadlines, StaleRunGrace: o.StaleRunGrace,
		Log: log, Metrics: m, RecordingsDir: st.Path("recordings"), RecordingStore: c.Artifacts, RecordingCreate: o.RecordingCreate, RelocationsDir: st.Path("relocations"), ResolveAccount: accounts.Resolve, AccountHeadroom: usage.AccountHeadroomFunc(o.Clock.Now),
		ResolveLaunch: func(ctx context.Context, spaceID string, in *fleet.LaunchInput) (map[string]any, error) {
			sp, err := st.R().GetSpace(ctx, spaceID)
			if err != nil {
				return nil, nil //nolint:nilerr // the launch reports a missing space itself
			}
			r, err := c.Catalog.Resolve(ctx, st.R(), sp, catalog.Launch{Role: in.Role, Kind: in.Kind, Harness: in.Harness, Model: in.Model,
				Settings: in.Settings, SystemText: in.SystemText})
			if err != nil {
				return nil, err
			}
			in.Kind, in.Harness, in.Model, in.Settings, in.SystemText = r.Kind, r.Harness, r.Model, r.Settings, r.SystemText
			in.ClaudeSettings, in.HarnessVersion = r.ClaudeSettings, r.HarnessVersion
			in.RecordingMaxBytes = c.Limits.Value(ctx, st.R(), spaceID, limits.RecordingQuota)
			if lv, err := c.Limits.For(ctx, st.R(), spaceID); err == nil {
				if cols, rows, ok := lv.TerminalSize(); ok {
					in.TerminalSize = &fleet.TerminalSize{Cols: cols, Rows: rows}
				}
			}
			in.Skills = nil
			for _, sk := range r.Skills {
				in.Skills = append(in.Skills, proto.Skill{Name: sk.Slug, Version: sk.Number, SHA256: sk.SHA256, Files: sk.Files})
			}
			if c.Gateway != nil {
				// What the role is granted at launch; every call is checked again against the grants of that moment.
				mcp, err := c.Gateway.ForManifest(ctx, spaceID, in.Role, in.Kind)
				if err != nil {
					return nil, err
				}
				r.Manifest["mcp_servers"] = mcp
			}
			return r.Manifest, nil
		},
		AddStarterRoles: func(ctx context.Context, actor audit.Actor, spaceID string) ([]string, error) {
			return c.Catalog.AddStarterRoles(ctx, actor, spaceID)
		},
		// The notifier is created below; these hooks only run once the server serves.
		BeforeSpacePurge: func(ctx context.Context, actor audit.Actor, spaceID string) error {
			return c.Events.DrainSpaceWebhooks(ctx, actor, spaceID)
		},
		OnSpacePurged: func(ctx context.Context, runIDs []string) {
			if c.Usage != nil {
				c.Usage.PurgeTranscripts(ctx, runIDs)
			}
		},
		OnRunLaunched: func(string) {
			if c.Human != nil {
				c.Human.Kick() // a response held for the run's instance goes to it (SM-HUM-009)
			}
		},
		OnRoleRenameDone: func(string) {
			// The rename's launch hold is lifted (ADR-0093): control waiting for work and held dreams start again.
			if c.Notifier != nil {
				c.Notifier.Kick()
			}
			if c.Dreams != nil {
				c.Dreams.Kick()
			}
		},
		OnRunEnded: func(runID string) {
			if c.Fleet != nil {
				c.Fleet.Recordings().RunEnded(runID) // archived to the artifact store (S3) once the run ended
			}
			if c.Gateway != nil {
				c.Gateway.EndRun(runID)
			}
			if c.KB != nil {
				c.KB.OnRunEnded(runID)
			}
			if c.Repos != nil {
				c.Repos.OnRunEnded(runID)
			}
			if c.Dreams != nil {
				c.Dreams.OnRunEnded(runID)
			}
			if c.EventWaits != nil {
				c.EventWaits.RunEnded(runID) // an instance that ended for good: its waits are cancelled (ADR-0123 §9.3)
			}
			if c.Supervisor != nil {
				c.Supervisor.OnRunEnded(runID)
			}
			if c.Inquiries != nil {
				c.Inquiries.Kick()
			}
			if c.Human != nil {
				c.Human.Kick() // route responses the run had not acknowledged (SM-HUM-009)
			}
			c.Limits.WakeSlots() // its worker slot is free (ADR-0131)
		},
		OnInstanceMayEnd: func(spaceID, instanceID string) {
			if c.EventWaits != nil {
				c.EventWaits.InstanceMayEnd(spaceID, instanceID) // a limit wait, switch or relocation ended (ADR-0123 §9.3)
			}
		},
		OnSpaceRenamed: func(ctx context.Context, spaceID, name string) {
			if c.TelegramTopics != nil {
				c.TelegramTopics.Renamed(ctx, spaceID, name) // the topics take the new name (ADR-0089); one read and queued calls
			}
		},
		OnLeaseGranted: func(string) {
			if c.Notifier != nil {
				c.Notifier.Kick() // control waited for the lease (a restored space), so it starts now
			}
			c.Limits.WakeSlots()
		},
		OnSlotsChanged: c.Limits.WakeSlots,
		OnSpaceState: func(spaceID, state string) {
			c.Limits.WakeSlots()
			if c.Events != nil {
				c.Events.SpaceStateChanged() // subscriptions with while_paused stop stop or start (SM-EVT-014)
			}
			if c.Supervisor != nil {
				c.Supervisor.OnSpaceState(spaceID, state) // notices deferred while paused go out on resume
			}
			if state == "archived" && c.EventWaits != nil {
				c.EventWaits.SpaceArchived(spaceID) // an archived space's waits would only sit open until their timeouts
			}
			if state == "active" && c.Notifier != nil {
				c.Notifier.Kick() // work that waited while paused starts control now, not at the next slow sweep (ADR-0056)
			}
			if state == "active" && c.Inquiries != nil {
				c.Inquiries.Kick() // inquiries that waited while paused
			}
		},
		OnRunIdle: func(runID string) {
			if c.Notifier != nil {
				c.Notifier.Kick()
			}
			if c.Supervisor != nil {
				c.Supervisor.OnRunIdle(runID) // control's idle stop (ADR-0056)
			}
			if c.Human != nil {
				c.Human.Kick() // a resumed instance may take a held response
			}
		},
		OnRunTakesNotice: func(string) {
			if c.Notifier != nil {
				c.Notifier.Kick() // waiting on background tasks at its prompt (ADR-0100): messages may be noticed
			}
		},
		OnRunDialog: func(ctx context.Context, r db.Run, d fleet.RunDialog) {
			c.notifyRunDialog(ctx, r, d) // blocked_on_dialog: control and the operators are told once (ADR-0102)
		},
		OnRunLimitTx: func(ctx context.Context, tx *store.Tx, r *fleet.Run, ended, opened *fleet.RunLimit) error {
			tx.AfterCommit(c.Limits.WakeSlots) // a control at its limit takes no slot; a worker at one leaves its space's limit (ADR-0131)
			if c.Supervisor == nil {
				return nil
			}
			return c.Supervisor.OnRunLimitTx(ctx, tx, r, ended, opened) // control told once per limit (ADR-0079)
		},
		// Parked runs (ADR-0079 decisions 4–6): control told once per park, resume and release; the task follows its run.
		OnLimitWaitTx: func(ctx context.Context, tx *store.Tx, ev fleet.LimitWaitEvent) error {
			tx.AfterCommit(c.Limits.WakeSlots)
			if c.Supervisor == nil {
				return nil
			}
			return c.Supervisor.OnLimitWaitTx(ctx, tx, ev)
		},
		OnPoolWidenedTx: func(ctx context.Context, tx *store.Tx, ev fleet.PoolWidened) error {
			if c.Supervisor == nil {
				return nil
			}
			return c.Supervisor.OnPoolWidenedTx(ctx, tx, ev) // control told once per re-evaluation
		},
		// ADR-0111: a run refused by its account; control (and, with no account to move to, the people) told once.
		OnAccountFailureTx: func(ctx context.Context, tx *store.Tx, ev fleet.AccountFailureEvent) error {
			if c.Supervisor == nil {
				return nil
			}
			return c.Supervisor.OnAccountFailureTx(ctx, tx, ev)
		},
		OnRunFailureTx: func(ctx context.Context, tx *store.Tx, ev fleet.RunFailureEvent) error {
			if c.Supervisor == nil {
				return nil
			}
			return c.Supervisor.OnRunFailureTx(ctx, tx, ev)
		},
		RepointTaskTx: func(ctx context.Context, tx *store.Tx, actor audit.Actor, taskID, fromRun, toRun string) (bool, error) {
			return c.Queue.RepointRunTaskTx(ctx, tx, actor, taskID, fromRun, toRun)
		},
		ReleaseTaskTx: func(ctx context.Context, tx *store.Tx, actor audit.Actor, taskID, runID, reason string) (string, error) {
			return c.Queue.ReleaseRunTaskTx(ctx, tx, actor, taskID, runID, reason)
		},
		OnCommandAck: func(ctx context.Context, tx *store.Tx, commandID, kind, result, reason string) error {
			if kind == proto.CmdDreamDone {
				if c.Dreams == nil {
					return nil
				}
				return c.Dreams.OnCommitAck(ctx, tx, commandID, result, reason)
			}
			if c.Notifier == nil || kind != proto.CmdInput {
				return nil // notices are run.input commands; nothing else carries one
			}
			return c.Notifier.OnCommandAck(ctx, tx, commandID, result, reason)
		},
		Outbox: c.Outbox, Admit: c.Limits.Admit, Gateway: c.HarborPilotRuns, OnGatewayRevocation: wakeDeadlines,
		// ADR-0079: failover and the probe backoff cap are space limits.
		UsageLimitSettings: func(ctx context.Context, q *db.Queries, spaceID string) fleet.UsageLimitSettings {
			out := fleet.UsageLimitSettings{KeepAliveMax: fleet.DefaultLimitKeepAliveMax, MaxWait: fleet.DefaultLimitMaxWait, NotifyAfter: fleet.DefaultLimitNotifyAfter,
				WaitIfResetWithin: fleet.DefaultSwitchWaitIfResetWithin, SwitchMaxPerDay: fleet.DefaultSwitchMaxPerDay, SwitchBack: true,
				FailureRetryAfter: fleet.DefaultFailureRetryAfter}
			if v, err := c.Limits.For(ctx, q, spaceID); err == nil {
				out.Failover = v.Get(limits.UsageLimitFailover) != 0
				if m := v.Get(limits.UsageLimitKeepAliveMax); m > 0 {
					out.KeepAliveMax = time.Duration(m) * time.Minute
				}
				if h := v.Get(limits.UsageLimitMaxWait); h > 0 {
					out.MaxWait = time.Duration(h) * time.Hour
				}
				out.NotifyAfter = time.Duration(v.Get(limits.UsageLimitNotifyAfter)) * time.Hour // 0: never
				out.WaitIfResetWithin = time.Duration(v.Get(limits.UsageLimitWaitIfResetWithin)) * time.Minute
				out.SwitchMaxPerDay = int(v.Get(limits.UsageLimitSwitchMaxPerDay))
				out.MinHeadroomPercent = int(v.Get(limits.UsageLimitMinHeadroomPercent))
				out.SwitchBack = v.Get(limits.UsageLimitSwitchBack) != 0
				out.FailureRetryAfter = time.Duration(v.Get(limits.UsageLimitFailureRetryAfter)) * time.Minute // 0: never
			}
			return out
		},
		OnHoldsCleared: func(hs []fleet.ClearedHold) {
			if c.Supervisor != nil {
				c.Supervisor.OnHoldsCleared(hs)
			}
		}})
	c.Accounts = accounts.New(st, c.Keyring, c.Audit, c.Changes)
	// A wider account pool lets limited runs and waits move now (ADR-0090 amendment, pool widening).
	c.Accounts.OnPoolChange = c.Fleet.PoolChanged
	// A replaced secret ends the holds a refused credential placed on the account (ADR-0111).
	c.Accounts.OnSecretRotated = func(ctx context.Context, accountID string) {
		if err := c.Fleet.AccountSecretRotated(ctx, accountID); err != nil {
			c.Log.Warn("clearing an account's failure holds after its secret was rotated failed", slog.String("account.id", accountID), obs.Err(err))
		}
	}
	c.Limits.OnSwitchLoosened = func(ctx context.Context, spaceID string) { c.Fleet.PoolChanged(ctx, fleet.PoolChangeLimits, spaceID) }
	c.Fleet.Hub().Secrets = func(ctx context.Context, run *fleet.Run) (map[string]string, error) {
		if run.Launch.AccountRef == "" {
			return nil, nil
		}
		var env map[string]string
		var err error
		if run.Kind == proto.KindInquiry {
			// Its account is not bound to the space: it is the one the inquiry was started on, while that is running.
			var id string
			if id, err = c.Inquiries.RunAccount(ctx, run.ID); err == nil && id != run.Launch.AccountRef {
				err = accounts.ErrUnavailable
			} else if err == nil {
				env, err = c.Accounts.InquirySecretEnv(ctx, run.Harness, id)
			}
		} else {
			env, err = c.Accounts.SecretEnv(ctx, run.SpaceID, run.Harness, run.Launch.AccountRef)
		}
		if errors.Is(err, accounts.ErrUnavailable) {
			return nil, fmt.Errorf("%w: account %s was deleted, disabled or unbound after the launch", fleet.ErrCredentialsUnavailable, run.Launch.AccountRef)
		}
		return env, err
	}
	c.Attachments = attachments.New(st, attachments.NewStore(c.Artifacts, filepath.Join(artifactDir, "tmp")), c.Audit, attachments.Options{MaxBytes: cfg.HTTP.MaxUploadBytes,
		QuotaBytes: cfg.Artifacts.SpaceQuotaBytes, Clock: o.Clock, Log: obs.Component(log, "attachments"), QuotaFor: func(ctx context.Context, q *db.Queries, spaceID string) int64 {
			return c.Limits.Value(ctx, q, spaceID, limits.StorageQuota)
		}})
	c.Inbox = inbox.New(st, c.Audit, c.Changes, c.Attachments)
	c.Inbox.Outbox = c.Outbox
	c.Queue = queue.New(st, c.Audit, c.Changes)
	c.RequesterFiles = requesterfiles.New(st, c.Audit, c.Changes)
	c.Queue.Outbox = c.Outbox
	c.Queue.DefaultMaxActive = int(cfg.Limits.MaxTopLevelTasks)
	c.Human = human.New(st, c.Audit, c.Changes, o.Clock)
	c.Human.Outbox = c.Outbox
	c.Human.PendingLimits = func(ctx context.Context, q *db.Queries, spaceID string) (int64, int64) {
		v, err := c.Limits.For(ctx, q, spaceID)
		if err != nil {
			return 0, 0 // the built-in defaults apply
		}
		return v.Get(limits.HumanPending), v.Get(limits.HumanPendingPerRun)
	}
	c.Human.Log = obs.Component(log, "human")
	// A response whose run is gone goes to a control auto-start can start (ADR-0056).
	c.Human.ControlAutostart = func(ctx context.Context, q *db.Queries, spaceID string) bool {
		v, err := c.Limits.For(ctx, q, spaceID)
		return err == nil && v.Get(limits.ControlAutostart) != 0
	}
	c.Messages = messages.New(st, c.Audit, c.Changes)
	c.Notifier = messages.NewNotifier(c.Messages, c.Fleet, log, o.Clock)
	c.Human.OnNotify = c.Notifier.Kick
	// notice_while_working (ADR-0110, default on): notices may be queued into a Claude Code run's turn.
	c.Notifier.WhileWorking = func(ctx context.Context, spaceID string) bool {
		return c.Limits.Value(ctx, nil, spaceID, limits.NoticeWhileWorking) == 1
	}
	c.Supervisor = control.NewSupervisor(c.Fleet, c.Queue, c.Messages, c.Human, log, o.Clock)
	c.newTelegram(ctx)
	c.TelegramBot = c.newTelegramBot()
	c.newTelegramMiniApp()
	c.TelegramNotify = c.newTelegramNotifier(log)
	// Once: the settings keep their listeners, and the bot carries the limits to every sender it makes.
	c.TelegramSettings.BindSender(c.TelegramBot)
	c.Queue.Workers = c.Fleet
	c.Queue.Notify = c.Supervisor.Notify
	c.Supervisor.Inbox = c.Inbox
	// Control lifecycle (ADR-0056): started for waiting work, stopped after its idle time.
	c.Supervisor.Limit = func(ctx context.Context, spaceID, key string) int64 { return c.Limits.Value(ctx, nil, spaceID, key) }
	c.Supervisor.NodeFree = c.Limits.NodeFree
	c.Supervisor.ControlRole = c.Catalog.ControlRole
	c.Supervisor.RoleName = c.Catalog.CurrentRoleName
	c.Watchdog = control.NewWatchdog(c.Supervisor)
	c.Notifier.ControlWanted = c.Supervisor.ControlWanted
	c.Inbox.OnCreated = c.Supervisor.OnInboxItem
	c.Human.Inbox = c.Inbox // routed responses become inbox items when the human policy says so (SM-INBOX-001)
	c.Queue.OnCreated = c.Supervisor.OnTaskCreated
	c.Queue.OnStatus = func(actor audit.Actor, t *queue.Task, from string) {
		c.Supervisor.OnTaskStatus(actor, t, from)
		c.Human.Kick() // a task that starts or stops running moves the earliest task deadline (ADR-0036)
	}
	c.Gateway = gateway.New(st, c.Keyring, c.Audit, c.Changes, gateway.Options{Log: obs.Component(log, "gateway")})
	c.Approvals = approvals.New(st, c.Audit, c.Changes, c.Human, obs.Component(log, "approvals"))
	c.Approvals.StillAuthorized = c.approverStillAuthorized
	c.Approvals.Outbox = c.Outbox
	gitBin, gitErr := memory.NewGit()
	if gitErr != nil {
		log.Warn("role memory cannot be stored centrally until git is installed", obs.Err(gitErr))
		gitBin = nil
	}
	c.Memory = memory.New(st, c.Audit, c.Changes, st.Path("memory"), gitBin, obs.Component(log, "memory"))
	c.Memory.Outbox = c.Outbox
	// A rename's central repository move that a crash interrupted is finished before any node connects (ADR-0093).
	if err := c.Memory.FinishAllRenames(ctx); err != nil {
		log.Warn("finish role renames' memory moves; each is retried when its space's memory is next used", obs.Err(err))
	}
	c.Catalog.AfterRename = func(ctx context.Context, r catalog.RoleRename) {
		c.Memory.RenameCommitted(ctx, r.SpaceID)
		if r.NodeID != "" {
			c.Fleet.Hub().Kick(r.NodeID)
		}
	}
	c.Catalog.AfterRenameRetry = func(_ context.Context, r catalog.RoleRename) { c.Fleet.Hub().Kick(r.NodeID) }
	c.Catalog.AfterRenameClose = func(_ context.Context, r catalog.RoleRename) { c.Fleet.Hub().RoleRenameClosed(r.NodeID, r.ID) }
	c.Fleet.Hub().Memory = c.Memory
	c.Fleet.MemoryExport = c.Memory
	c.Fleet.Grants = c.Auth
	c.KB = kb.New(st, c.Audit, c.Changes, c.Fleet, c.Messages, o.Clock, obs.Component(log, "kb"))
	c.KB.Outbox = c.Outbox
	c.KB.SpaceLimits = func(ctx context.Context, q *db.Queries, spaceID string) (int64, int64) {
		v, err := c.Limits.For(ctx, q, spaceID)
		if err != nil {
			return cfg.Limits.MaxKBSessions, cfg.Limits.SupportDepth
		}
		return v.Get(limits.KBSessions), v.Get(limits.SupportDepth)
	}
	c.Fleet.Hub().KBResult = c.KB.OnResult
	c.GitKeys = gitkeys.New(st, c.Audit, c.Changes, c.Keyring)
	c.Repos = repos.New(st, c.Audit, c.Changes, c.Fleet, repos.Options{AllowLocalURLs: !cfg.IsProduction(), Keyring: c.Keyring, GitKeys: c.GitKeys, Clock: o.Clock,
		Log: obs.Component(log, "repos")})
	c.Fleet.Hub().RepoKey = c.Repos.Key // repository SSH keys go only onto the wire message of a clone or fetch (ADR-0057)
	c.KB.ResolveRepo = c.Repos.ForKB
	c.Fleet.Hub().RepoStatus = c.Repos.OnStatus
	c.DiskUsage = diskusage.New(st, diskusage.Options{Clock: o.Clock, Log: obs.Component(log, "diskusage")})
	c.Fleet.Hub().DiskUsage = c.DiskUsage.OnReport
	c.Fleet.Hub().InstancePrune = instanceprune.New(st, obs.Component(log, "instanceprune")).Check
	c.Worktrees = worktrees.New(st, c.Audit, c.Fleet, c.Repos, c.Queue, o.Clock, obs.Component(log, "worktrees"))
	c.Worktrees.Control = c.Messages
	c.Fleet.Hub().WorktreeRemoved = c.Worktrees.OnRemoved
	launcher := inquiries.FleetLauncher{Fleet: c.Fleet, RecordingMaxBytes: func(ctx context.Context, spaceID string) int64 {
		return c.Limits.Value(ctx, nil, spaceID, limits.RecordingQuota)
	}}
	c.Inquiries = inquiries.New(st, c.Audit, o.Clock, inquiries.Options{Launcher: launcher, Gate: inquiries.ConfirmedAccount, Scan: inquiries.NewScan(st),
		OpenReview: inquiries.OpenReview(c.Human), CloseReview: inquiries.CloseReviews(c.Human), Human: c.Human,
		Noticed: c.Human.Kick, Log: obs.Component(log, "inquiries")})
	c.Human.OnFinalized(c.Inquiries.ReviewFinalized)
	c.Fleet.Hub().InquiryCall = c.Inquiries.NodeCall
	c.Repos.StopInquiryRun, c.Repos.CloseReview = launcher.Stop, inquiries.CloseReviews(c.Human)
	c.Fleet.Hub().OnConnected = func(ctx context.Context, nodeID string) {
		c.Repos.OnNodeConnected(ctx, nodeID)
		c.Inquiries.Kick() // runs it may have ended or started meanwhile, and inquiries that waited for it
	}
	c.XSpace = xspace.New(st, c.Audit, c.Changes, c.Inbox, c.Queue, c.KB, o.Clock, obs.Component(log, "xspace"))
	c.XSpace.Outbox = c.Outbox
	c.XSpace.Notified = c.Notifier.Kick
	c.XSpace.Kick = c.Human.Kick
	c.KB.OnCrossSpace = c.XSpace.OnKBDone
	c.Dreams = dream.New(st, c.Audit, c.Changes, c.Fleet, o.Clock, obs.Component(log, "dreamer"))
	c.Usage = usage.New(st, c.Audit, c.Changes, st.Path("transcripts"), c.Artifacts, obs.Component(log, "usage"))
	target, err := backup.TargetFromConfig(cfg)
	if err != nil {
		_ = st.Close()
		return nil, err
	}
	bc := cfg.Backups
	sources := backupSources(st.Dir(), artifactDir, gitBin, c.Artifacts)
	sources.HoldMemory = c.Memory.HoldMoves
	c.Backups = backup.NewService(st, c.Keyring.Wrapper(), c.Audit, c.Changes, backup.ServiceOptions{Target: target,
		Sources: sources, Config: func() []byte { b, _ := yaml.Marshal(cfg); return b },
		Schedule: bc.Enabled, Interval: bc.Interval.D(), KeepLast: bc.KeepLast, MaxAge: bc.MaxAge.D(),
		StallTimeout: bc.StallTimeout.D(), MaxDuration: bc.MaxDuration.D(), Clock: o.Clock, Log: obs.Component(log, "backup"),
		PrepareMemory: c.prepareBackupMemory, MemoryFlushTimeout: backupMemoryTimeout()})
	c.Fleet.Hub().Usage = usageWithBudgets{Service: c.Usage, limits: c.Limits}
	c.Schedules = schedule.New(st, c.Audit, c.Changes, c.Inbox, c.Queue, o.Clock, obs.Component(log, "schedule"))
	c.Schedules.Kick = c.Human.Kick
	c.Limits.OnChange = c.Human.Kick
	c.Limits.NotifyControlTx = c.Messages.NotifyControlTx // a worker slot held for the space (ADR-0131)
	c.Limits.AuditDays = cfg.Retention.AuditDays
	// Event waits (ADR-0123): a resolved wait's result is a message to its agent instance, or to control for control's
	// (T2a); the limit keys come with T4, until then the default limits apply.
	c.EventWaits = eventwaits.New(st, eventwaits.Options{Clock: o.Clock, Log: obs.Component(log, "eventwaits"), Audit: c.Audit, Changes: c.Changes,
		Kick: c.Human.Kick, Messages: waitMessages{c.Messages}, GitLabSource: events.WebhookProjectSource, SourceDisabled: events.WebhookSourceDisabled,
		SourceState: func(id string) (string, string) {
			if c.Events == nil {
				return "", ""
			}
			return c.Events.SourceState(id)
		},
		LimitsFor: func(ctx context.Context, spaceID string) eventwaits.Limits {
			return eventwaits.Limits{MaxMinutes: c.Limits.Value(ctx, nil, spaceID, limits.EventWaitMaxMinutes),
				PerInstance: c.Limits.Value(ctx, nil, spaceID, limits.EventWaitsPerInstance), PerSpace: c.Limits.Value(ctx, nil, spaceID, limits.EventWaitsPerSpace)}
		}})
	c.Queue.OnInstanceMayEnd = c.EventWaits.InstanceMayEnd
	c.KB.OnSessionEnded = c.EventWaits.InstanceMayEnd // a closed support session may end its instance
	c.Retention = retention.New(st, c.Audit, c.Changes, c.Limits, retention.Options{AuditDays: cfg.Retention.AuditDays, Clock: o.Clock, PruneEventFacts: c.EventWaits.Prune,
		PruneEventWaits: c.EventWaits.PruneWaits,
		Log:             obs.Component(log, "retention"), DeleteRecording: c.Fleet.DeleteRecording, DeleteTranscript: c.Usage.DeleteTranscript, PruneWorktrees: c.Worktrees.PruneSpace, NotifyWorktreeCleanup: c.Worktrees.NotifyCleanup,
		AfterPass: func(ctx context.Context) {
			if _, _, err := c.Attachments.GC(ctx); err != nil && ctx.Err() == nil {
				log.Warn("attachment garbage collection after retention", obs.Err(err))
			}
		}})
	c.Exports = spaceexport.New(st, c.Audit, c.Attachments.OpenContent, func(ctx context.Context, spaceID string) int64 {
		return c.Limits.Value(ctx, nil, spaceID, limits.ExportMax)
	}, o.Clock)
	c.Limits.Stop = func(ctx context.Context, actor audit.Actor, runID, reason string) error {
		_, err := c.Fleet.StopRun(ctx, actor, runID, "interrupt", reason)
		return err
	}
	c.Limits.Notify = func(ctx context.Context, spaceID, subject, body, key string, toControl bool) error {
		from := messages.From{Kind: "system", ID: "limits", Label: "Limits"}
		_, _, err := c.Messages.Send(ctx, audit.Actor{Type: audit.ActorSystem, ID: "limits"}, spaceID, from,
			messages.SendInput{To: "operators", Kind: "notification", Subject: subject, Body: body, DedupKey: key})
		if err != nil || !toControl {
			return err
		}
		_, _, err = c.Messages.Send(ctx, audit.Actor{Type: audit.ActorSystem, ID: "limits"}, spaceID, from,
			messages.SendInput{To: "control", Kind: "notification", Subject: subject, Body: body, DedupKey: key + ":control"})
		return err
	}
	c.Gateway.Gate = c.Approvals
	c.Tools = agenttools.New(agenttools.Deps{Inbox: c.Inbox, Queue: c.Queue, Attachments: c.Attachments, RequesterFiles: c.RequesterFiles, Human: c.Human, EventWaits: c.EventWaits,
		Extra: []func(*agenttools.Registry){messages.Tools(c.Messages), control.Tools(c.Fleet, c.Queue, c.Catalog), memory.Tools(c.Memory, c.Dreams.MemoryRolesOfRun), kb.Tools(c.KB), repos.Tools(c.Repos), worktrees.Tools(c.Worktrees), dream.Tools(c.Dreams), xspace.Tools(c.XSpace), inquiries.Tools(c.Inquiries)}, Upstream: c.Gateway, Gate: c.Approvals})
	// Every agent tool call counts as its run's activity for the control watchdog (ADR-0099).
	c.Fleet.Hub().Tools = c.Watchdog.Tools(c.Limits.ToolCalls(c.Tools.Dispatch))
	c.Fleet.Hub().Stage = c.Tools.Stage // the bytes of agent uploads (ADR-0109)
	c.HarborPilotWaits = harborpilot.NewGatewayWaits(c.HarborPilotBudgets, c.Fleet, wakeDeadlines)
	evOpts := events.Options{Clock: o.Clock, WebhookBaseURL: cfg.WebhookBaseURL(), WebhookPublicBaseURL: cfg.Webhooks.PublicBaseURL, Metrics: m, Waits: c.EventWaits, Log: obs.Component(log, "events"), OnAccepted: c.gatewayQuotaKick, RateFor: func(ctx context.Context, spaceID string) int64 {
		return c.Limits.Value(ctx, nil, spaceID, limits.IngestPerMinute)
	}, DepthFor: func(ctx context.Context, spaceID string) int64 {
		return c.Limits.Value(ctx, nil, spaceID, limits.EventDepth) // bounded automation across installations (SM-EVT-016)
	}}
	if ob.Enabled {
		evOpts.Origin = ob.Source // never re-ingest our own events (SM-EVT-016)
	}
	c.Events = events.New(st, c.Keyring, c.Audit, c.Changes, c.Inbox, c.Attachments, evOpts)
	c.Webhooks = webhooks.New(c.Events, webhooks.Options{TrustedProxies: c.trustedProxies(), Clock: o.Clock, Metrics: m, Log: obs.Component(log, "webhooks")})
	if err := c.Catalog.SeedBuiltins(ctx); err != nil {
		_ = st.Close()
		return nil, fmt.Errorf("seed skills: %w", err)
	}
	if err := c.Catalog.SeedStarterRoles(ctx); err != nil {
		_ = st.Close()
		return nil, fmt.Errorf("seed starter roles: %w", err)
	}
	if err := c.Events.SeedBuiltins(ctx); err != nil {
		_ = st.Close()
		return nil, fmt.Errorf("seed event templates: %w", err)
	}
	c.Health = health.New(health.Options{ExposeDetails: !cfg.IsProduction()})
	c.Health.MustRegister(
		health.StoreHealth("store", st.Health()),
		health.StoreWritable("store.writable", st.W()),
		health.DiskSpace("disk.data", cfg.DataDir, dataReserveBytes, dataReservePercent),
	)
	_ = m.Register(c.Health.Collector())
	m.ObserveFilesystem(metrics.VolumeData, cfg.DataDir)
	// SpaceMan MCP servers (ADR-0063): SpaceMan's own API as gateway tools, run in process with each server's internal
	// token. Built last, from the complete API.
	if err := c.wireSpacemanMCP(o.MCPCatalog); err != nil { //nolint:contextcheck // builds handlers; each request brings its own context
		_ = st.Close()
		return nil, fmt.Errorf("spaceman mcp: %w", err)
	}
	return c, nil
}

// SpacemanCatalog returns the SpaceMan MCP tool catalog (nil before wireSpacemanMCP).
func (c *Central) SpacemanCatalog() *spacemanmcp.Catalog {
	if c.mcpEndpoint == nil {
		return nil
	}
	return c.mcpEndpoint.Cat
}

// wireSpacemanMCP gives the gateway its SpaceMan MCP backend: the tool catalog generated from this build's API and the
// in-process handler that runs the tools.
func (c *Central) wireSpacemanMCP(shared func(build func() (*spacemanmcp.Catalog, error)) (*spacemanmcp.Catalog, error)) error {
	d := c.APIDeps()
	build := func() (*spacemanmcp.Catalog, error) {
		return spacemanmcp.Build(api.Register(http.NewServeMux(), d).OpenAPI(), d.RuleFor)
	}
	var cat *spacemanmcp.Catalog
	var err error
	if shared != nil {
		cat, err = shared(build)
	} else {
		cat, err = build()
	}
	if err != nil {
		return err
	}
	c.Gateway.Tokens = c.Auth
	h := d.InProcessHandler()
	c.wireTelegramChat(h)
	c.Gateway.Spaceman = &spacemanmcp.Backend{Cat: cat, Handler: h, Tokens: c.Auth}
	// The external MCP endpoint (ADR-0063 §External endpoint): the same catalog and executor for operators' own MCP
	// clients, behind the API's guard (api.MCPPath).
	c.mcpEndpoint = &spacemanmcp.Endpoint{Cat: cat, Handler: h, Tokens: c.Auth, Approvals: c.Approvals, Authz: c.Authz,
		Log: obs.Component(c.Log, "mcp_endpoint"),
		Record: func(ctx context.Context, ev audit.Event) error {
			return c.Store.W().TxNamed(ctx, "mcp_endpoint.call", func(tx *store.Tx) error {
				_, err := c.Audit.Append(ctx, tx, ev)
				return err
			})
		}}
	return nil
}

func (c *Central) openKeyring(ctx context.Context, environ []string) error {
	kek, err := keyring.LoadKEK(keyring.Source{Kind: c.Cfg.KEK.Source, File: c.Cfg.KEK.File, Production: c.Cfg.IsProduction(),
		DataDir: c.Cfg.DataDir, Environ: environ})
	if err != nil {
		return err
	}
	if c.Keyring, err = keyring.Load(ctx, c.Store, kek); err != nil {
		return fmt.Errorf("keyring: %w", err)
	}
	return nil
}

// The data directory's free-space reserve: below it readiness degrades (and the attention summary shows a storage problem).
const (
	dataReserveBytes   = 256 << 20
	dataReservePercent = 2
)

// shutdownGrace is how long Close lets background gateway mints, node connections and the work those started (memory
// syncs, usage, transcripts, tool calls) finish before it cancels the mints and closes the store. The two waits run
// side by side under this one grace, so a stop takes at most shutdown.timeout (30 s by default) + 5 s + the store's
// 8 s = 43 s, inside the units' TimeoutStopSec=45s.
const shutdownGrace = 5 * time.Second

// Close closes node connections, then releases storage and the data-directory lock.
func (c *Central) Close() error {
	if c.Backups != nil {
		c.Backups.Wait()
	}
	if c.Retention != nil {
		c.Retention.Wait()
	}
	if c.Fleet != nil {
		hub := c.Fleet.Hub()
		var wg sync.WaitGroup
		wg.Go(func() { hub.StopMints(shutdownGrace) })
		hub.Shutdown("central shutting down", shutdownGrace)
		wg.Wait()
		c.Fleet.Recordings().Close()
	}
	if c.Gateway != nil {
		c.Gateway.Close()
	}
	// The Telegram notifier writes its last mappings and position after its context ends: the store stays open for it.
	if c.TelegramNotify != nil && c.TelegramNotify.Started() {
		select {
		case <-c.TelegramNotify.Done():
		case <-time.After(shutdownGrace):
		}
	}
	return c.Store.Close()
}

// APIDeps returns the API dependencies.
func (c *Central) APIDeps() *api.Deps {
	trusted := c.trustedProxies()
	d := &api.Deps{Log: obs.Component(c.Log, "api"), Store: c.Store, Auth: c.Auth, Authz: c.Authz, Audit: c.Audit, Bus: c.Bus,
		Metrics: c.Metrics, Clock: c.Clock, PublicURL: c.Cfg.PublicURL, SecureCookies: strings.HasPrefix(c.Cfg.PublicURL, "https://"),
		TrustedProxies: trusted, MaxBodyBytes: c.Cfg.HTTP.MaxBodyBytes, MaxUploadBytes: c.Cfg.HTTP.MaxUploadBytes,
		StreamRevalidate: c.Cfg.Auth.StreamRevalidate.D(), StreamHeartbeat: c.Cfg.HTTP.StreamHeartbeat.D(), ExtraRules: rules(),
		CatchUps: make(chan struct{}, max(1, c.Cfg.HTTP.CatchUpConcurrency)), CatchUpWait: c.Cfg.HTTP.CatchUpWait.D(),
		Extra: []func(huma.API, *api.Deps){api.RegisterFleet(c.Fleet), api.RegisterRelocations(c.Fleet), api.RegisterRecordings(c.Fleet), api.RegisterAttachments(c.Attachments),
			api.RegisterInbox(c.Inbox), api.RegisterEvents(c.Events), api.RegisterWebhooks(c.Events, c.Webhooks),
			api.RegisterQueue(c.Queue, c.Inbox), api.RegisterRequesterFiles(c.RequesterFiles), api.RegisterWatchdog(c.Watchdog), api.RegisterHuman(c.Human), api.RegisterAccounts(c.Accounts), api.RegisterMessages(c.Messages), api.RegisterCatalog(c.Catalog, c.Store), api.RegisterGateway(c.Gateway), api.RegisterApprovals(c.Approvals), api.RegisterMemory(c.Memory), api.RegisterKB(c.KB), api.RegisterDreams(c.Dreams), api.RegisterUsage(c.Usage), api.RegisterDiskUsage(c.DiskUsage, c.Fleet), api.RegisterOIDC(c.OIDC), api.RegisterOutbox(c.Outbox), api.RegisterBackups(c.Backups), api.RegisterLimits(c.Limits, c.Schedules), api.RegisterEventWaits(c.EventWaits), api.RegisterXSpace(c.XSpace), api.RegisterRepositories(c.Repos), api.RegisterGitKeys(c.GitKeys), api.RegisterHarborPilot(c.HarborPilot, c.HarborPilotBudgets), api.RegisterRetention(c.Retention, c.Exports), api.RegisterAttention(c.attentionSources()), api.RegisterSystemStatus(c.systemSources()), api.RegisterTelegramBot(c.TelegramBot), api.RegisterTelegramSettings(c.TelegramSettings), api.RegisterTelegramLink(c.TelegramLink), api.RegisterTelegramLinkPrefs(c.TelegramLink), api.RegisterTelegramMiniApp(c.TelegramMiniApp), api.RegisterTelegramDownloads(c.TelegramDownloads, c.Attachments, c.miniAppOrigin), api.RegisterInquiries(c.Inquiries), api.RegisterMCPOAuth(c.MCPOAuth)},
		Raw: rawRoutes(c.Fleet, c.Attachments, c.Usage, c.Exports), UploadURLs: c.Attachments,
		Telegram: &api.TelegramPolicy{Ops: telegram.Ops, Watch: telegram.Watch, Sessions: c.TelegramMiniApp, MiniAppOrigin: c.miniAppOrigin,
			EnforcedApproval: c.enforcedApproval, ApprovalsInChat: c.approvalsInChat, SpaceFeature: c.telegramSpaceFeature, Confirmations: c.TelegramConfirmations}}
	d.Ready = func() bool { r, ok := c.Health.Last(); return ok && r.Status == health.StatusReady }
	if c.mcpEndpoint != nil {
		d.MCP, d.MCPOAuth = c.mcpEndpoint, c.MCPOAuth
	}
	return d
}

// attentionSources are the live inputs of the attention summary (SM-UI-003): spaces and node connections from the
// fleet, readiness and storage health, the data directory's free space and each space's attachment quota.
func (c *Central) attentionSources() *api.AttentionSources {
	return &api.AttentionSources{
		WebhookFailing: func() map[string]time.Time { return c.Webhooks.Failing() },
		Spaces: func(ctx context.Context) ([]api.AttentionSpaceRef, error) {
			l, err := c.Fleet.ListSpaces(ctx, nil)
			if err != nil {
				return nil, err
			}
			out := make([]api.AttentionSpaceRef, 0, len(l))
			for _, s := range l {
				out = append(out, api.AttentionSpaceRef{ID: s.ID, Slug: s.Slug, Name: s.Name, State: s.State, NodeID: s.NodeID})
			}
			return out, nil
		},
		Nodes: func(ctx context.Context) ([]api.AttentionNode, error) {
			l, err := c.Fleet.ListNodes(ctx)
			if err != nil {
				return nil, err
			}
			out := make([]api.AttentionNode, 0, len(l))
			for _, n := range l {
				out = append(out, api.AttentionNode{ID: n.ID, Name: n.Name, State: n.State, Connected: n.Connected, LastDisconnectAt: n.LastDisconnectAt})
			}
			return out, nil
		},
		Readiness: c.Health.Evaluate,
		StoreHealth: func() (string, string) {
			h := c.Store.Health().Status()
			return string(h.State), h.Reason
		},
		DataDir: c.Cfg.DataDir, MinFreeBytes: dataReserveBytes, MinFreePct: dataReservePercent,
		StorageQuota: func(ctx context.Context, spaceID string) int64 {
			return c.Limits.Value(ctx, nil, spaceID, limits.StorageQuota)
		},
	}
}

// systemSources are the inputs of the System page (SM-OBS-006): what central learned at start, node connections, storage
// health and live streams. No key material or key paths.
func (c *Central) systemSources() *api.SystemSources {
	return &api.SystemSources{
		StartedAt: c.StartedAt, BootID: c.BootID, PublicURL: c.Cfg.PublicURL, DataDir: c.Cfg.DataDir,
		Schema: func(ctx context.Context) (int64, int64, error) {
			return store.SchemaVersions(ctx, c.Store.ReadDB(), store.EmbeddedMigrations())
		},
		Nodes: func(ctx context.Context) (active, connected int, err error) {
			l, err := c.Fleet.ListNodes(ctx)
			if err != nil {
				return 0, 0, err
			}
			for _, n := range l {
				if n.State == "active" {
					active++
					if n.Connected {
						connected++
					}
				}
			}
			return active, connected, nil
		},
		Storage:     c.attentionSources(),
		StoreSizes:  c.Store.Sizes,
		LiveStreams: c.Metrics.SSEClients,
		Telegram:    c.TelegramBot.Status,
	}
}

// Handler is the public listener's handler: the API under /api/ and the web UI elsewhere.
//
// It routes on the request's Host (ADR-0083 §3.4.1): the Mini App host (telegram.miniapp_host, otherwise the stored
// bot's miniapp_host) gets the Mini App handler and nothing else, whatever the bot's state (404 while no bot serves
// it); every other host gets the main one. Only r.Host counts; X-Forwarded-Host is never trusted for routing.
func (c *Central) Handler(d *api.Deps) http.Handler {
	main := c.mainHandler(d)
	mini := c.miniAppHandler(d)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c.isMiniAppHost(r.Host) {
			mini.ServeHTTP(w, r)
			return
		}
		main.ServeHTTP(w, r)
	})
	// A client that stops reading must not pin a response in memory (a browser tab holding hundreds of requests it never
	// reads, with central keeping every response): writes must make progress. A client that declares a body and doesn't
	// send it must not hold a connection either: body reads must make progress, and a refusal doesn't drain the body.
	// Both guards wrap both hosts (the main host and the Mini App host).
	return httpguard.WriteProgress(httpguard.ReadProgress(h, c.Cfg.HTTP.ReadIdleTimeout.D()), c.Cfg.HTTP.WriteIdleTimeout.D(),
		// The only route that hijacks the connection (a WebSocket); the terminal stream is SSE and stays guarded.
		proto.ConnectPath)
}

// mainHandler serves the main host: the API, the node protocol, the webhooks and the web UI.
func (c *Central) mainHandler(d *api.Deps) http.Handler {
	mux := http.NewServeMux()
	apiH := d.Handler()
	mux.Handle("/api/", apiH)
	mux.Handle("/agent/", c.Fleet.AgentHandler())
	// The Telegram webhook (ADR-0083, SM-TG-004): its own route group outside the API handler and its middleware, with
	// the webhook's own checks (secret token before the body, body limit, dedupe, bounded queue). Main host only: the
	// Mini App host never routes here (miniAppHandler).
	mux.Handle(updates.WebhookPath, c.TelegramUpdates.Webhook)
	ui := c.UI
	if ui == nil {
		ui = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write([]byte("The SpaceMan web UI is not embedded in this build (build with `make build-ui`). The API is available under /api/v1.\n"))
		})
	}
	mux.Handle("/", ui)
	// The webhook sources' endpoint (ADR-0129, SM-EVT-023) does its own checks, outside the API handler and its middleware.
	// It is reachable without the sign-in in front of central. It comes before the mux, which would answer an unclean path
	// with a redirect. Main host only.
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if webhooks.IsPath(r.URL.Path) {
			c.Webhooks.ServeHTTP(w, r)
			return
		}
		// OAuth's metadata, token and revocation endpoints (ADR-0135): outside the API, whose cross-site check would refuse
		// clients without a bearer. Off, they are a plain 404 and not the web UI's page.
		if c.MCPOAuth.Handles(r.URL.Path) {
			c.MCPOAuth.ServeHTTP(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// ManagementHandler serves /healthz, /readyz and /metrics (SM-OBS-002). Bind it to a private address.
func (c *Central) ManagementHandler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /healthz", c.Health.LivenessHandler())
	mux.Handle("GET /readyz", c.Health.ReadinessHandler())
	mux.Handle("GET /metrics", c.Metrics.Handler())
	return mux
}

// publicServer is the public listener's server. It has no whole-request ReadTimeout or WriteTimeout, which would cut
// event streams: the handler bounds body reads and response writes by progress instead (httpguard), and IdleTimeout
// bounds a kept-alive connection waiting for its next request.
func (c *Central) publicServer(ctx context.Context) *http.Server {
	srv := &http.Server{Addr: c.Cfg.HTTP.Listen, Handler: c.Handler(c.APIDeps()), ReadHeaderTimeout: c.Cfg.HTTP.ReadHeaderTimeout.D(), IdleTimeout: c.Cfg.HTTP.IdleTimeout.D(), //nolint:contextcheck // handlers take their context from each request
		ErrorLog: slog.NewLogLogger(obs.Component(c.Log, "http").Handler(), slog.LevelWarn), BaseContext: func(net.Listener) context.Context { return ctx }}
	if c.Cfg.HTTP.TLSCertFile != "" {
		srv.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	return srv
}

// Serve runs every listener until ctx ends, then shuts down gracefully within the configured timeout.
func (c *Central) Serve(ctx context.Context) error {
	// The stored bot's Mini App host is read before anything listens: the router must know it from the first request
	// (the bot itself starts later, in the background). A failed read refuses to start.
	if c.TelegramBot != nil {
		if err := c.TelegramBot.LoadStoredHost(ctx); err != nil {
			return fmt.Errorf("telegram: %w", err)
		}
	}
	// The Telegram notifier's start position is read before anything can change data (the listener, the recover
	// passes, the deadline loop): a change made from here on is delivered once it runs. A failure only costs the lazy
	// start at Run.
	if c.TelegramNotify != nil {
		if err := c.TelegramNotify.Prime(ctx); err != nil {
			c.Log.Warn("telegram notifier: reading the start position failed; it starts when it runs", slog.String("error", err.Error()))
		}
	}
	srv := c.publicServer(ctx)
	errc := make(chan error, 2)
	go func() {
		var err error
		if c.Cfg.HTTP.TLSCertFile != "" {
			err = srv.ListenAndServeTLS(c.Cfg.HTTP.TLSCertFile, c.Cfg.HTTP.TLSKeyFile)
		} else {
			err = srv.ListenAndServe()
		}
		errc <- fmt.Errorf("http %s: %w", c.Cfg.HTTP.Listen, err)
	}()
	var mgmt *http.Server
	if c.Cfg.HTTP.ManagementListen != "" {
		mgmt = &http.Server{Addr: c.Cfg.HTTP.ManagementListen, Handler: c.ManagementHandler(), ReadHeaderTimeout: 10 * time.Second}
		go func() { errc <- fmt.Errorf("management %s: %w", c.Cfg.HTTP.ManagementListen, mgmt.ListenAndServe()) }()
	}
	// Executions that were running when central stopped have an unknown outcome; they are marked, never retried.
	if n, err := c.Approvals.Recover(ctx); err != nil {
		return fmt.Errorf("recover approval executions: %w", err)
	} else if n > 0 {
		c.Log.Warn("approved executions interrupted by a restart", slog.Int("count", n))
	}
	if err := c.Backups.Recover(ctx); err != nil {
		return fmt.Errorf("recover backup runs: %w", err)
	}
	go c.Backups.Run(ctx)
	if err := c.Retention.Recover(ctx); err != nil {
		return fmt.Errorf("recover retention passes: %w", err)
	}
	c.Retention.Bind(ctx)
	go c.Health.Run(ctx, 15*time.Second)
	go c.housekeeping(ctx)
	go c.uploadSpooledArtifacts(ctx)
	go c.reconcileRecordings(ctx)
	if err := c.Human.Recover(ctx); err != nil {
		return fmt.Errorf("schedule human-action reminders: %w", err)
	}
	// One timer for the earliest human-action deadline (expiry, reminder, escalation, notification hold) and approval
	// expiry, woken by changes; its first round routes responses stranded while central was down (SM-HUM-009/011).
	// Schedules and task deadlines share the timer (SM-LIMIT-003): nothing polls per schedule, task or space.
	go c.Human.Run(ctx, c.deadlines()...)
	go c.Notifier.Run(ctx)
	// The control watchdog: one pass a minute over the active spaces with a live control (ADR-0099).
	go c.Watchdog.Run(ctx)
	// Telegram links: the cache loads before the dispatcher's workers run, so the first update already sees them.
	c.TelegramLinks.Start(ctx)
	// Telegram updates: the dispatcher's workers (the webhook answers 503 until they run).
	go c.TelegramUpdates.Run(ctx)
	// The configured bot comes up (getMe, commands, menu button, setWebhook or polling) outside any transaction.
	go c.TelegramBot.Start(ctx)
	// Telegram settings: the cache reloads on every published change.
	go c.TelegramSettings.Run(ctx)
	// Telegram notifications: starts at the position Prime read; sends nothing while the bot is off.
	go func() { _ = c.TelegramNotify.Run(ctx) }()
	// Relocations in progress resume where they stopped; retained source folders are deleted when their retention ends.
	go c.Fleet.RunRelocations(ctx)
	// Event waits: the end check of every instance with open waits or unread results, for ends central did not see.
	go func() {
		if err := c.EventWaits.SettleSpace(ctx, ""); err != nil && ctx.Err() == nil {
			c.Log.Warn("event waits: end check at start", obs.Err(err))
		}
	}()
	// Terminal takeovers end when their holder stops renewing them (one timer; SM-UI-004).
	go c.Fleet.RunTakeovers(ctx)
	go c.KB.Run(ctx)
	c.Repos.Bind(ctx)
	go c.Dreams.Run(ctx)
	// Inquiries: queued ones start, ends are taken into account, and runs nobody waits for are stopped (ADR-0130).
	go c.Inquiries.Run(ctx)
	c.Supervisor.Bind(ctx)
	// Notices deferred while a space was paused that a resume did not get to send before central stopped (SM-EVT-014).
	go c.Supervisor.FlushDeferred(ctx)
	go c.Supervisor.ArmIdleTimers(ctx)
	go events.NewManager(c.Events, c.Log).Run(ctx)
	// Refused webhook requests are summed up in the audit log (ADR-0129).
	go c.auditWebhookRefusals(ctx)
	c.Outbox.RefreshMetrics(ctx)
	if ob := c.Cfg.Events.Outbound; ob.Enabled {
		// Publication is separate from inbound subscriptions (SM-OBS-005) and never runs inside a transaction.
		go c.Outbox.Run(ctx, outbox.PulseDialer(outbox.PulseConfig{URL: ob.URL, CredsFile: ob.CredsFile, CAFile: ob.CAFile, Source: ob.Source}, c.Log))
	}
	c.Health.MarkReady()
	c.Log.Info("spaceman serving", slog.String("listen", c.Cfg.HTTP.Listen), slog.String("management", c.Cfg.HTTP.ManagementListen),
		slog.String("public_url", c.Cfg.PublicURL), slog.String("boot_id", c.BootID))

	var runErr error
	select {
	case <-ctx.Done():
	case runErr = <-errc:
	}
	c.Health.MarkStopping()
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.Cfg.Shutdown.Timeout.D())
	defer cancel()
	_ = srv.Shutdown(sctx)
	if mgmt != nil {
		_ = mgmt.Shutdown(sctx)
	}
	if runErr != nil && !errors.Is(runErr, http.ErrServerClosed) {
		return runErr
	}
	return nil
}

// housekeeping purges expired sessions, one-time tokens and idempotency records hourly (one goroutine for the whole
// process, SM-ARCH-004).
func (c *Central) housekeeping(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		if err := c.Auth.PurgeExpired(ctx); err != nil && ctx.Err() == nil {
			c.Log.Warn("purge expired auth records", obs.Err(err))
		}
		if _, err := c.OIDC.PurgeStates(ctx); err != nil && ctx.Err() == nil {
			c.Log.Warn("purge expired sign-in states", obs.Err(err))
		}
		if err := mcpoauth.Purge(ctx, c.Store, c.MCPOAuth); err != nil && ctx.Err() == nil {
			c.Log.Warn("purge MCP OAuth records", obs.Err(err))
		}
		if _, err := c.Events.PurgeDeliveries(ctx); err != nil && ctx.Err() == nil {
			c.Log.Warn("purge event deliveries", obs.Err(err))
		}
		if _, err := c.Events.CleanWebhooks(ctx); err != nil && ctx.Err() == nil {
			c.Log.Warn("clean up webhook events", obs.Err(err))
		}
		if _, err := c.Outbox.Purge(ctx); err != nil && ctx.Err() == nil {
			c.Log.Warn("purge published events", obs.Err(err))
		}
		if rows, blobs, err := c.Attachments.GC(ctx); err != nil && ctx.Err() == nil {
			c.Log.Warn("attachment garbage collection", obs.Err(err))
		} else if rows+int64(blobs) > 0 {
			c.Log.Info("attachment garbage collection", slog.Int64("uploads", rows), slog.Int("contents", blobs))
		}
		_ = c.Store.W().TxNamed(ctx, "api.idempotency_purge", func(tx *store.Tx) error {
			_, err := tx.Q.PurgeIdempotency(ctx, tx.NowMicros())
			return err
		})
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// SpecDeps returns API dependencies for OpenAPI generation only: every operation group is registered, nothing runs.
func SpecDeps() *api.Deps {
	return &api.Deps{ExtraRules: rules(), Extra: []func(huma.API, *api.Deps){api.RegisterFleet(nil), api.RegisterRelocations(nil), api.RegisterRecordings(nil),
		api.RegisterAttachments(nil), api.RegisterInbox(nil), api.RegisterEvents(nil), api.RegisterWebhooks(nil, nil), api.RegisterQueue(nil, nil), api.RegisterRequesterFiles(nil), api.RegisterWatchdog(nil),
		api.RegisterHuman(nil), api.RegisterAccounts(nil), api.RegisterMessages(nil), api.RegisterCatalog(nil, nil), api.RegisterGateway(nil), api.RegisterApprovals(nil), api.RegisterMemory(nil), api.RegisterKB(nil), api.RegisterDreams(nil), api.RegisterUsage(nil), api.RegisterDiskUsage(nil, nil), api.RegisterOIDC(nil), api.RegisterOutbox(nil), api.RegisterBackups(nil), api.RegisterLimits(nil, nil), api.RegisterEventWaits(nil), api.RegisterXSpace(nil), api.RegisterRepositories(nil), api.RegisterGitKeys(nil), api.RegisterHarborPilot(nil, nil), api.RegisterRetention(nil, nil), api.RegisterAttention(nil), api.RegisterSystemStatus(nil), api.RegisterTelegramBot(nil), api.RegisterTelegramSettings(nil), api.RegisterTelegramLink(nil), api.RegisterTelegramLinkPrefs(nil), api.RegisterTelegramMiniApp(nil), api.RegisterTelegramDownloads(nil, nil, nil), api.RegisterInquiries(nil), api.RegisterMCPOAuth(nil)},
		Raw: rawRoutes(nil, nil, nil, nil)}
}

// rawRoutes are the API's plain HTTP routes (Deps.Raw): streams and downloads. SpecDeps lists them too, so the
// Telegram classification test sees exactly the routes central serves.
func rawRoutes(f *fleet.Service, att *attachments.Service, us *usage.Service, exp *spaceexport.Service) []api.RawRoute {
	return append(api.RecordingStreams(f), api.AttachmentContent(att), api.TranscriptDownload(us), api.SpaceExportDownload(exp))
}

// rules merges the authorization rules of every feature's operations.
func rules() map[string]api.Rule {
	out := map[string]api.Rule{}
	for _, m := range []map[string]api.Rule{api.FleetRules, api.RelocationRules, api.RecordingRules, api.AttachmentRules, api.InboxRules, api.EventRules, api.WebhookRules, api.QueueRules, api.RequesterFileRules, api.WatchdogRules, api.HumanRules, api.HumanTypePermissionRules, api.AccountRules, api.MessageRules, api.CatalogRules, api.GatewayRules, api.ApprovalRules, api.MemoryRules, api.KBRules, api.DreamRules, api.UsageRules, api.DiskUsageRules, api.OIDCRules, api.OutboxRules, api.BackupRules, api.LimitRules, api.EventWaitRules, api.XSpaceRules, api.RepositoryRules, api.GitKeyRules, api.HarborPilotRules, api.RetentionRules, api.AttentionRules, api.SystemStatusRules, api.TelegramBotRules, api.TelegramSettingsRules, api.TelegramLinkRules, api.TelegramLinkPrefsRules, api.TelegramMiniAppRules, api.TelegramDownloadRules, api.InquiryRules, api.MCPOAuthRules} {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}

// approverStillAuthorized rechecks, before an approved operation runs, that the person who approved it may still
// decide approvals in the space: the user is active, the API token they used (if any) is not revoked, the root token
// is current, and the policy still grants approval:decide (SM-APPR-003).
func (c *Central) approverStillAuthorized(ctx context.Context, by audit.Actor, spaceID string) bool {
	if c.Authz == nil {
		return false
	}
	var subjects []string
	switch by.Type {
	case audit.ActorRoot:
		rt, err := c.Store.R().GetActiveRootToken(ctx)
		if err != nil || rt.ID != by.ID {
			return false
		}
		subjects = []string{auth.RootSubject(by.ID)}
	case audit.ActorUser:
		if strings.HasPrefix(by.Via, auth.ViaSpacemanMCP) {
			// An agent acting through a SpaceMan MCP server is never an approver (ADR-0063).
			return false
		}
		if linkID, ok := strings.CutPrefix(by.Via, audit.ViaTelegram); ok {
			// Decided through a Telegram link (ADR-0083 §3.2 change 5): the link must still be active, for the same
			// user, who is enabled, and its capped subject must still allow it, intersected with the user's grants.
			p, err := c.Auth.TelegramPrincipal(ctx, linkID, auth.TelegramOptions{SSOGrants: c.telegramSSOGrants()})
			if err != nil || p.User.ID != by.ID || p.Limited {
				return false
			}
			// Only enforced approvals reach this check, and from Telegram they are decided only with the space's
			// opt-in (ADR-0083 decision 14): withdrawing it, or hiding the space from Telegram, also ends approvals
			// already decided in chat.
			if !c.approvalsInChat(ctx, spaceID) {
				return false
			}
			return c.Authz.AllowedAll(p.Subjects(), spaceID, authz.ApprovalDecide)
		}
		u, err := c.Store.R().GetUser(ctx, by.ID)
		if err != nil || u.DisabledAt.Valid {
			return false
		}
		subjects = []string{auth.UserSubject(by.ID)}
		if strings.HasPrefix(by.Via, "sso:") {
			// Decided in an SSO session: its SSO-mapped grants count, as they did for the decision.
			subjects = []string{auth.SSOSubject(by.ID)}
		}
		if tok, ok := strings.CutPrefix(by.Via, "api_token:"); ok {
			t, err := c.Store.R().GetAPIToken(ctx, tok)
			if err != nil || t.RevokedAt.Valid || t.Purpose != "" || t.McpClientID != "" {
				return false
			}
			subjects = append([]string{auth.TokenSubject(tok)}, subjects...)
		}
	default:
		return false
	}
	return c.Authz.AllowedAll(subjects, spaceID, authz.ApprovalDecide)
}

// enforcedApproval reports whether an enforced approval (ADR-0024) stands behind an approval action, for the Telegram
// respond rule. The approvals package asks with the dedup key "approval:<id>" before it links its row to the action, so
// that key alone counts too: in that window the action is never taken for advisory. The review of an inquiry counts as
// well.
func (c *Central) enforcedApproval(ctx context.Context, a *human.Action) (bool, error) {
	if human.DecidedElsewhere(a.DedupKey) {
		return true, nil
	}
	if c.Approvals == nil {
		return true, nil
	}
	return c.Approvals.Enforced(ctx, a.ID)
}

// approvalsInChat reports whether a space lets enforced approvals be decided in the chat with a second confirmation:
// visible to Telegram with enforced_approvals = confirm. It reads the store, not the settings cache, so turning the
// opt-in off applies to the very next request.
func (c *Central) approvalsInChat(ctx context.Context, spaceID string) bool {
	if c.TelegramSettings == nil {
		return false
	}
	sp, err := c.TelegramSettings.GetSpace(ctx, spaceID)
	return err == nil && sp.Visible() && sp.EnforcedApprovals == tgsettings.ApprovalsConfirm
}

// telegramSpaceFeature reports whether a space has a Telegram feature on: visible to Telegram with the feature's
// setting set. Only terminal_watch exists; any other name is off. It reads the store, not the settings cache, so turning
// the setting off applies to the very next request and to a live stream's next re-check.
func (c *Central) telegramSpaceFeature(ctx context.Context, spaceID, feature string) bool {
	if feature != api.TelegramFeatureTerminalWatch || c.TelegramSettings == nil {
		return false
	}
	sp, err := c.TelegramSettings.GetSpace(ctx, spaceID)
	return err == nil && sp.Visible() && sp.TerminalWatch
}

// telegramSSOGrants is the link_sso_grants setting (off when unwired).
func (c *Central) telegramSSOGrants() bool {
	return c.TelegramSSOGrants != nil && c.TelegramSSOGrants()
}

// usageWithBudgets stores usage, then checks the run's budgets: a warning is sent once when a budget passes its
// warning share or its limit (budgets never stop a run).
type usageWithBudgets struct {
	*usage.Service
	limits *limits.Service
}

func (u usageWithBudgets) Report(ctx context.Context, nodeID string, rep proto.UsageReport) (proto.UsageAck, bool) {
	ack, settled := u.Service.Report(ctx, nodeID, rep)
	u.limits.OnUsage(ctx, rep.RunID)
	return ack, settled
}

// newTelegramNotifier builds the notifier from the services the bot already runs on. Its sender is the live bot's,
// fetched for each window, so it never holds one from before a (re)start; nothing is sent while the bot is off.
func (c *Central) newTelegramNotifier(log *slog.Logger) *tgnotify.Notifier {
	users := func(ctx context.Context, id string) (bool, error) {
		u, err := c.Auth.Get(ctx, id)
		if err != nil {
			return false, err
		}
		// Like the link's principal: a disabled user, or one who must still enroll MFA, acts for nobody.
		return u.Enabled && (!u.MFARequired || u.MFAEnrolled), nil
	}
	links := tgnotify.NewLinks(c.Store, c.Bus, users, obs.Component(log, "telegram.notify"), 0)
	links.OnChange = c.Human.Kick // a changed zone or digest time moves the next digest: the deadline loop looks again
	// Chat layout per link (ADR-0089): with the link's threads mode on (or auto while the bot has topics enabled), each
	// space gets a topic in the link's private chat. Both inputs are read from memory at send time.
	var notifier *tgnotify.Notifier // set below; MayRead runs only at rename time, after construction
	c.TelegramTopics = tgtopics.New(tgtopics.Options{
		MayRead: func(linkID string, chatID int64, spaceID string) bool {
			return notifier != nil && notifier.MayRead(linkID, chatID, spaceID)
		},
		Store: tgtopics.StoreTopics{S: c.Store},
		Mode: func(linkID string) string {
			return links.ThreadsMode(linkID, c.TelegramSettings.Current().NotificationDefaults)
		},
		BotTopics: c.TelegramBot.HasTopics,
		Sender:    func() *sender.Sender { return c.TelegramBot.Sender() },
		SpaceName: func(ctx context.Context, spaceID string) string {
			sp, err := c.Store.R().GetSpace(ctx, spaceID)
			if err != nil {
				return ""
			}
			return sp.Name
		},
		Now: c.Clock.Now, Log: obs.Component(log, "telegram.topics"),
	})
	notifier = tgnotify.New(tgnotify.Options{
		Topics: c.TelegramTopics,
		Feed:   tgnotify.StoreFeed{S: c.Store}, Reader: tgnotify.StoreReader{S: c.Store, Human: c.Human}, Authz: c.Authz, Policy: c.TelegramSettings,
		Links: links, Sender: c.TelegramBot.Sender,
		// The pinned Needs-you summary (ADR-0089): the Mini App's cross-space page, or its direct link without the host.
		Pending:     tgnotify.StorePending(c.Store),
		Perms:       tgnotify.StorePerms(c.Human),
		NeedsURL:    func() string { return c.telegramPageURL("/human") },
		NeedsLink:   func() string { return c.telegramStartAppLink("needs") },
		SpaceLink:   func(spaceID string) string { return c.telegramStartAppLink("space-" + spaceID) },
		BotUsername: func() string { return c.TelegramBot.Username() },
		Store:       tgnotify.StoreMappings{S: c.Store}, Cursors: tgnotify.StoreCursors{S: c.Store}, Bus: c.Bus, Log: obs.Component(log, "telegram.notify"), Now: c.Clock.Now,
		// A human action's card opens the action in the Mini App (the chat's forms use the same URL); other cards have no
		// Open in app button.
		ItemURL: c.cardAppURL})
	return notifier
}

// gatewayQuotaKick brings the gateway re-check forward when a subscription on the harbor-pilot-quota template accepts
// Harbor Pilot's quota.window.recovered (ADR-0079 decision 9). The event only says "read the board again".
func (c *Central) gatewayQuotaKick(slug string, e eventtemplate.Event) {
	if slug == "harbor-pilot-quota" && e.Subject == "evt.harborpilot.quota.window.recovered" && c.HarborPilotWaits != nil {
		c.HarborPilotWaits.Kick()
	}
}

// deadlines are the jobs of the one deadline timer: each names the earliest time it has work and does the work due.
func (c *Central) deadlines() []human.Deadline {
	return []human.Deadline{
		{Name: "approvals", Next: c.Approvals.NextExpiry, Due: c.Approvals.Expire},
		{Name: "schedules", Next: c.Schedules.Next, Due: c.Schedules.Due},
		{Name: "task_deadlines", Next: c.Limits.NextDeadline, Due: c.Limits.Deadlines},
		// Free worker slots of full nodes go to the space whose turn it is (ADR-0131).
		{Name: "node_slots", Next: c.Limits.NextSlots, Due: c.Limits.SlotsDue},
		{Name: "xspace", Next: c.XSpace.NextDeadline, Due: c.XSpace.Expire},
		// Harbor Pilot run tokens (ADR-0060): queued revocations, and runs a node left unknown past its lease.
		{Name: "gateway_revocations", Next: c.HarborPilotRuns.NextRevocation, Due: c.HarborPilotRuns.RevokeDue},
		{Name: "gateway_lease_sweep", Next: c.Fleet.NextGatewayLeaseSweep, Due: c.Fleet.SweepGatewayLeases},
		// Runs counted as live whose process is gone (a node agent restart, a lost lease) end as lost (ADR-0074).
		{Name: "stale_run_sweep", Next: c.Fleet.NextStaleRunSweep, Due: c.Fleet.SweepStaleRuns},
		// Nodes disconnected past nodes.offline_event_grace: fleet.node.disconnected, once per outage (ADR-0108).
		{Name: "node_offline", Next: c.Fleet.NextNodeOffline, Due: c.Fleet.NodeOfflineDue},
		// Runs at a usage limit: parked after the keep-alive, resumed at the reset, released after the maximum wait (ADR-0079).
		{Name: "limit_waits", Next: c.Fleet.NextLimitWait, Due: c.Fleet.LimitWaitsDue},
		// Runs idle at a transient API error: one retry prompt after a while, at most two per episode (ADR-0111).
		{Name: "failure_retries", Next: c.Fleet.NextFailureRetry, Due: c.Fleet.FailureRetriesDue},
		// Runs that stay stopped at an API error with nothing left to continue them: control told once per turn (ADR-0128).
		{Name: "uncontinued_runs", Next: c.Fleet.NextUncontinuedRun, Due: c.Fleet.UncontinuedRunsDue},
		// Agents' event waits past their timeout resolve as timed out, up to 100 a round (ADR-0123 §6.1).
		{Name: "event_waits", Next: c.EventWaits.Next, Due: c.EventWaits.Due},
		// Gateway usage-limit holds: their reset estimated from Harbor Pilot, re-read every 15 minutes (ADR-0079 decision 9).
		{Name: "gateway_waits", Next: c.HarborPilotWaits.Next, Due: c.HarborPilotWaits.Due},
		// Holds whose reset is far away: the space's people get one human action each (ADR-0079 Q5). A limit report wakes it.
		{Name: "usage_limit_people", Due: func(ctx context.Context) (int, error) {
			// Pool-exhausted notices whose action wasn't created yet (a crash, the space's open-action cap) are raised again here.
			n, err := c.Supervisor.TellPoolExhausted(ctx)
			m, err2 := c.Supervisor.TellLongHolds(ctx)
			return n + m, errors.Join(err, err2)
		}},
		// Ended gateway runs' usage, read back from Harbor Pilot (HP-T5).
		{Name: "gateway_usage", Next: c.HarborPilotRuns.NextUsageRead, Due: c.HarborPilotRuns.ReadDueUsage},
		// The daily retention pass (ADR-0045): one due time for the whole installation, never per space.
		{Name: "retention", Next: c.Retention.Next, Due: c.Retention.Due},
		// The Telegram digest, at each linked user's own wall-clock time: it reads memory and only enqueues (ADR-0083).
		{Name: "telegram.digest", Next: c.TelegramNotify.NextDigest, Due: c.TelegramNotify.DigestDue},
	}
}
