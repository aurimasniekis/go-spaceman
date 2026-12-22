package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/aurimasniekis/go-spaceman/internal/agent"
	"github.com/aurimasniekis/go-spaceman/internal/config"
	"github.com/aurimasniekis/go-spaceman/internal/runner/hc"
)

func checkCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "check",
		Short: "Check that this binary can take over the node, before the running agent is stopped",
		Long: "Run it with the new binary, as the agent's user and with the agent's configuration and environment, while the old\n" +
			"agent still runs. It checks the configuration, the node credential, who runs herdr-core (runner.mode), its\n" +
			"helper entry (with an external runner), that this binary speaks herdr-core's protocol, and that it can migrate the node's journal (on a copy). It changes nothing of the\n" +
			"node's, does not contact central, and exits with 1 when a check fails. Reading the journal can leave its -wal and\n" +
			"-shm files behind; they belong to the journal, so don't delete them.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.LoadAgent(g.configPath, os.Environ())
			if err != nil {
				return fmt.Errorf("configuration: %w", err)
			}
			// A signal ends the checks and leaves their cleanup to run: the journal check works on a copy of the journal.
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			if !preflight(ctx, cfg, cmd.OutOrStdout()) {
				return errors.New("check failed: don't restart the agent with this binary and configuration yet")
			}
			return nil
		},
	}
}

// preflight runs every check, prints one line for each and reports whether all passed.
func preflight(ctx context.Context, cfg *config.AgentConfig, out io.Writer) bool {
	passed := true
	for _, c := range []struct {
		name string
		run  func(context.Context, *config.AgentConfig) (string, error)
	}{
		{"credential", checkCredential},
		{"runner", checkRunner},
		{"helper", checkHelper},
		{"herdr-core", checkCore},
		{"journal", checkJournal},
	} {
		if msg, err := c.run(ctx, cfg); err != nil {
			passed = false
			fmt.Fprintf(out, "FAIL  %s: %v\n", c.name, err)
		} else {
			fmt.Fprintf(out, "ok    %s: %s\n", c.name, msg)
		}
	}
	return passed
}

func checkCredential(_ context.Context, cfg *config.AgentConfig) (string, error) {
	b, err := os.ReadFile(cfg.Central.CredentialFile)
	if err != nil {
		return "", fmt.Errorf("%w (run `spaceman-agent enroll` first)", err)
	}
	if strings.TrimSpace(string(b)) == "" {
		return "", fmt.Errorf("%s is empty", cfg.Central.CredentialFile)
	}
	return "readable", nil
}

func checkRunner(_ context.Context, cfg *config.AgentConfig) (string, error) {
	owner, err := hc.ReadCoreOwner(coreOptions(cfg).Home)
	if err != nil {
		return "", err
	}
	if cfg.Runner.Mode == config.RunnerExternal {
		switch {
		case owner == nil:
			return "", errors.New("runner.mode is external, but no runner host is running: start `spaceman-agent runner-host` first")
		case owner.Owner != hc.OwnerRunnerHost:
			return "", fmt.Errorf("runner.mode is external, but herdr-core belongs to %s: stop it and start `spaceman-agent runner-host`", owner)
		}
		return fmt.Sprintf("external, run by %s; an agent restart keeps the runs", owner), nil
	}
	if owner != nil && owner.Owner == hc.OwnerRunnerHost {
		return "", fmt.Errorf("runner.mode is embedded, but %s runs herdr-core: set runner.mode: external", owner)
	}
	return "embedded; stopping the agent's unit or container ends every run on the node", nil
}

func checkHelper(_ context.Context, cfg *config.AgentConfig) (string, error) {
	if cfg.Runner.Mode != config.RunnerExternal {
		return "not used; runs are launched with the agent's binary", nil
	}
	path, err := selfHelper(cfg.Runner.HelpersDir)
	if err != nil {
		return "", err
	}
	return "runs are launched with " + path, nil
}

func checkCore(ctx context.Context, cfg *config.AgentConfig) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	c, err := hc.Dial(ctx, cfg.Runner.Socket)
	if err == nil {
		defer c.Close()
		return fmt.Sprintf("version %s speaks protocol generation %d", c.Hello().Version, hc.Generation), nil
	}
	if cfg.Runner.Mode == config.RunnerExternal || (!errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ECONNREFUSED)) {
		return "", err
	}
	bin, err := exec.LookPath(cfg.Runner.HCBinary)
	if err != nil {
		return "", fmt.Errorf("not running, and runner.hc_binary can't be started: %w", err)
	}
	return fmt.Sprintf("not running; the agent starts it with %s (its protocol is not checked)", bin), nil
}

func checkJournal(ctx context.Context, cfg *config.AgentConfig) (string, error) {
	from, to, err := agent.CheckJournal(ctx, filepath.Join(cfg.DataDir, "journal"))
	switch {
	case err != nil:
		return "", err
	case from == 0:
		return "none yet; the agent creates it", nil
	case from == to:
		return fmt.Sprintf("schema version %d, no migration needed", from), nil
	}
	return fmt.Sprintf("schema version %d can be migrated to %d; an older agent can't open it afterwards", from, to), nil
}
