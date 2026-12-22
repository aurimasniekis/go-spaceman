package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/aurimasniekis/go-spaceman/internal/buildinfo"
	"github.com/aurimasniekis/go-spaceman/internal/config"
	"github.com/aurimasniekis/go-spaceman/internal/helperbin"
)

// Replaced by tests, which don't run as root.
var (
	findHelper    = helperbin.Find
	installHelper = helperbin.Install
	effectiveUID  = os.Geteuid
)

// selfHelper finds the helper entry of this binary.
func selfHelper(dir string) (string, error) {
	self, err := helperbin.Self(buildinfo.Get().Version)
	if err != nil {
		return "", err
	}
	return findHelper(dir, self)
}

func installHelperCmd(g *globals) *cobra.Command {
	var dir string
	cmd := &cobra.Command{
		Use:   "install-helper",
		Short: "Install this binary into the helpers directory, for an agent with runner.mode external",
		Long: "Run it as root with the new binary before the agent is restarted. It copies the binary to\n" +
			"<dir>/<version>-<sha256>/spaceman-agent and prints that path. The directory is runner.helpers_dir of the agent's\n" +
			"configuration unless --dir names it; the agent and the runner host must both see it there, read-only.\n" +
			"Other versions are kept: live runs use them (ADR-0127).",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if effectiveUID() != 0 {
				return errors.New("install-helper must run as root: the agent only launches runs with an entry that root owns")
			}
			if dir == "" {
				var err error
				if dir, err = config.LoadHelpersDir(g.configPath, os.Environ()); err != nil {
					return fmt.Errorf("configuration: %w", err)
				}
			}
			self, err := helperbin.Self(buildinfo.Get().Version)
			if err != nil {
				return err
			}
			path, err := installHelper(dir, self)
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), path)
			return nil
		},
	}
	cmd.Flags().StringVar(&dir, "dir", "", "helpers directory (default: runner.helpers_dir)")
	return cmd
}
