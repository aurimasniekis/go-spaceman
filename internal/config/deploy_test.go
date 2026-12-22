package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// unitFile reads a systemd unit or drop-in as "Section.Key" → values in order.
func unitFile(t *testing.T, name string) map[string][]string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "deploy", "systemd", name))
	if err != nil {
		t.Fatal(err)
	}
	u, section := map[string][]string{}, ""
	for line := range strings.Lines(string(b)) {
		line = strings.TrimSpace(line)
		switch {
		case line == "" || strings.HasPrefix(line, "#"):
		case strings.HasPrefix(line, "["):
			section = strings.Trim(line, "[]")
		default:
			k, v, ok := strings.Cut(line, "=")
			if !ok {
				t.Fatalf("%s: %q", name, line)
			}
			u[section+"."+k] = append(u[section+"."+k], v)
		}
	}
	return u
}

// SM-NODE-009, ADR-0127: what the split into a runner unit and an agent unit rests on.
func TestDeployRunnerUnits(t *testing.T) {
	agent, runner := unitFile(t, "spaceman-agent.service"), unitFile(t, "spaceman-runner.service")
	dropIn := unitFile(t, filepath.Join("spaceman-agent.service.d", "10-runner.conf"))
	want := func(u map[string][]string, key string, values ...string) {
		t.Helper()
		if !slices.Equal(u[key], values) {
			t.Errorf("%s = %q, want %q", key, u[key], values)
		}
	}
	want(runner, "Service.ExecStart", "/usr/local/bin/spaceman-agent runner-host")
	want(runner, "Service.Type", "exec")
	want(runner, "Service.KillMode", "control-group")
	// One run's out-of-memory kill, or an exit nobody asked systemd for, must not end or leave down the whole runner.
	want(runner, "Service.OOMPolicy", "continue")
	want(runner, "Service.Restart", "always")
	want(runner, "Service.RuntimeDirectory", "spaceman-agent")
	want(runner, "Service.RuntimeDirectoryPreserve", "restart")
	// Nothing in the runner may pass an agent restart on to it.
	for key, values := range runner {
		if strings.HasPrefix(key, "Unit.") && strings.Contains(strings.Join(values, " "), "spaceman-agent.service") {
			t.Errorf("the runner unit refers to the agent unit: %s", key)
		}
	}
	for _, key := range []string{"Unit.Requires", "Unit.After", "Unit.JoinsNamespaceOf"} {
		want(dropIn, key, "spaceman-runner.service")
	}
	want(dropIn, "Service.RuntimeDirectory", "")
	want(dropIn, "Service.ReadWritePaths", "/run/spaceman-agent")
	want(dropIn, "Service.ExecStartPre", "-+/usr/local/bin/spaceman-agent install-helper")

	// Both run as the same user with the same sandbox and the same environment.
	own := []string{"Service.Type", "Service.ExecStart", "Service.RuntimeDirectoryPreserve", "Service.Restart", "Service.OOMPolicy"}
	for key := range agent {
		if strings.HasPrefix(key, "Service.") && !slices.Contains(own, key) {
			want(runner, key, agent[key]...)
		}
	}
	for key := range runner {
		if strings.HasPrefix(key, "Service.") && !slices.Contains(own, key) && agent[key] == nil {
			t.Errorf("%s is set for the runner only", key)
		}
	}
}

// SM-NODE-009, ADR-0127: the container example. The runner survives an agent upgrade, only the one-shot is root and only
// it can write the helpers.
func TestDeployNodeCompose(t *testing.T) {
	dir := filepath.Join("..", "..", "deploy", "examples", "node")
	b, err := os.ReadFile(filepath.Join(dir, "compose.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var compose struct {
		Services map[string]struct {
			Image     string         `yaml:"image"`
			User      string         `yaml:"user"`
			Command   []string       `yaml:"command"`
			Volumes   []string       `yaml:"volumes"`
			Grace     string         `yaml:"stop_grace_period"`
			DependsOn map[string]any `yaml:"depends_on"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(b, &compose); err != nil {
		t.Fatal(err)
	}
	install, runner, agent := compose.Services["install-helper"], compose.Services["runner"], compose.Services["agent"]
	if install.User != "0:0" || !slices.Equal(install.Command, []string{"install-helper"}) {
		t.Errorf("install-helper: user %q, command %q", install.User, install.Command)
	}
	const helpers = "helpers:/usr/local/lib/spaceman-agent/helpers"
	if !slices.Contains(install.Volumes, helpers) {
		t.Errorf("install-helper can't write the helpers: %q", install.Volumes)
	}
	for name, s := range map[string][]string{"runner": runner.Volumes, "agent": agent.Volumes} {
		for _, v := range []string{helpers + ":ro", "data:/var/lib/spaceman-agent", "sockets:/run/spaceman-agent"} {
			if !slices.Contains(s, v) {
				t.Errorf("%s lacks the volume %q", name, v)
			}
		}
	}
	if runner.User != agent.User || agent.User != "65532:65532" {
		t.Errorf("users: runner %q, agent %q, want the images' non-root user in both", runner.User, agent.User)
	}
	if !strings.HasPrefix(runner.Image, "${SM_RUNNER_IMAGE:?") || !strings.HasPrefix(agent.Image, "${SM_AGENT_IMAGE:?") {
		t.Errorf("the services need image variables of their own: %q, %q", runner.Image, agent.Image)
	}
	if install.Image != agent.Image {
		t.Errorf("the helper must come from the agent's image: %q", install.Image)
	}
	if len(runner.DependsOn) != 0 {
		t.Errorf("the runner depends on %v: recreating a dependency could recreate it", runner.DependsOn)
	}
	if runner.Grace != "60s" || agent.Grace != "60s" {
		t.Errorf("stop grace periods %q, %q", runner.Grace, agent.Grace)
	}
	config := filepath.Join(dir, "agent.yaml")
	cfg, err := LoadAgent(config, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := LoadRunnerHost(config, nil); err != nil {
		t.Fatal(err)
	}
	if cfg.Runner.Mode != RunnerExternal || !cfg.IsProduction() {
		t.Errorf("mode %q, runner mode %q", cfg.Mode, cfg.Runner.Mode)
	}
}
