package fleet

import (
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
