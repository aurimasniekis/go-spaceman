package fleet

import (
	"cmp"
	"context"
	"slices"
	"testing"
)

// restart_needed compares what a live run was launched with to what a restart would launch now (ADR-0127, plan §5.2),
// lists fixed reasons and changes nothing.
func TestRestartNeededReasons(t *testing.T) {
	const manifest = `{"prompt":{"sha256":"p1"},"role_text_sha256":"t1","skills":[{"slug":"s","sha256":"a"}],
		"mcp_servers":[{"slug":"gh","kind":"github","version":1,"tools":["b","a"]}],"claude_settings":{"env":{"A":"1"}}}`
	const caps = `{"harnesses":[{"kind":"claude-code","available":true,"managed":true,"version":"2.1.5","cached":["2.1.5","2.1.4"],
		"resolved":{"latest":{"version":"2.1.6"},"stable":{"version":"2.1.4"}}}]}`
	type now struct {
		model, pin string
		settings   map[string]string
		manifest   map[string]any
		err        error
	}
	same := func() now {
		return now{model: "m1", settings: map[string]string{"effort": "high"}, manifest: map[string]any{
			"prompt": map[string]any{"sha256": "p1", "number": 2}, "role_text_sha256": "t1", "skills": []any{map[string]any{"slug": "s", "sha256": "a"}},
			// A server's version moving or its tools listed in another order changes nothing the harness sees.
			"mcp_servers":     []any{map[string]any{"slug": "gh", "kind": "github", "version": 7, "tools": []any{"a", "b"}}},
			"claude_settings": map[string]any{"env": map[string]any{"A": "1"}}}}
	}
	for _, tc := range []struct {
		name   string
		change func(*now)
		sql    string
		want   []string
	}{
		{name: "nothing changed"},
		{name: "model", change: func(n *now) { n.model = "m2" }, want: []string{RestartModel}},
		{name: "settings", change: func(n *now) { n.settings["effort"] = "low" }, want: []string{RestartSettings}},
		{name: "claude settings", change: func(n *now) { delete(n.manifest, "claude_settings") }, want: []string{RestartSettings}},
		{name: "role text", change: func(n *now) { n.manifest["role_text_sha256"] = "t2" }, want: []string{RestartPrompt}},
		{name: "prompt of a run without the text hash", sql: `UPDATE runs SET manifest_json = json_remove(manifest_json, '$.role_text_sha256')`,
			change: func(n *now) {
				n.manifest["role_text_sha256"] = "t2"
				n.manifest["prompt"] = map[string]any{"sha256": "p2"}
			}, want: []string{RestartPrompt}},
		{name: "text of a run without the hash", sql: `UPDATE runs SET manifest_json = json_remove(manifest_json, '$.role_text_sha256')`,
			change: func(n *now) { n.manifest["role_text_sha256"] = "t2" }},
		{name: "skills", change: func(n *now) { n.manifest["skills"] = []any{map[string]any{"slug": "s", "sha256": "b"}} }, want: []string{RestartSkills}},
		{name: "mcp tools", change: func(n *now) { delete(n.manifest, "mcp_servers") }, want: []string{RestartMCP}},
		{name: "account secret rotated", sql: `UPDATE accounts SET secret_rotated_at = 10 WHERE id = 'acc_1'`, want: []string{RestartAccount}},
		{name: "node channel moved", sql: `UPDATE nodes SET capabilities_json = json_set(capabilities_json, '$.harnesses[0].version', '2.1.6')`,
			want: []string{RestartHarnessVersion}},
		{name: "pinned to a cached version", change: func(n *now) { n.pin = "stable" }, want: []string{RestartHarnessVersion}},
		{name: "pinned to what runs", change: func(n *now) { n.pin = "2.1.5" }},
		{name: "pin not cached yet", change: func(n *now) { n.pin = "latest" }, want: []string{RestartHarnessVersion}},
		{name: "unchanged pin not cached", change: func(n *now) { n.pin = "latest" },
			sql: `UPDATE runs SET manifest_json = json_set(manifest_json, '$.harness_version', 'latest')`},
		{name: "node older than minor 11 ignores the pin", change: func(n *now) { n.pin = "stable" },
			sql: `UPDATE nodes SET protocol_minor = 10; UPDATE runs SET manifest_json = json_set(manifest_json, '$.harness_version', 'stable')`},
		{name: "no version of its own, node moved", sql: `UPDATE runs SET harness_version = '',
				manifest_json = json_set(manifest_json, '$.dependencies', json('{"claude-code":"2.1.5"}'));
			UPDATE nodes SET capabilities_json = json_set(capabilities_json, '$.harnesses[0].managed', json('false'), '$.harnesses[0].version', '2.1.6')`,
			want: []string{RestartHarnessVersion}},
		{name: "no version of its own, node unchanged", sql: `UPDATE runs SET harness_version = '',
				manifest_json = json_set(manifest_json, '$.dependencies', json('{"claude-code":"2.1.5"}'))`},
		{name: "codex, node moved", sql: `UPDATE runs SET harness = 'codex', harness_version = '',
				manifest_json = json_set(manifest_json, '$.dependencies', json('{"codex":"0.1.0"}'));
			UPDATE nodes SET capabilities_json = json_set(capabilities_json, '$.harnesses[0].kind', 'codex', '$.harnesses[0].version', '0.2.0')`,
			want: []string{RestartHarnessVersion}},
		{name: "managed node's default is not the run's version", sql: `UPDATE runs SET harness_version = '',
				manifest_json = json_set(manifest_json, '$.dependencies', json('{"claude-code":{"requested":"latest","node_default":"2.1.4"}}'))`},
		{name: "managed node's default moved past the run's own version",
			sql: `UPDATE runs SET manifest_json = json_set(manifest_json, '$.dependencies', json('{"claude-code":{"requested":"latest","node_default":"2.1.5"}}'));
				UPDATE nodes SET capabilities_json = json_set(capabilities_json, '$.harnesses[0].version', '2.1.6')`,
			want: []string{RestartHarnessVersion}},
		{name: "the run's own version wins over the manifest's", sql: `UPDATE runs SET
				manifest_json = json_set(manifest_json, '$.dependencies', json('{"claude-code":"2.1.6"}'));
			UPDATE nodes SET capabilities_json = json_set(capabilities_json, '$.harnesses[0].version', '2.1.6')`,
			want: []string{RestartHarnessVersion}},
		{name: "a tool granted twice", sql: `UPDATE runs SET manifest_json = json_set(manifest_json, '$.mcp_servers[0].tools', json('["b","a","a"]'))`},
		{name: "disabled account", sql: `UPDATE accounts SET secret_rotated_at = 10, enabled = 0 WHERE id = 'acc_1'`},
		{name: "ended run still wanted", change: func(n *now) { n.model = "m2" }, sql: `UPDATE runs SET observed = 'exited' WHERE id = 'run_w'`},
		{name: "unresolvable role", change: func(n *now) { n.err = context.Canceled; n.model = "m2" },
			sql: `UPDATE accounts SET secret_rotated_at = 10 WHERE id = 'acc_1'`, want: []string{RestartAccount}},
		{name: "all, in order", change: func(n *now) {
			*n = now{model: "m2", manifest: map[string]any{"role_text_sha256": "t2"}}
		}, sql: `UPDATE accounts SET secret_rotated_at = 10 WHERE id = 'acc_1';
			UPDATE nodes SET capabilities_json = json_set(capabilities_json, '$.harnesses[0].version', '2.1.6')`,
			want: []string{RestartHarnessVersion, RestartModel, RestartSettings, RestartPrompt, RestartSkills, RestartMCP, RestartAccount}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newParkEnv(t)
			e.running("run_w", "worker", "running", 1)
			e.running("run_k", "kb", "running", 1)
			e.running("run_s", "worker", "stopped", 1)
			e.exec(`UPDATE runs SET harness_version = '2.1.5', manifest_json = ?, launch_json = ?`, manifest,
				`{"model":"m1","settings":{"effort":"high"},"account_ref":"acc_1"}`)
			e.exec(`UPDATE nodes SET protocol_minor = 13, capabilities_json = ? WHERE id = 'nod_1'`, caps)
			n := same()
			if tc.change != nil {
				tc.change(&n)
			}
			if tc.sql != "" {
				e.exec(tc.sql)
			}
			e.svc.opts.ResolveLaunch = func(_ context.Context, _ string, in *LaunchInput) (map[string]any, error) {
				in.Model, in.Settings, in.HarnessVersion = n.model, n.settings, n.pin
				return n.manifest, n.err
			}
			before := e.writes()
			var runs []*Run
			for _, id := range []string{"run_w", "run_k", "run_s"} {
				r, err := e.svc.GetRun(e.ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				runs = append(runs, r)
			}
			if err := e.svc.AttachRestartNeeded(e.ctx, runs...); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(runs[0].RestartNeeded, tc.want) {
				t.Fatalf("restart_needed %v, want %v", runs[0].RestartNeeded, tc.want)
			}
			if runs[1].RestartNeeded != nil || runs[2].RestartNeeded != nil {
				t.Fatalf("a knowledge-base or stopping run: %v %v", runs[1].RestartNeeded, runs[2].RestartNeeded)
			}
			if after := e.writes(); after != before {
				t.Fatal("reading restart_needed wrote something")
			}
		})
	}
}

// The resolver gets what waitLaunch carries over (role, the launch's own overrides), and runs that differ in any of
// those are resolved apart within one read.
func TestRestartNeededResolvesEachLaunch(t *testing.T) {
	e := newParkEnv(t)
	// The fake resolves the model and settings from its input, so a run lists nothing only when it got its own.
	e.svc.opts.ResolveLaunch = func(_ context.Context, _ string, in *LaunchInput) (map[string]any, error) {
		in.Model = in.Role + "/" + in.Model
		in.Settings = map[string]string{"effort": cmp.Or(in.Settings["effort"], "default")}
		return map[string]any{}, nil
	}
	var runs []*Run
	for _, tc := range []struct{ id, role, launch string }{
		{"run_plain", "implementor", `{"model":"implementor/","settings":{"effort":"default"}}`},
		{"run_role", "reviewer", `{"model":"reviewer/","settings":{"effort":"default"}}`},
		{"run_model", "implementor", `{"model":"implementor/m2","model_override":"m2","settings":{"effort":"default"}}`},
		{"run_settings", "implementor", `{"model":"implementor/","settings":{"effort":"low"},"settings_override":{"effort":"low"}}`},
	} {
		e.running(tc.id, "worker", "running", 1)
		e.exec(`UPDATE runs SET role = ?, launch_json = ? WHERE id = ?`, tc.role, tc.launch, tc.id)
		r, err := e.svc.GetRun(e.ctx, tc.id)
		if err != nil {
			t.Fatal(err)
		}
		runs = append(runs, r)
	}
	if err := e.svc.AttachRestartNeeded(e.ctx, runs...); err != nil {
		t.Fatal(err)
	}
	for _, r := range runs {
		if r.RestartNeeded != nil {
			t.Errorf("%s: restart_needed %v, want none", r.ID, r.RestartNeeded)
		}
	}
}
