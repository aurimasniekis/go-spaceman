// Command spaceman-agent is the SpaceMan node daemon. It connects outbound to central, keeps a local durable
// execution journal, supervises runs through herdr-core and enforces execution leases (docs/GOAL.md §6).
package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/aurimasniekis/go-spaceman/internal/agent"
	"github.com/aurimasniekis/go-spaceman/internal/buildinfo"
	"github.com/aurimasniekis/go-spaceman/internal/config"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/harness"
	"github.com/aurimasniekis/go-spaceman/internal/harness/dist"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/runner/hc"
)

func main() {
	if err := newRoot().Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "spaceman-agent:", err)
		os.Exit(1)
	}
}

type globals struct{ configPath string }

func newRoot() *cobra.Command {
	g := &globals{}
	root := &cobra.Command{Use: "spaceman-agent", Short: "SpaceMan node agent", SilenceUsage: true, SilenceErrors: true}
	root.PersistentFlags().StringVarP(&g.configPath, "config", "c", os.Getenv("SPACEMAN_AGENT_CONFIG"), "configuration file (env SPACEMAN_AGENT_CONFIG)")
	root.AddCommand(versionCmd(), enrollCmd(g), runCmd(g), runnerHostCmd(g), checkCmd(g), installHelperCmd(g), launchCmd(), leaseGuardCmd(), mcpBridgeCmd(), hookCmd(), statuslineCmd())
	return root
}

func versionCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{Use: "version", Short: "Print build information", RunE: func(cmd *cobra.Command, _ []string) error {
		return buildinfo.Print(cmd.OutOrStdout(), asJSON)
	}}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

func (g *globals) load() (*config.AgentConfig, *slog.Logger, error) {
	cfg, err := config.LoadAgent(g.configPath, os.Environ())
	if err != nil {
		return nil, nil, err
	}
	log, _ := obs.NewLogger(os.Stderr, cfg.Log)
	return cfg, log.With(slog.String(obs.FieldServiceName, "spaceman-agent")), nil
}

func httpClient(cfg *config.AgentConfig) (*http.Client, error) {
	if cfg.Central.CAFile == "" {
		return &http.Client{Timeout: 0}, nil
	}
	pem, err := os.ReadFile(cfg.Central.CAFile)
	if err != nil {
		return nil, err
	}
	pool, err := x509.SystemCertPool()
	if err != nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pem) {
		return nil, errors.New("central.ca_file: no certificates")
	}
	return &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool}}}, nil
}

// claudeOptions opens the managed Claude Code cache (<data_dir>/harness/claude-code) when harness.claude.manage is on
// (ADR-0077).
func claudeOptions(cfg *config.AgentConfig, log *slog.Logger) (agent.ClaudeOptions, error) {
	cc := cfg.Harness.Claude
	o := agent.ClaudeOptions{Channel: cc.Channel, DownloadTimeout: cc.DownloadTimeout.D(), KeepPinned: cc.CacheKeepPinned, SelfUpdate: cc.SelfUpdate,
		TrustedManagedSettings: slices.Clone(cc.TrustedManagedSettings)}
	if !cc.Manage {
		return o, nil
	}
	m, err := dist.New(dist.Options{
		Dir: filepath.Join(cfg.DataDir, "harness", "claude-code"), BaseURL: cc.BaseURL, Keep: cc.CacheKeep,
		Refresh: cc.Refresh.D(), DownloadTimeout: cc.DownloadTimeout.D(), Log: obs.Component(log, "claude-code"),
	})
	if err != nil {
		return o, fmt.Errorf("harness.claude: %w", err)
	}
	o.Dist = m
	return o, nil
}

func enrollCmd(g *globals) *cobra.Command {
	var token string
	var force bool
	cmd := &cobra.Command{
		Use:   "enroll",
		Short: "Exchange a one-time enrollment token for this node's credential (written 0600 to central.credential_file)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, _, err := g.load()
			if err != nil {
				return err
			}
			if token == "" {
				token = strings.TrimSpace(os.Getenv("SPACEMAN_ENROLL_TOKEN"))
			}
			if token == "" {
				return errors.New("--token (or SPACEMAN_ENROLL_TOKEN) is required")
			}
			if _, err := os.Stat(cfg.Central.CredentialFile); err == nil && !force {
				return fmt.Errorf("%s exists; pass --force to replace this node's credential", cfg.Central.CredentialFile)
			}
			hcl, err := httpClient(cfg)
			if err != nil {
				return err
			}
			body, _ := json.Marshal(map[string]string{"token": token})
			ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
			defer cancel()
			req, _ := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(cfg.Central.URL, "/")+fleet.EnrollPath, bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			res, err := hcl.Do(req)
			if err != nil {
				return err
			}
			defer res.Body.Close()
			b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<16))
			if res.StatusCode != http.StatusOK {
				return fmt.Errorf("enrollment refused: %s", res.Status)
			}
			var er fleet.EnrollResult
			if err := json.Unmarshal(b, &er); err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(cfg.Central.CredentialFile), 0o700); err != nil {
				return err
			}
			if err := os.WriteFile(cfg.Central.CredentialFile, []byte(er.Credential+"\n"), 0o600); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Enrolled as node %s (%s). Credential written to %s.\n", er.NodeName, er.NodeID, cfg.Central.CredentialFile)
			return nil
		},
	}
	cmd.Flags().StringVar(&token, "token", "", "enrollment token (spaceman_en_…)")
	cmd.Flags().BoolVar(&force, "force", false, "replace an existing credential")
	return cmd
}

// coreStartAfter is how long herdr-core may be away before the agent starts it again.
const coreStartAfter = 3 * time.Second

func runCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "run",
		Short: "Run the node agent",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, log, err := g.load()
			if err != nil {
				return err
			}
			cred, err := os.ReadFile(cfg.Central.CredentialFile)
			if err != nil {
				return fmt.Errorf("read node credential (run `spaceman-agent enroll` first): %w", err)
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			self, err := os.Executable()
			if err != nil {
				return err
			}
			client, reconnect, release, err := openCore(ctx, cfg, obs.Component(log, "hc"))
			if err != nil {
				if ctx.Err() != nil {
					return nil // stopped while it waited for the core
				}
				return fmt.Errorf("herdr-core: %w", err)
			}
			defer release()
			// When another core answers, the agent ends with an error: its service manager starts it again, and that start
			// reconciles every run by its label.
			runCtx, fatal := context.WithCancelCause(ctx)
			defer fatal(nil)
			reconnect.CoreChanged = fatal
			rn := hc.NewReconnecting(runCtx, client, reconnect)
			defer rn.Close()
			j, err := agent.OpenJournal(ctx, filepath.Join(cfg.DataDir, "journal"), obs.Component(log, "journal"), nil)
			if err != nil {
				return err
			}
			defer j.Close()
			hcl, err := httpClient(cfg)
			if err != nil {
				return err
			}
			defCols, defRows, _ := config.ParseTerminalSize(cfg.Runner.TerminalSize) // validated with the configuration
			claude, err := claudeOptions(cfg, log)
			if err != nil {
				return err
			}
			if claude.Dist != nil {
				defer claude.Dist.Close() // after the agent: launches waiting for a download fail
			}
			var helper func() (string, error)
			if cfg.Runner.Mode == config.RunnerExternal {
				// Runs outlive this binary's file, so they are launched with its root-owned helper entry (ADR-0127). Without
				// one the agent still runs and adopts, and refuses each launch.
				helper = func() (string, error) { return selfHelper(cfg.Runner.HelpersDir) }
				if _, err := helper(); err != nil {
					log.Error("launches are refused", obs.Err(err))
				}
			}
			a := agent.New(j, agent.Options{
				DataDir: cfg.DataDir, CentralURL: cfg.Central.URL, Credential: strings.TrimSpace(string(cred)), HTTPClient: hcl, Runner: rn,
				RunnerInfo: proto.RunnerInfo{Kind: "herdr-core", Version: client.Hello().Version, CoreID: client.Hello().Core.ID,
					Mode: string(cfg.Runner.Mode)},
				HarnessBinaries: map[string]string{harness.KindClaude: cfg.Harness.ClaudeBinary, harness.KindCodex: cfg.Harness.CodexBinary},
				AgentBinary:     self, Helper: helper, BridgeSocket: filepath.Join(filepath.Dir(cfg.Runner.Socket), "bridge.sock"), Capacity: cfg.Capacity, JournalRetention: cfg.JournalRetention.D(),
				NoMemoryFastForward: noMemoryFastForward(cfg), EnvPassthrough: cfg.Harness.EnvPassthrough,
				ReconnectMax: cfg.Central.ReconnectMax.D(), Log: log, DefaultCols: defCols, DefaultRows: defRows, Claude: claude,
				DiskUsage:            diskUsageOptions(cfg),
				InstancePrune:        &agent.InstancePruneOptions{Retention: cfg.InstanceRetention.D()},
				DreamUnreadRetention: cfg.DreamUnreadRetention.D(),
			})
			log.Info("spaceman-agent starting", slog.String("central", cfg.Central.URL), slog.String("hc_core", client.Hello().Core.ID),
				slog.String("hc_version", client.Hello().Version), slog.String("runner_mode", string(cfg.Runner.Mode)))
			if err := a.Run(runCtx); err != nil {
				return err
			}
			if ctx.Err() == nil {
				if cause := context.Cause(runCtx); cause != nil {
					return fmt.Errorf("herdr-core: %w", cause)
				}
			}
			return nil
		},
	}
}

// diskUsageOptions maps disk_usage (ADR-0121) to the agent option; interval 0 keeps the option, so the node reports the
// measurement as off.
func diskUsageOptions(cfg *config.AgentConfig) *agent.DiskUsageOptions {
	return &agent.DiskUsageOptions{Interval: cfg.DiskUsage.Interval.D(), Budget: cfg.DiskUsage.Budget.D(),
		MaxEntriesPerSecond: cfg.DiskUsage.MaxEntriesPerSecond}
}

// noMemoryFastForward maps memory.fast_forward (ADR-0094's kill switch) to the agent option, which is its negation.
func noMemoryFastForward(cfg *config.AgentConfig) bool { return !cfg.Memory.FastForward }

func launchCmd() *cobra.Command {
	var secrets string
	var exact bool
	cmd := &cobra.Command{
		Use:    "launch --secrets-file FILE [--exact-env] -- COMMAND [ARGS…]",
		Short:  "Internal: launcher shim (reads and unlinks the run's secret file, then execs the harness)",
		Hidden: true,
		Args:   cobra.MinimumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if exact {
				return agent.LaunchExact(secrets, args)
			}
			return agent.LaunchShim(secrets, args)
		},
	}
	cmd.Flags().StringVar(&secrets, "secrets-file", "", "per-run secret file")
	cmd.Flags().BoolVar(&exact, "exact-env", false, "start COMMAND with the file's variables and no others (inquiry runs)")
	return cmd
}

func leaseGuardCmd() *cobra.Command {
	var file string
	cmd := &cobra.Command{
		Use:    "lease-guard --lease-file FILE",
		Short:  "Internal: parent terminal of a space's runs; exits when the lease file expires (ADR-0017)",
		Hidden: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGTERM)
			defer stop()
			err := agent.LeaseGuard(ctx, file, time.Now)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(3)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&file, "lease-file", "", "lease file written by the agent")
	return cmd
}

func mcpBridgeCmd() *cobra.Command {
	var run, socket string
	var inquiry bool
	cmd := &cobra.Command{
		Use:    "mcp-bridge --run RUN --socket SOCKET",
		Short:  "Internal: stdio MCP server that forwards the harness's SpaceMan tool calls to the node agent",
		Hidden: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if inquiry {
				return agent.MCPInquiryBridge(cmd.Context(), os.Stdin, os.Stdout, run, socket)
			}
			return agent.MCPBridge(cmd.Context(), os.Stdin, os.Stdout, run, socket)
		},
	}
	cmd.Flags().StringVar(&run, "run", "", "run ID")
	cmd.Flags().StringVar(&socket, "socket", "", "agent bridge socket")
	cmd.Flags().BoolVar(&inquiry, "inquiry", false, "serve an inquiry run: its own tools only")
	return cmd
}

func hookCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "hook", Short: "Internal: hooks SpaceMan sets in the harnesses it launches", Hidden: true}
	cmd.AddCommand(&cobra.Command{
		Use:   "permission-request",
		Short: "Claude Code PermissionRequest hook: deny every permission dialog and point the model at spaceman_human_ask (ADR-0068)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return harness.ClaudePermissionRequestHook(cmd.InOrStdin(), cmd.OutOrStdout())
		},
	})
	var run, socket string
	stop := &cobra.Command{
		Use:   "stop-failure --run RUN --socket SOCKET",
		Short: "Claude Code StopFailure hook: tell the node agent the error class so it scans for a usage limit at once",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			// Best effort, never an error: Claude Code ignores the hook's result and must not be held up by it.
			agent.StopFailureHook(cmd.Context(), cmd.InOrStdin(), socket, run)
			return nil
		},
	}
	stop.Flags().StringVar(&run, "run", "", "run ID")
	stop.Flags().StringVar(&socket, "socket", "", "agent bridge socket")
	cmd.AddCommand(stop)
	var turnRun, turnSocket, event string
	turn := &cobra.Command{
		Use:   "turn --event EVENT --run RUN --socket SOCKET",
		Short: "Claude Code turn hooks: tell the node agent that a turn started or ended (ADR-0133)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			agent.TurnHook(cmd.Context(), cmd.InOrStdin(), turnSocket, turnRun, event)
			return nil
		},
	}
	turn.Flags().StringVar(&event, "event", "", "prompt, stop or idle")
	turn.Flags().StringVar(&turnRun, "run", "", "run ID")
	turn.Flags().StringVar(&turnSocket, "socket", "", "agent bridge socket")
	cmd.AddCommand(turn)
	return cmd
}

func statuslineCmd() *cobra.Command {
	var run, socket, wrap string
	cmd := &cobra.Command{
		Use:    "statusline --run RUN --socket SOCKET [--wrap COMMAND]",
		Short:  "Internal: Claude Code status line; forwards allowlisted numbers to the node agent and prints the profile's own status line",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			agent.StatusLine(cmd.Context(), cmd.InOrStdin(), cmd.OutOrStdout(), socket, run, wrap)
			return nil
		},
	}
	cmd.Flags().StringVar(&run, "run", "", "run ID")
	cmd.Flags().StringVar(&socket, "socket", "", "agent bridge socket")
	cmd.Flags().StringVar(&wrap, "wrap", "", "the profile's own status-line command to run and print")
	return cmd
}
