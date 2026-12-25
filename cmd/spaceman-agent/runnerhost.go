package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/aurimasniekis/go-spaceman/internal/buildinfo"
	"github.com/aurimasniekis/go-spaceman/internal/config"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/runner/hc"
)

func runnerHostCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "runner-host",
		Short: "Run herdr-core for an agent with runner.mode external, so the agent restarts without ending runs",
		Long: "Runs herdr-core in the foreground, starts it again when it dies, and stops it with every run on SIGTERM. Run it as\n" +
			"its own systemd unit or container, next to `spaceman-agent run` with runner.mode: external (ADR-0127). It uses the\n" +
			"agent's configuration, of which it needs only data_dir, runner and log, and reads no credential.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.LoadRunnerHost(g.configPath, os.Environ())
			if err != nil {
				return err
			}
			log, _ := obs.NewLogger(os.Stderr, cfg.Log)
			log = log.With(slog.String(obs.FieldServiceName, "spaceman-runner-host"))
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			log.Info("spaceman-agent runner-host starting", slog.String("version", buildinfo.Get().Version))
			return hc.RunHost(ctx, hc.HostOptions{Core: coreOptions(cfg), Version: buildinfo.Get().Version, Log: obs.Component(log, "hc")})
		},
	}
}

// coreOptions locates the node's core; the runner host and the agent derive it from the same configuration.
func coreOptions(cfg *config.AgentConfig) hc.CoreOptions {
	return hc.CoreOptions{Binary: cfg.Runner.HCBinary, Session: cfg.Runner.Session, Socket: cfg.Runner.Socket,
		Home: filepath.Join(cfg.DataDir, "hc"), TerminalSize: cfg.Runner.TerminalSize}
}

// openCore connects the agent to its core and returns the client, how the runner reconnects, and a release function.
//
// Embedded, the agent owns the core: it takes the core lock, starts the core and starts it again when it stays away. It waits
// a moment first: a restart brings the core back by itself, and a service manager that stops the whole unit signals the core
// and the agent together, which must not start a new one. External, the runner host owns the core: the agent waits for it and
// never starts one, as that core and its runs would live in the agent's unit again (ADR-0127).
func openCore(ctx context.Context, cfg *config.AgentConfig, log *slog.Logger) (*hc.Client, hc.ReconnectOptions, func(), error) {
	core := coreOptions(cfg)
	ro := hc.ReconnectOptions{Log: log}
	if cfg.Runner.Mode == config.RunnerExternal {
		c, err := hc.WaitCore(ctx, core.Socket, log)
		if err != nil {
			return nil, ro, nil, err
		}
		if owner, err := hc.ReadCoreOwner(core.Home); err != nil || owner == nil || owner.Owner != hc.OwnerRunnerHost {
			log.Warn("no runner host holds the core lock: herdr-core runs, but its runs end with whatever unit or container started it",
				obs.Err(err))
		}
		ro.Problem = hc.CorePlacementProblem(core.Home)
		return c, ro, func() {}, nil
	}
	lock, err := hc.LockCore(ctx, core.Home, hc.CoreOwner{Owner: hc.OwnerAgent, Version: buildinfo.Get().Version})
	if errors.Is(err, hc.ErrCoreOwned) {
		return nil, ro, nil, errors.Join(err, errors.New("with a runner host on this node, set runner.mode: external"))
	}
	if err != nil {
		return nil, ro, nil, err
	}
	release := func() { _ = lock.Release() }
	c, err := hc.EnsureCore(ctx, core)
	if err != nil {
		release()
		return nil, ro, nil, err
	}
	ro.Start = func(ctx context.Context) (*hc.Client, error) { return hc.EnsureCore(ctx, core) }
	ro.StartAfter = coreStartAfter
	return c, ro, release, nil
}
