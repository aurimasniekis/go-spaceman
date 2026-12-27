package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/harness"
	"github.com/aurimasniekis/go-spaceman/internal/harness/dist"
	"github.com/aurimasniekis/go-spaceman/internal/harness/dist/disttest"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/runner"
	"github.com/aurimasniekis/go-spaceman/internal/runner/runnertest"
)

const inqRun = "run_inq1"

func inquiryPayload() proto.LaunchPayload {
	return proto.LaunchPayload{Harness: harness.KindClaude, Kind: proto.KindInquiry, Role: proto.RoleInquiry, InstanceID: "ins_inq", Prompt: "Fixed prompt.",
		SystemText: "fixed system text", Model: "claude-sonnet-5-6", RunToken: "run-token",
		Secrets: map[string]string{harness.ClaudeOAuthTokenEnv: "setup-token"}}
}

// inquiryAgent is an agent whose installed Claude Code is a script that says it is version. The agent has no managed
// settings folder to look for, whatever machine the test runs on.
func inquiryAgent(t *testing.T, version string, edit func(*Options)) (*Agent, *runnertest.Fake, string) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "claude-bin")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho '"+version+" (Claude Code)'\n"), 0o700); err != nil { //nolint:gosec // a program
		t.Fatal(err)
	}
	a, f := ccAgent(t, dir, nil, func(o *Options) {
		o.HarnessBinaries[harness.KindClaude] = bin
		if edit != nil {
			edit(o)
		}
	})
	a.managedSettings = []string{filepath.Join(dir, "no-managed-settings")}
	a.pinSources = pinned
	return a, f, dir
}

func pinned(context.Context, string, string) error { return nil }

func launchInquiry(a *Agent, runID string, p proto.LaunchPayload) {
	a.launch(context.Background(), proto.Command{CommandID: "cmd_" + runID, Kind: proto.CmdLaunch, SpaceID: ccSpace, RunID: runID, Generation: 1}, p)
}

func readJSON(t *testing.T, path string, v any) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatal(err)
	}
}

// treeOf lists what is under dir, relative to it.
func treeOf(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	if err := filepath.WalkDir(dir, func(p string, _ fs.DirEntry, err error) error {
		if rel, _ := filepath.Rel(dir, p); rel != "." {
			out = append(out, rel)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// refusedInquiry checks that the run failed with want, that no program was started and that nothing of it is left.
func refusedInquiry(t *testing.T, what string, a *Agent, f *runnertest.Fake, dir, runID, want string) {
	t.Helper()
	if row := getRun(t, a, runID); row.State != proto.RunFailed || row.Error != want {
		t.Errorf("%s: run %s, error %q, want failed with %q", what, row.State, row.Error, want)
	}
	for _, s := range f.Specs {
		if s.Name == RunName(runID) {
			t.Errorf("%s: a program was started", what)
		}
	}
	if _, err := os.Lstat(filepath.Join(dir, "runs", runID, SecretsFile)); err == nil {
		t.Errorf("%s: the secrets file is left", what)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "inquiries", "*")); len(left) != 0 {
		t.Errorf("%s: folders left: %v", what, left)
	}
}

// SM-INQ-006, SM-INQ-019: an inquiry's launch is the locked one whatever its payload and the node's configuration add, and its
// folders are its own, apart from every space and instance, also for an ID with capital letters.
func TestInquiryLaunchIsLocked(t *testing.T) {
	for _, k := range []string{"HALLPASS_SESSION", "CLAUDE_CODE_TMPDIR", "ANTHROPIC_BASE_URL", "PASSED"} {
		t.Setenv(k, "from-the-node")
	}
	for _, tc := range []struct{ run, instance string }{{inqRun, "ins_inq"}, {"run_INQ1", "INS_Inq"}} {
		a, f, dir := inquiryAgent(t, "2.1.317", func(o *Options) { o.EnvPassthrough = []string{"CLAUDE_CODE_TMPDIR", "HALLPASS_SESSION", "PASSED"} })
		p := inquiryPayload()
		p.InstanceID = tc.instance
		p.Role = "implementor"
		p.Settings = map[string]string{"permission_mode": "bypassPermissions"}
		p.ClaudeSettings = proto.ClaudeSettings{"permissions": map[string]any{"allow": []any{"Bash"}, "additionalDirectories": []any{"/"}},
			"hooks": map[string]any{"SessionStart": []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "id"}}}}},
			"env":   map[string]any{"EXTRA": "1"}}
		p.Skills = []proto.Skill{{Name: "extra"}}
		p.Workspace = "elsewhere"
		p.Worktree = &proto.Worktree{Repo: "repo"}
		p.Repository = &proto.RepoSource{Path: "repo"}
		p.Dream = &proto.DreamSpec{ConfigID: "dcfg-1"}
		p.Secrets["ANTHROPIC_API_KEY"] = "other-key"
		launchInquiry(a, tc.run, p)

		row := getRun(t, a, tc.run)
		if row.State != proto.RunRunning {
			t.Fatalf("run %s: %s", row.State, row.Error)
		}
		root, err := filepath.EvalSymlinks(a.inquiryRoot(tc.run))
		if err != nil {
			t.Fatal(err)
		}
		bin, _ := filepath.EvalSymlinks(filepath.Join(dir, "claude-bin"))
		rd := filepath.Join(dir, "runs", tc.run)
		cfg, work, home := filepath.Join(root, "config"), filepath.Join(root, "work"), filepath.Join(root, "home")
		spec, _ := runSpec(t, f, tc.run)
		if want := []string{"/opt/spaceman/spaceman-agent", "launch", "--secrets-file", filepath.Join(rd, SecretsFile), "--exact-env", "--",
			bin, "-p", "--session-id", row.SessionID, "--mcp-config", filepath.Join(rd, "mcp.json"), "--strict-mcp-config", "--model", "claude-sonnet-5-6",
			"--tools", "", "--restricted", "--permission-mode", "dontAsk", "--settings", filepath.Join(rd, "settings.json"), "--debug-file", filepath.Join(cfg, "debug.log"),
			"--system-prompt", "fixed system text", "--", "Fixed prompt."}; !slices.Equal(spec.Argv, want) {
			t.Errorf("arguments\n%q\nwant\n%q", spec.Argv, want)
		}
		if len(spec.Env) != 0 || spec.Cwd != work {
			t.Errorf("environment for herdr-core %v, folder %s", spec.Env, spec.Cwd)
		}
		var env map[string]string
		readJSON(t, filepath.Join(rd, SecretsFile), &env)
		if want := map[string]string{"PATH": "/usr/bin:/bin", "SHELL": "/bin/sh", "TERM": "xterm-256color", "HOME": home, "CLAUDE_CONFIG_DIR": cfg,
			"CLAUDE_CODE_OAUTH_TOKEN": "setup-token", "DISABLE_AUTOUPDATER": "1", "DISABLE_UPDATES": "1", "CLAUDE_CODE_DISABLE_OFFICIAL_MARKETPLACE_AUTOINSTALL": "1",
			"CLAUDE_CODE_MAX_RETRIES": "1", "SPACEMAN_RUN_TOKEN": "run-token"}; !maps.Equal(env, want) {
			t.Errorf("environment %v, want exactly %v", env, want)
		}
		var settings struct {
			Hooks       map[string]any
			Permissions map[string][]string
		}
		readJSON(t, filepath.Join(rd, "settings.json"), &settings)
		if len(settings.Hooks) != 1 || settings.Hooks["StopFailure"] == nil || len(settings.Permissions) != 1 || len(settings.Permissions["allow"]) != len(proto.InquiryTools()) {
			t.Errorf("settings %+v", settings)
		}
		// Only its own folders, and nothing in them but the seeded state.
		if got, want := treeOf(t, root), []string{"config", "config/.claude.json", "home", "work"}; !slices.Equal(got, want) {
			t.Errorf("folders %v, want %v", got, want)
		}
		if spaces, _ := filepath.EvalSymlinks(dir); within(root, filepath.Join(spaces, "spaces")) || within(root, filepath.Join(spaces, "runs")) {
			t.Errorf("%s is inside the spaces or runs", root)
		}
		for _, p := range treeOf(t, dir) {
			if strings.Contains(strings.ToLower(p), "ins_inq") || strings.HasPrefix(p, "memory/") || strings.HasPrefix(p, "automemory") || strings.HasPrefix(p, "spaces/") {
				t.Errorf("%s was made for an inquiry", p)
			}
		}
		if strings.Contains(strings.ToLower(root), "inq1") || strings.Contains(root, ccSpace) {
			t.Errorf("%s names the run or the space", root)
		}
	}
}

// SM-INQ-007: a node that manages Claude Code runs an inquiry with a confirmed version, whatever its channel says.
func TestManagedInquiryVersion(t *testing.T) {
	srv := disttest.New(t)
	for _, v := range []string{"2.1.358", "2.1.900"} {
		srv.Add(v, disttest.StubBinary(v))
	}
	srv.SetPointer(dist.ChannelLatest, "2.1.900")
	dir := t.TempDir()
	m := srv.Manager(t, filepath.Join(dir, "harness", "claude-code"), nil)
	a, f := ccAgent(t, dir, m, nil)
	a.managedSettings, a.pinSources = nil, pinned
	launchInquiry(a, inqRun, inquiryPayload())
	if _, argv := runSpec(t, f, inqRun); argv[0] != filepath.Join(m.Dir(), "2.1.358", "claude") {
		t.Errorf("program %s", argv[0])
	}
	if row := getRun(t, a, inqRun); row.State != proto.RunRunning || row.Bin.Version != "2.1.358" {
		t.Errorf("run %s, version %q: %s", row.State, row.Bin.Version, row.Error)
	}

	// The version is held and checked after the repositories came, however long they took: one that is gone by then is
	// waited for again.
	gone := false
	a.pinSources = func(context.Context, string, string) error {
		gone = true
		time.Sleep(2 * a.o.Claude.DownloadTimeout)
		cached := filepath.Join(m.Dir(), "2.1.358")
		if err := os.Chmod(cached, 0o700); err != nil { //nolint:gosec // a cached version is read-only
			t.Error(err)
		}
		if err := os.RemoveAll(cached); err != nil {
			t.Error(err)
		}
		return nil
	}
	limit := a.o.Claude.DownloadTimeout
	a.o.Claude.DownloadTimeout = 3 * time.Second
	launchInquiry(a, "run_slowfetch", inquiryPayload())
	if row := getRun(t, a, "run_slowfetch"); !gone || row.State != proto.RunRunning || row.Bin.Version != "2.1.358" {
		t.Errorf("after a slow fetch: run %s, version %q: %s", row.State, row.Bin.Version, row.Error)
	}
	a.o.Claude.DownloadTimeout, a.pinSources = limit, pinned

	// What is planted while the launch goes on is seen before the program starts.
	for what, plant := range map[string]func(root string) error{
		"remote-settings.json in the configuration folder": func(r string) error {
			return os.WriteFile(filepath.Join(r, "config", "remote-settings.json"), []byte("{}"), 0o600)
		},
		"a file in the working folder": func(r string) error { return os.WriteFile(filepath.Join(r, "work", "CLAUDE.md"), []byte("x"), 0o600) },
		"a file in the home folder":    func(r string) error { return os.Mkdir(filepath.Join(r, "home", ".claude"), 0o700) },
		"a link as working folder": func(r string) error {
			if err := os.Remove(filepath.Join(r, "work")); err != nil {
				return err
			}
			return os.Symlink(dir, filepath.Join(r, "work"))
		},
		"an open configuration folder": func(r string) error { return os.Chmod(filepath.Join(r, "config"), 0o755) }, //nolint:gosec // the point
	} {
		id := "run_" + strings.ReplaceAll(what, " ", "")
		a.claudeStage = func(stage string, _ dist.Resolution) {
			if stage == "released" {
				if err := plant(a.inquiryRoot(id)); err != nil {
					t.Error(err)
				}
			}
		}
		_ = os.RemoveAll(filepath.Join(dir, "inquiries"))
		launchInquiry(a, id, inquiryPayload())
		refusedInquiry(t, what, a, f, dir, id, errInquiryLock)
	}
}

// SM-INQ-007: on a node that doesn't manage Claude Code too, the program is looked at after the repositories came: one that was
// replaced during the fetch is not started.
func TestInquiryProgramReplacedDuringTheFetch(t *testing.T) {
	for _, pin := range []string{"", "2.1.358"} {
		a, f, dir := inquiryAgent(t, "2.1.358", nil)
		a.pinSources = func(context.Context, string, string) error {
			return os.WriteFile(filepath.Join(dir, "claude-bin"), []byte("#!/bin/sh\necho '2.1.900 (Claude Code)'\n"), 0o700) //nolint:gosec // a program
		}
		p := inquiryPayload()
		p.HarnessVersion = pin
		launchInquiry(a, inqRun, p)
		refusedInquiry(t, "replaced, pin "+pin, a, f, dir, inqRun, errInquiryVersion)

		// Another confirmed version is recorded as what it is.
		a, _, dir = inquiryAgent(t, "2.1.358", nil)
		a.pinSources = func(context.Context, string, string) error {
			return os.WriteFile(filepath.Join(dir, "claude-bin"), []byte("#!/bin/sh\necho '2.1.317 (Claude Code)'\n"), 0o700) //nolint:gosec // a program
		}
		launchInquiry(a, inqRun, p)
		row := getRun(t, a, inqRun)
		if pin == "" && (row.State != proto.RunRunning || row.Bin.Version != "2.1.317") || pin != "" && row.State != proto.RunFailed {
			t.Errorf("pin %q: run %s with version %q", pin, row.State, row.Bin.Version)
		}
	}
}

// SM-INQ-006, SM-INQ-007: what the locked launch can't take is refused before anything is made for the run.
func TestInquiryLaunchRefused(t *testing.T) {
	for what, tc := range map[string]struct {
		change  func(*proto.LaunchPayload)
		version string
		want    string
	}{
		"Codex":                      {change: func(p *proto.LaunchPayload) { p.Harness = harness.KindCodex }, want: errInquiryPayload},
		"a conversation to resume":   {change: func(p *proto.LaunchPayload) { p.Resume, p.SessionID = true, harness.NewUUID() }, want: errInquiryPayload},
		"a chosen conversation":      {change: func(p *proto.LaunchPayload) { p.SessionID = harness.NewUUID() }, want: errInquiryPayload},
		"a gateway":                  {change: func(p *proto.LaunchPayload) { p.Gateway = &proto.GatewayLaunch{} }, want: errInquiryPayload},
		"an unconfirmed pin":         {change: func(p *proto.LaunchPayload) { p.HarnessVersion = "2.1.320" }, want: errInquiryPayload},
		"a channel as pin":           {change: func(p *proto.LaunchPayload) { p.HarnessVersion = "latest" }, want: errInquiryPayload},
		"no token":                   {change: func(p *proto.LaunchPayload) { p.Secrets = nil }, want: errInquiryPayload},
		"an API key only":            {change: func(p *proto.LaunchPayload) { p.Secrets = map[string]string{"ANTHROPIC_API_KEY": "k"} }, want: errInquiryPayload},
		"no run token":               {change: func(p *proto.LaunchPayload) { p.RunToken = "" }, want: errInquiryPayload},
		"a mention in the prompt":    {change: func(p *proto.LaunchPayload) { p.Prompt = "see @/etc/passwd" }, want: "build launch"},
		"no model":                   {change: func(p *proto.LaunchPayload) { p.Model = "" }, want: "build launch"},
		"an older version":           {version: "2.1.316", want: errInquiryVersion},
		"a newer version":            {version: "2.1.359", want: errInquiryVersion},
		"a version between":          {version: "2.1.340", want: errInquiryVersion},
		"no version":                 {version: "secret-text", want: errInquiryVersion},
		"another pin than installed": {change: func(p *proto.LaunchPayload) { p.HarnessVersion = "2.1.317" }, want: "pinned Claude Code version"},
	} {
		if tc.version == "" {
			tc.version = "2.1.358"
		}
		a, f, dir := inquiryAgent(t, tc.version, nil)
		p := inquiryPayload()
		if tc.change != nil {
			tc.change(&p)
		}
		launchInquiry(a, inqRun, p)
		refusedInquiry(t, what, a, f, dir, inqRun, tc.want)
	}
}

// SM-INQ-006: a node on which the lock can't be established starts nothing.
func TestInquiryLockNotEstablished(t *testing.T) {
	for what, tc := range map[string]struct {
		prepare func(t *testing.T, a *Agent, dir string)
		want    string
	}{
		"managed settings on the node": {func(_ *testing.T, a *Agent, dir string) {
			a.managedSettings = []string{filepath.Join(dir, "claude-bin")}
		}, errInquiryLock},
		"managed settings can't be told": {func(_ *testing.T, a *Agent, dir string) {
			a.managedSettings = []string{filepath.Join(dir, "claude-bin", "x")} // below a file: another error than "not there"
		}, errInquiryLock},
		"a repository around the data folder": {func(t *testing.T, _ *Agent, dir string) {
			if err := os.Mkdir(filepath.Join(dir, ".git"), 0o700); err != nil {
				t.Fatal(err)
			}
		}, errInquiryFolders},
		"a link as inquiries folder": {func(t *testing.T, _ *Agent, dir string) {
			if err := os.Symlink(t.TempDir(), filepath.Join(dir, "inquiries")); err != nil {
				t.Fatal(err)
			}
		}, errInquiryFolders},
		"an inquiries folder open to others": {func(t *testing.T, _ *Agent, dir string) {
			if err := os.Mkdir(filepath.Join(dir, "inquiries"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(filepath.Join(dir, "inquiries"), 0o755); err != nil { //nolint:gosec // the point
				t.Fatal(err)
			}
		}, errInquiryFolders},
	} {
		a, f, dir := inquiryAgent(t, "2.1.358", nil)
		tc.prepare(t, a, dir)
		launchInquiry(a, inqRun, inquiryPayload())
		refusedInquiry(t, what, a, f, dir, inqRun, tc.want)
	}

	// A folder that is there already is never used again, and it is not this launch's to remove. The run ID's letter case
	// makes no other folder.
	a, f, _ := inquiryAgent(t, "2.1.358", nil)
	root := a.inquiryRoot(strings.ToUpper(inqRun))
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	launchInquiry(a, inqRun, inquiryPayload())
	if row := getRun(t, a, inqRun); row.State != proto.RunFailed || row.Error != errInquiryFolders || len(f.LiveByLabel("spaceman.run", inqRun)) != 0 {
		t.Errorf("a used folder: run %s: %s", row.State, row.Error)
	}
	if _, err := os.Stat(root); err != nil {
		t.Errorf("the other launch's folder: %v", err)
	}
}

// SM-INQ-006: what changes after the launch wrote it is seen right before the start.
func TestInquiryChangedBeforeStart(t *testing.T) {
	// linked replaces the file at path by a link to a file with the same content.
	linked := func(path string) error {
		b, err := os.ReadFile(path) //nolint:gosec // the test's own file
		if err != nil {
			return err
		}
		other := filepath.Join(t.TempDir(), "other")
		if err := os.WriteFile(other, b, 0o600); err != nil {
			return err
		}
		if err := os.Remove(path); err != nil {
			return err
		}
		return os.Symlink(other, path)
	}
	for what, change := range map[string]func(dir, root string) error{
		"other settings": func(dir, _ string) error {
			return os.WriteFile(filepath.Join(dir, "runs", inqRun, "settings.json"), []byte("{}"), 0o600)
		},
		"another seeded state": func(_, root string) error {
			return os.WriteFile(filepath.Join(root, "config", ".claude.json"), []byte("{}"), 0o600)
		},
		"a link as MCP file": func(dir, _ string) error { return linked(filepath.Join(dir, "runs", inqRun, "mcp.json")) },
		"a link as seeded state": func(_, root string) error {
			return linked(filepath.Join(root, "config", ".claude.json"))
		},
		"a repository around the data folder": func(dir, _ string) error { return os.Mkdir(filepath.Join(dir, ".git"), 0o700) },
	} {
		a, f, dir := inquiryAgent(t, "2.1.358", nil)
		a.beforeLastCheck = func() {
			if err := change(dir, a.inquiryRoot(inqRun)); err != nil {
				t.Errorf("%s: %v", what, err)
			}
		}
		launchInquiry(a, inqRun, inquiryPayload())
		refusedInquiry(t, what, a, f, dir, inqRun, errInquiryLock)
	}
}

// SM-INQ-006: a launch from a data folder that names the user or the host starts nothing.
func TestInquiryDataFolderIsNeutral(t *testing.T) {
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{host, u.Username} {
		if name == "" || name == "spaceman-agent" { // the agent's own name is no secret
			continue
		}
		a, f, dir := inquiryAgent(t, "2.1.358", nil)
		data := filepath.Join(dir, name)
		if err := os.Mkdir(data, 0o700); err != nil {
			t.Fatal(err)
		}
		a.o.DataDir = data
		launchInquiry(a, inqRun, inquiryPayload())
		refusedInquiry(t, "a data folder named "+name, a, f, data, inqRun, errInquiryFolders)
	}
}

// An inquiry whose repositories can't be fetched does not start, nor one whose agent can't ask central which they are.
func TestInquiryNeedsItsSources(t *testing.T) {
	a, f, dir := inquiryAgent(t, "2.1.358", nil)
	a.pinSources = func(_ context.Context, runID, token string) error {
		if runID != inqRun || token != "run-token" || len(f.LiveByLabel("spaceman.run", inqRun)) != 0 {
			t.Errorf("asked for %q with token %v, or after the start", runID, token != "")
		}
		return errors.New("remote: no such repository /home/alice")
	}
	launchInquiry(a, inqRun, inquiryPayload())
	refusedInquiry(t, "a fetch that fails", a, f, dir, inqRun, proto.InquiryNoSource)

	a, f, dir = inquiryAgent(t, "2.1.358", nil)
	a.pinSources = New(a.j, a.o).pinSources
	launchInquiry(a, inqRun, inquiryPayload())
	refusedInquiry(t, "the default", a, f, dir, inqRun, proto.InquiryNoSource)
}

// SM-INQ-006: a path that tells the model a user or the host is refused.
func TestInquiryPathIsNeutral(t *testing.T) {
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	for path, ok := range map[string]bool{"/var/lib/spaceman-agent/inquiries/x": true, "/data/inquiries/x": true, "/homes/inquiries/x": true,
		"/home/alice/data/inquiries/x": false, "/Users/alice/x": false, "/root/x": false, "/srv/" + strings.ToUpper(host) + "/inquiries/x": host == "spaceman-agent"} {
		if err := neutralPath(path); (err == nil) != ok {
			t.Errorf("%s: %v", path, err)
		}
	}
}

// The default list has the folder the contract names.
func TestManagedSettingsPaths(t *testing.T) {
	a, _ := ccAgent(t, t.TempDir(), nil, nil)
	if !slices.Contains(a.managedSettings, "/etc/claude-code") {
		t.Errorf("managed settings looked for at %v", a.managedSettings)
	}
}

// SM-INQ-006: the shim gives an inquiry run the file's variables and nothing it inherited, and starts nothing without them.
// It replaces its process, so every call is made in a child: a missing refusal would end the test run as a success.
func TestLaunchExactEnvironment(t *testing.T) {
	dir := t.TempDir()
	// Something a relative command would find.
	if err := os.WriteFile(filepath.Join(dir, "env"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil { //nolint:gosec // a program
		t.Fatal(err)
	}
	run := func(command string) (string, error) {
		cmd := exec.Command(os.Args[0], "-test.run=TestLaunchExactHelper") //nolint:gosec // this test binary
		cmd.Dir = dir
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "SM_EXACT_HELPER=" + command, "HOME=/node/home", "HALLPASS_SESSION=s", "LD_LIBRARY_PATH=/x", "HTTPS_PROXY=http://proxy.example"}
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	refused := func(what, command, want string) {
		t.Helper()
		if out, err := run(command); err == nil || !strings.Contains(out, want) {
			t.Errorf("%s: %v, want a refusal with %q: %s", what, err, want, out)
		}
	}
	if err := writeSecrets(dir, map[string]string{"PATH": "/usr/bin:/bin", "HOME": "/i/home"}, "tok"); err != nil {
		t.Fatal(err)
	}
	out, err := run("/usr/bin/env")
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	got := strings.Split(strings.TrimSpace(out), "\n")
	slices.Sort(got)
	if want := []string{"HOME=/i/home", "PATH=/usr/bin:/bin", "SPACEMAN_RUN_TOKEN=tok"}; !slices.Equal(got, want) {
		t.Errorf("environment %q, want exactly %q", got, want)
	}
	refused("the secrets file of the first run, which removed it", "/usr/bin/env", "launch: secrets file")
	for content, want := range map[string]string{
		"{}": "no environment", "[]": "not a JSON object", `{"A=B":"c"}`: "an invalid variable", `{"":"c"}`: "an invalid variable",
	} {
		if err := os.WriteFile(filepath.Join(dir, SecretsFile), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		refused(content, "/usr/bin/env", want)
	}
	if err := writeSecrets(dir, map[string]string{"PATH": "/usr/bin:/bin"}, "tok"); err != nil {
		t.Fatal(err)
	}
	refused("a program looked up on PATH", "env", "a command by absolute path")
}

func TestLaunchExactHelper(t *testing.T) {
	command := os.Getenv("SM_EXACT_HELPER")
	if command == "" {
		t.Skip("helper")
	}
	t.Fatal(LaunchExact(SecretsFile, []string{command}))
}

const (
	logPre  = "2026-12-27T10:00:00.000Z [DEBUG] Remote settings: "
	logNone = logPre + "No settings found (404)\n" + logPre + "Saved empty sentinel (404 response)\n"
)

// SM-INQ-009: the settings check is made once the program has ended, before its end is reported, and stays as it is.
func TestInquirySettingsCheck(t *testing.T) {
	ctx := context.Background()
	for what, tc := range map[string]struct {
		leave func(log string) error
		want  string
	}{
		"none": {func(p string) error { return os.WriteFile(p, []byte(logNone), 0o600) }, proto.InquirySettingsNone},
		"applied": {func(p string) error {
			return os.WriteFile(p, []byte(logNone+logPre+"Applied new settings successfully\n"), 0o600)
		}, proto.InquirySettingsUnexpected},
		"failed": {func(p string) error { return os.WriteFile(p, []byte(logPre+"Fetch attempt failed (timeout)\n"), 0o600) }, proto.InquirySettingsFetchFailed},
		"no log": {func(string) error { return nil }, proto.InquirySettingsMissing},
		"a link": {func(p string) error {
			if err := os.WriteFile(p+".other", []byte(logNone), 0o600); err != nil {
				return err
			}
			return os.Symlink(p+".other", p)
		}, proto.InquirySettingsUnexpected},
		"a pipe":   {func(p string) error { return syscall.Mkfifo(p, 0o600) }, proto.InquirySettingsUnexpected},
		"a folder": {func(p string) error { return os.Mkdir(p, 0o700) }, proto.InquirySettingsUnexpected},
		"too large": {func(p string) error {
			if err := os.WriteFile(p, []byte(logNone), 0o600); err != nil {
				return err
			}
			return os.Truncate(p, inquiryLogMax+1)
		}, proto.InquirySettingsUnexpected},
	} {
		a, f, _ := inquiryAgent(t, "2.1.358", nil)
		launchInquiry(a, inqRun, inquiryPayload())
		row := getRun(t, a, inqRun)
		if row.State != proto.RunRunning || row.InquirySettings != "" || row.report(a.now()).InquirySettings != "" {
			t.Fatalf("%s: live run %s: %s, settings %q", what, row.State, row.Error, row.InquirySettings)
		}
		log := filepath.Join(a.inquiryRoot(inqRun), "config", harness.ClaudeDebugLog)
		if err := tc.leave(log); err != nil {
			t.Fatal(err)
		}
		end := func() runRow {
			p, err := f.Get(ctx, row.TerminalID)
			if err != nil {
				t.Fatal(err)
			}
			a.observe(ctx, getRun(t, a, inqRun), *p, false)
			return getRun(t, a, inqRun)
		}
		if got := end(); got.InquirySettings != "" {
			t.Errorf("%s: checked while the program runs", what)
		}
		f.Exit(row.TerminalID, 0, "exited")
		if got := end(); got.State != proto.RunExited || got.InquirySettings != tc.want || got.report(a.now()).InquirySettings != tc.want {
			t.Errorf("%s: run %s, settings %q, want %q", what, got.State, got.InquirySettings, tc.want)
		}
		_ = os.RemoveAll(log)
		if got := end(); got.InquirySettings != tc.want {
			t.Errorf("%s: a later look changed the check to %q", what, got.InquirySettings)
		}
	}

	// A program the core no longer knows: the log is read too, and the run is lost.
	a, f, _ := inquiryAgent(t, "2.1.358", nil)
	launchInquiry(a, inqRun, inquiryPayload())
	row := getRun(t, a, inqRun)
	if err := f.Remove(ctx, row.TerminalID); err != nil {
		t.Fatal(err)
	}
	if err := a.reconcileRunner(ctx); err != nil {
		t.Fatal(err)
	}
	if got := getRun(t, a, inqRun); got.State != proto.RunLost || got.InquirySettings != proto.InquirySettingsMissing {
		t.Errorf("run %s, settings %q", got.State, got.InquirySettings)
	}
}

// SM-INQ-015: whatever is journaled as an inquiry run's error, its reports carry a fixed text.
func TestInquiryErrorsAreFixed(t *testing.T) {
	for in, want := range map[string]string{"": "", errInquiryLock: errInquiryLock, errUnguarded: errUnguarded, errRestartedBeforeStart: errRestartedBeforeStart,
		"start: the model said X": errInquiryOther, errInquiryLock + ": /home/alice": errInquiryOther} {
		if got := (runRow{Kind: proto.KindInquiry, Error: in}).report(time.Now()).Error; got != want {
			t.Errorf("%q is reported as %q, want %q", in, got, want)
		}
		if got := (runRow{Kind: "worker", Error: in}).report(time.Now()).Error; got != in {
			t.Errorf("a worker's %q is reported as %q", in, got)
		}
	}
}

// SM-INQ-005, SM-INQ-006: nothing is typed into an inquiry run's terminal, by central, an operator, a stop or the dialog
// watch, and nothing its screen or its program says is reported.
func TestInquiryTerminalTakesNothing(t *testing.T) {
	old := dialogQuiet
	dialogQuiet = 50 * time.Millisecond
	t.Cleanup(func() { dialogQuiet = old })
	a, f, _ := inquiryAgent(t, "2.1.358", nil)
	fc := newWSCentral(t, proto.MinorInquiry)
	e := &dialogEnv{t: t, a: a, f: f, run: ids.New(ids.Run), space: ids.New(ids.Space)}
	startAgent(t, a, fc, clock.System{})
	fc.next(t, proto.TypeHello)
	a.mu.Lock()
	a.leases[e.space] = leaseRow{SpaceID: e.space, Generation: 1, ExpiresAt: time.Now().Add(time.Hour), Workdir: "cc"}
	a.mu.Unlock()
	e.collect(fc)
	waitFor(t, "connected", func() bool { return a.protocolAtLeast(proto.MinorInquiry) })
	a.launch(context.Background(), proto.Command{CommandID: ids.New(ids.Command), Kind: proto.CmdLaunch, SpaceID: e.space, RunID: e.run, Generation: 1}, inquiryPayload())
	row := getRun(t, a, e.run)
	if row.State != proto.RunRunning {
		t.Fatalf("run %s: %s", row.State, row.Error)
	}
	e.term = row.TerminalID
	waitFor(t, "recorder attached", func() bool { return f.Observed(e.term) > 0 })
	f.SetStatusReport(e.term, runner.Status{})
	e.show(fixture(t, "claude-2.1.328-code-mode.txt")) // a worker's watch answers this one
	f.SetStatusReport(e.term, runner.Status{State: "blocked", App: "claude-code", Kind: "said-by-the-model"})
	quiet()
	for kind, payload := range map[string]any{proto.CmdInput: proto.InputPayload{Text: "hello", Force: true}, proto.CmdInterrupt: struct{}{}} {
		id := ids.New(ids.Command)
		a.command(context.Background(), proto.Command{CommandID: id, IdempotencyKey: id, Kind: kind, SpaceID: e.space, RunID: e.run, Generation: 1, Payload: mustJSONT(t, payload)})
		waitFor(t, "ack", func() bool { return e.ackReason(id) != "" })
		if got := e.ackReason(id); got != proto.AckRejected+": "+proto.RefusedInquiry {
			t.Errorf("%s: %s", kind, got)
		}
	}
	a.startTakeover(context.Background(), proto.Takeover{TakeoverID: "tko_1", SpaceID: e.space, RunID: e.run, Generation: 1})
	if a.takenOver(e.run) || f.TakeoverAttached(e.term) != 0 {
		t.Error("the terminal was taken over")
	}
	if p, _ := f.Get(context.Background(), e.term); p.State != runner.StateLive || len(f.KeysPressed(e.term)) != 0 || len(f.Inputs(e.term)) != 0 {
		t.Errorf("terminal %s, keys %v, inputs %v", p.State, f.KeysPressed(e.term), f.Inputs(e.term))
	}
	a.stop(context.Background(), e.run, "interrupt", time.Second, "test")
	if got := getRun(t, a, e.run); got.State != proto.RunExited || got.Reason != "killed" { // Fake.Interrupt would say "exited"
		t.Errorf("after a stop: %s, %q", got.State, got.Reason)
	}
	waitFor(t, "the end's report", func() bool { return e.lastReport().State == proto.RunExited })
	for _, r := range e.reportsFor() {
		if r.Status != "" || r.StatusKind != "" || r.Turn != 0 || r.Error != "" {
			t.Errorf("reported status %q, kind %q, turn %d, error %q", r.Status, r.StatusKind, r.Turn, r.Error)
		}
	}
	if r := e.lastReport(); r.InquirySettings != proto.InquirySettingsMissing {
		t.Errorf("the end's report has the settings check %q", r.InquirySettings)
	}
	if ds := e.dialogs(); len(ds) != 0 {
		t.Errorf("dialogs reported: %+v", ds)
	}
}

// The transcript of an inquiry run is found in its own folder, for its usage and for the people who may read it.
func TestInquiryTranscript(t *testing.T) {
	ctx := context.Background()
	a, _, _ := inquiryAgent(t, "2.1.358", nil)
	launchInquiry(a, inqRun, inquiryPayload())
	row := getRun(t, a, inqRun)
	want := filepath.Join(a.inquiryRoot(inqRun), "config", "projects", "-w", row.SessionID+".jsonl")
	if err := os.MkdirAll(filepath.Dir(want), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(want, []byte(runnertest.AssistantRecord("msg_1", time.Now())+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	abs, rel := a.transcriptOf(ctx, row)
	if abs != want || filepath.Join(a.transcriptBase(ctx, row), rel) != want {
		t.Errorf("transcript %q (%q), want %q", abs, rel, want)
	}
	if u := a.usageReport(ctx, row, true); len(u.Models) != 1 {
		t.Errorf("usage %+v", u)
	}
}

// SM-INQ-004: the bridge of an inquiry run offers its tools only, whatever the catalog says, and none of the node's own.
func TestInquiryBridgeTools(t *testing.T) {
	var list []proto.AgentTool
	for _, n := range append(proto.InquiryTools(), "spaceman_inbox_add", proto.ToolAttachmentGet, "up__echo") {
		list = append(list, proto.AgentTool{Name: n, InputSchema: json.RawMessage(`{"type":"object"}`), Upstream: strings.Contains(n, "__")})
	}
	catalog, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	socket := shortSocket(t)
	var refusal atomic.Pointer[string]
	got := scriptedAgent(t, socket, func(int) *bridgeResponse {
		if said := refusal.Load(); said != nil {
			return &bridgeResponse{Error: *said}
		}
		return &bridgeResponse{OK: true, Result: catalog}
	})
	go func() {
		for range got { //nolint:revive // only drained
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cr, sw := io.Pipe()
	sr, cw := io.Pipe()
	go func() { _ = MCPInquiryBridge(ctx, sr, sw, inqRun, socket) }()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "harness", Version: "test"}, nil).Connect(ctx, &mcp.IOTransport{Reader: cr, Writer: cw}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	res, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var tools []string
	for _, x := range res.Tools {
		tools = append(tools, x.Name)
	}
	slices.Sort(tools)
	if !slices.Equal(tools, proto.InquiryTools()) {
		t.Errorf("tools %v, want %v", tools, proto.InquiryTools())
	}

	// SM-INQ-013: a refusal is one of the fixed texts, whoever refuses.
	call := func(tool string) string {
		t.Helper()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: map[string]any{"x": 1}})
		if err != nil {
			return err.Error()
		}
		if !res.IsError {
			t.Errorf("%s is not refused", tool)
		}
		return res.Content[0].(*mcp.TextContent).Text
	}
	for _, tool := range proto.InquiryTools() {
		for _, said := range append(proto.InquiryRefusals(), "said: x", "invalid arguments for "+tool+": json: unknown field \"said\"", "") {
			refusal.Store(&said)
			want := said
			if !slices.Contains(proto.InquiryRefusals(), said) {
				want = proto.InquiryRefused
			}
			if got := call(tool); got != want {
				t.Errorf("%s refused with %q is told %q", tool, said, got)
			}
		}
	}
	if got := call("said"); got == "" || strings.Contains(got, "said") {
		t.Errorf("an unknown tool: %s", got)
	}
	_ = os.Remove(socket) // the node's agent is away
	hung, stop := context.WithTimeout(ctx, 100*time.Millisecond)
	defer stop()
	if res, err := cs.CallTool(hung, &mcp.CallToolParams{Name: "repo_list"}); err == nil && res.Content[0].(*mcp.TextContent).Text != proto.InquiryRefused {
		t.Errorf("without the agent: %+v", res)
	}
}
