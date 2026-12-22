package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/harness"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/runner"
	"github.com/aurimasniekis/go-spaceman/internal/runner/runnertest"
)

// Golden data directories of released agents (docs/contracts/adoption.md): testdata/adoption/<version> is what that
// release left behind with two live runs and one ended one. journal.sql is the journal as SQL, terminals.json the live
// terminals, data/ the text files of the data directory (leases, run directories, instance configuration). The data directory's path is {{DATA_DIR}} in all of them.

const (
	goldenSpace      = "spc_00000000000000000000000001"
	goldenClaudeRun  = "run_00000000000000000000000001"
	goldenCodexRun   = "run_00000000000000000000000002"
	goldenEndedRun   = "run_00000000000000000000000003"
	goldenToken      = "golden-token-of-" // followed by the run ID
	goldenDirPattern = "{{DATA_DIR}}"
)

// goldenNow is the time in every golden directory.
var goldenNow = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

type goldenTerminal struct {
	Name   string            `json:"name"`
	Argv   []string          `json:"argv"`
	Cwd    string            `json:"cwd"`
	Env    map[string]string `json:"env,omitempty"`
	Labels map[string]string `json:"labels"`
	Parent string            `json:"parent,omitempty"` // the parent's name
}

func goldenOptions(dir string, r runner.Runner) Options {
	return Options{DataDir: dir, Runner: r, AgentBinary: "/opt/spaceman/spaceman-agent", BridgeSocket: "/run/spaceman/bridge.sock",
		HarnessBinaries: map[string]string{harness.KindClaude: "claude", harness.KindCodex: "codex"}, Clock: clock.NewFake(goldenNow)}
}

// TestWriteAdoptionGolden writes the golden directory of the code it is compiled with to SM_ADOPTION_GOLDEN_OUT. It is
// skipped without it. For an older release, copy this file into a checkout of its tag.
func TestWriteAdoptionGolden(t *testing.T) {
	out := os.Getenv("SM_ADOPTION_GOLDEN_OUT")
	if out == "" {
		t.Skip("SM_ADOPTION_GOLDEN_OUT is not set")
	}
	ctx := context.Background()
	dir := t.TempDir()
	t.Setenv("HOME", filepath.Join(dir, "home")) // the dialog files name it
	j, err := OpenJournal(ctx, filepath.Join(dir, "journal"), nil, clock.NewFake(goldenNow))
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if err := os.MkdirAll(filepath.Join(dir, "leases"), 0o700); err != nil { // as Run does
		t.Fatal(err)
	}
	f := runnertest.New()
	a := New(j, goldenOptions(dir, f))
	a.mem.base = ctx
	a.grant(ctx, proto.LeaseGrant{SpaceID: goldenSpace, Generation: 3, ExpiresAt: goldenNow.Add(time.Minute), Workdir: "golden",
		DisconnectPolicy: "kill", Grace: 2 * time.Minute})
	for _, r := range []struct{ id, harness, instance string }{{goldenClaudeRun, harness.KindClaude, "ins_00000000000000000000000001"},
		{goldenCodexRun, harness.KindCodex, "ins_00000000000000000000000002"}, {goldenEndedRun, harness.KindClaude, "ins_00000000000000000000000003"}} {
		a.launch(ctx, proto.Command{CommandID: "cmd" + strings.TrimPrefix(r.id, "run"), IdempotencyKey: r.id, Kind: proto.CmdLaunch, SpaceID: goldenSpace, RunID: r.id, Generation: 3},
			proto.LaunchPayload{Harness: r.harness, Kind: "worker", Role: "implementor", InstanceID: r.instance, Prompt: "hello", RunToken: goldenToken + r.id})
		if row, err := j.getRun(ctx, r.id); err != nil || row.State != proto.RunRunning {
			t.Fatalf("%s: %+v, %v", r.id, row, err)
		}
	}
	a.stop(ctx, goldenEndedRun, "kill", 0, "golden")
	a.stopRecorders()
	a.drain(30 * time.Second)

	// Claude Code's project folder names spell the path with dashes.
	slug := regexp.MustCompile("[^A-Za-z0-9]").ReplaceAllString(dir, "-")
	generic := func(s string) string {
		return strings.ReplaceAll(strings.ReplaceAll(s, dir, goldenDirPattern), slug, "-data")
	}
	put := func(name, content string) {
		p := filepath.Join(out, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(generic(content)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	put("journal.sql", goldenDump(t, j))
	names := map[string]string{}
	live, err := f.List(ctx, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range live {
		names[p.ID] = p.Name
	}
	var terms []goldenTerminal
	for _, s := range f.Specs { // in start order, so a parent comes before its children
		for _, p := range live {
			if p.Name == s.Name {
				terms = append(terms, goldenTerminal{Name: s.Name, Argv: s.Argv, Cwd: s.Cwd, Env: s.Env, Labels: s.Labels, Parent: names[s.Parent]})
			}
		}
	}
	b, err := json.MarshalIndent(terms, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	put("terminals.json", string(b)+"\n")
	if err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (p == filepath.Join(dir, "journal") || d.Name() == "memory" || d.Name() == "automemory" || d.Name() == "recording") {
			return filepath.SkipDir // the journal is dumped; Git repositories and recordings are not part of the contract
		}
		if !d.Type().IsRegular() || d.Name() == SecretsFile { // the launcher shim removed the secrets before the harness started
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil || !utf8.Valid(b) {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		put(filepath.Join("data", rel), string(b))
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// goldenDump is the journal database as SQL.
func goldenDump(t *testing.T, j *Journal) string {
	t.Helper()
	ctx := context.Background()
	q := func(query string) [][]string {
		rows, err := j.s.ReadDB().QueryContext(ctx, query)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		cols, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		var out [][]string
		for rows.Next() {
			row := make([]string, len(cols))
			ptrs := make([]any, len(cols))
			for i := range row {
				ptrs[i] = &row[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			out = append(out, row)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	var b strings.Builder
	for _, p := range []string{"application_id", "user_version"} {
		fmt.Fprintf(&b, "PRAGMA %s = %s;\n", p, q("PRAGMA " + p)[0][0])
	}
	for _, o := range q(`SELECT type, name, sql FROM sqlite_master WHERE sql IS NOT NULL AND name NOT LIKE 'sqlite_%' ORDER BY type DESC, name`) {
		fmt.Fprintf(&b, "%s;\n", o[2])
		if o[0] != "table" {
			continue
		}
		var cols []string
		for _, c := range q(`SELECT name FROM pragma_table_info('` + o[1] + `')`) {
			cols = append(cols, c[0])
		}
		var lines []string
		for _, r := range q("SELECT quote(" + strings.Join(cols, "), quote(") + ") FROM " + o[1]) {
			lines = append(lines, fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s);\n", o[1], strings.Join(cols, ", "), strings.Join(r, ", ")))
		}
		sort.Strings(lines)
		b.WriteString(strings.Join(lines, ""))
	}
	return b.String()
}
