package fleet

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/harness"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// Why a restart of a live run would change what it runs with (ADR-0127, plan §5.2), in the order they are listed.
const (
	RestartHarnessVersion = "harness_version"
	RestartModel          = "model"
	RestartSettings       = "settings"
	RestartPrompt         = "prompt"
	RestartSkills         = "skills"
	RestartMCP            = "mcp"
	RestartAccount        = "account"
)

// launchManifest is the part of a run's manifest that is compared with what a launch would use now.
type launchManifest struct {
	HarnessVersion string `json:"harness_version"`
	ClaudeSettings any    `json:"claude_settings"`
	Prompt         *struct {
		SHA256 string `json:"sha256"`
	} `json:"prompt"`
	// RoleTextSHA256 is the system text without what the launch itself added. Runs launched by an earlier version lack it.
	RoleTextSHA256 string `json:"role_text_sha256"`
	// Dependencies holds what the node reported at launch; see dependencyVersions.
	Dependencies map[string]any `json:"dependencies"`
	Skills       []struct {
		Slug   string `json:"slug"`
		SHA256 string `json:"sha256"`
	} `json:"skills"`
	MCPServers []struct {
		Slug  string   `json:"slug"`
		Kind  string   `json:"kind"`
		Tools []string `json:"tools"`
	} `json:"mcp_servers"`
}

func (m launchManifest) promptSHA() string {
	if m.Prompt == nil {
		return ""
	}
	return m.Prompt.SHA256
}

// mcpTools is what the harness sees of the granted MCP servers. A server's address or headers are used by central on
// every call, so changing them needs no restart.
func (m launchManifest) mcpTools() map[string][]string {
	out := map[string][]string{}
	for _, s := range m.MCPServers {
		t := slices.Clone(s.Tools)
		slices.Sort(t)
		// Overlapping grants can list a tool twice.
		out[s.Kind+"/"+s.Slug] = slices.Compact(t)
	}
	return out
}

// resolvedLaunch is what a restart would launch now; ok is false when the role cannot be resolved.
type resolvedLaunch struct {
	in       LaunchInput
	manifest launchManifest
	ok       bool
}

// AttachRestartNeeded fills RestartNeeded of the live runs a restart would change. It only informs: nothing is
// restarted, and a run whose configuration cannot be resolved gets no reason from it. It reads the stored
// rows, so it does not matter what the caller stripped from the runs.
func (svc *Service) AttachRestartNeeded(ctx context.Context, runs ...*Run) error {
	q := svc.s.R()
	// Runs of one role usually resolve the same way: once per request.
	memo := map[string]resolvedLaunch{}
	for _, run := range runs {
		if !parkKind(run.Kind) || !Live(run.Observed) || run.Desired != "running" {
			continue
		}
		r, err := q.GetRun(ctx, run.ID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		} else if err != nil {
			return err
		}
		if run.RestartNeeded, err = svc.restartNeeded(ctx, q, r, memo); err != nil {
			return err
		}
	}
	return nil
}

// resolveRestart resolves the launch a restart of r would make, with the same carried-over choices as waitLaunch.
func (svc *Service) resolveRestart(ctx context.Context, r db.Run, spec LaunchSpec, memo map[string]resolvedLaunch) resolvedLaunch {
	in := LaunchInput{Kind: r.Kind, Role: r.Role, Harness: r.Harness, Model: spec.ModelOverride, Settings: maps.Clone(spec.SettingsOverride)}
	key, _ := json.Marshal([]any{r.SpaceID, in.Kind, in.Role, in.Harness, in.Model, in.Settings})
	if res, ok := memo[string(key)]; ok {
		return res
	}
	var res resolvedLaunch
	if svc.opts.ResolveLaunch != nil {
		m, err := svc.opts.ResolveLaunch(ctx, r.SpaceID, &in)
		var b []byte
		if err == nil && m != nil {
			b, err = json.Marshal(m)
		}
		if err == nil && m != nil {
			err = json.Unmarshal(b, &res.manifest)
		}
		if err != nil {
			svc.opts.Log.Debug("restart_needed: the run's launch does not resolve now", slog.String(obs.FieldSpaceID, r.SpaceID),
				slog.String(obs.FieldRunID, r.ID), slog.String("error", err.Error()))
		}
		res.in, res.ok = in, err == nil && m != nil
	}
	memo[string(key)] = res
	return res
}

func (svc *Service) restartNeeded(ctx context.Context, q *db.Queries, r db.Run, memo map[string]resolvedLaunch) ([]string, error) {
	var spec LaunchSpec
	var was launchManifest
	if json.Unmarshal([]byte(r.LaunchJson), &spec) != nil || json.Unmarshal([]byte(r.ManifestJson), &was) != nil {
		return nil, nil //nolint:nilerr // an unreadable record only means nothing can be said about it
	}
	now := svc.resolveRestart(ctx, r, spec, memo)
	pin := was.HarnessVersion
	if now.ok {
		pin = now.in.HarnessVersion
	}
	var out []string
	version, err := svc.restartVersion(ctx, q, r, pin)
	if err != nil {
		return nil, err
	}
	// A node reports a run's own version only for managed or pinned launches. Otherwise the manifest's dependency entry is
	// the node's version at launch; for managed Claude Code it isn't a string and tells nothing about this run.
	ran := r.HarnessVersion
	if ran == "" {
		ran, _ = was.Dependencies[r.Harness].(string)
	}
	// Compare the versions themselves when both are known, else whether the profile's pin moved.
	if version != "" && ran != "" && version != ran || (version == "" || ran == "") && pin != was.HarnessVersion {
		out = append(out, RestartHarnessVersion)
	}
	if now.ok {
		if now.in.Model != spec.Model {
			out = append(out, RestartModel)
		}
		if !maps.Equal(now.in.Settings, spec.Settings) || !reflect.DeepEqual(was.ClaudeSettings, now.manifest.ClaudeSettings) {
			out = append(out, RestartSettings)
		}
		// Without the hash, the launch's own text can't be told apart from the role's: only the role prompt is compared.
		if was.RoleTextSHA256 != "" && was.RoleTextSHA256 != now.manifest.RoleTextSHA256 || was.promptSHA() != now.manifest.promptSHA() {
			out = append(out, RestartPrompt)
		}
		if !slices.Equal(was.Skills, now.manifest.Skills) {
			out = append(out, RestartSkills)
		}
		if !maps.EqualFunc(was.mcpTools(), now.manifest.mcpTools(), slices.Equal[[]string]) {
			out = append(out, RestartMCP)
		}
	}
	// A run gets its account's credential at launch, so a rotated one reaches it only through a restart.
	if spec.AccountRef != "" {
		a, err := q.GetAccount(ctx, spec.AccountRef)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if err == nil && a.Enabled == 1 && time.UnixMicro(a.SecretRotatedAt).After(time.UnixMicro(r.CreatedAt)) {
			out = append(out, RestartAccount)
		}
	}
	return out, nil
}

// restartVersion is the harness version a launch on the run's node would get now; "" when the node's report does not
// tell (a version it would first have to download, for one).
func (svc *Service) restartVersion(ctx context.Context, q *db.Queries, r db.Run, pin string) (string, error) {
	n, err := q.GetNode(ctx, r.NodeID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	var caps proto.Capabilities
	if json.Unmarshal([]byte(n.CapabilitiesJson), &caps) != nil {
		return "", nil //nolint:nilerr // a node report that does not parse tells nothing
	}
	for _, h := range caps.Harnesses {
		if h.Kind != r.Harness || !h.Available {
			continue
		}
		if n.ProtocolMinor < proto.MinorHarnessVersion || r.Harness != harness.KindClaude || !h.Managed || pin == "" {
			return h.Version, nil
		}
		target := pin
		if !proto.IsHarnessVersion(pin) {
			target = h.Resolved[pin].Version
		}
		if slices.Contains(h.Cached, target) {
			return target, nil
		}
	}
	return "", nil
}
