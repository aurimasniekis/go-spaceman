package agent

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/runner/runnertest"
)

// inqEnv is an inquiry run on a node with a repository to read, and a central that answers as the test says.
type inqEnv struct {
	t      *testing.T
	ctx    context.Context
	a      *Agent
	run    string
	origin string
	repo   string
	pins   map[string]string
	scope  proto.InquiryScope
	// refuse answers a record instead of recording it.
	refuse  *proto.InquiryReply
	records []proto.InquiryReads
}

func newInqEnv(t *testing.T, files map[string]string) *inqEnv {
	t.Helper()
	e := &inqEnv{t: t, ctx: context.Background(), a: restartableAgent(t, t.TempDir()), run: ids.New(ids.Run), origin: t.TempDir(), repo: ids.New(ids.Repository), pins: map[string]string{}}
	e.a.welcomed, e.a.bridgeSince = true, time.Now().Add(-bridgeRestartWait)
	gitRun(t, e.origin, "init", "-q", "-b", "main")
	e.commit(files)
	e.insert(e.run)
	e.scope = proto.InquiryScope{Version: 1, Level: "technical_read_only", ReadsLeft: 40, BytesLeft: 600_000}
	e.a.askInquiry = e.central
	return e
}

func (e *inqEnv) insert(run string) {
	e.t.Helper()
	if err := e.a.j.insertRun(e.ctx, runRow{RunID: run, SpaceID: ids.New(ids.Space), Generation: 1, Kind: proto.KindInquiry, TerminalName: RunName(run),
		InstanceID: ids.New(ids.Instance), Desired: "running", State: proto.RunRunning}); err != nil {
		e.t.Fatal(err)
	}
	if err := e.a.rememberRunToken(e.ctx, run, bridgeToken); err != nil {
		e.t.Fatal(err)
	}
}

func (e *inqEnv) commit(files map[string]string) string {
	e.t.Helper()
	for name, body := range files {
		p := filepath.Join(e.origin, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			e.t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			e.t.Fatal(err)
		}
	}
	gitRun(e.t, e.origin, "add", "-A", "-f")
	gitRun(e.t, e.origin, "commit", "-q", "-m", "x")
	return gitRun(e.t, e.origin, "rev-parse", "HEAD")
}

func (e *inqEnv) central(_ context.Context, c proto.InquiryCall) proto.InquiryReply {
	switch c.Op {
	case proto.InquirySources:
		return proto.InquiryReply{Sources: []proto.InquirySource{{Repository: proto.RepoSource{ID: e.repo, Name: "app", URL: e.origin}, Branch: "main", Commit: e.pins[e.repo]}}}
	case proto.InquiryPin:
		for _, p := range c.Pins {
			e.pins[p.RepositoryID] = p.Commit
		}
	case proto.InquiryScopeOp:
		s := e.scope
		s.Repositories = []proto.InquiryRepository{{ID: e.repo, Label: "app", Commit: e.pins[e.repo], ListedPaths: []string{"conf"}}}
		return proto.InquiryReply{Scope: &s}
	case proto.InquiryRecord:
		if e.refuse != nil {
			return *e.refuse
		}
		e.records = append(e.records, *c.Record)
		return proto.InquiryReply{ReadID: int64(len(e.records)) * 1000}
	}
	return proto.InquiryReply{}
}

func (e *inqEnv) pin() {
	e.t.Helper()
	if err := e.a.pinInquirySources(e.ctx, e.run, bridgeToken); err != nil {
		e.t.Fatal(err)
	}
}

// call makes a tool call as the bridge does and returns its text, or the refusal.
func (e *inqEnv) call(tool string, args map[string]any) (string, bridgeResponse) {
	e.t.Helper()
	b, err := json.Marshal(args)
	if err != nil {
		e.t.Fatal(err)
	}
	res := e.a.bridgeCall(e.ctx, bridgeRequest{Run: e.run, Token: bridgeToken, Tool: tool, Args: b})
	var text string
	if !res.OK && !slices.Contains(proto.InquiryRefusals(), res.Error) {
		e.t.Errorf("%s is refused with a text that isn't fixed: %s", tool, res.Error)
	}
	if res.OK {
		if err := json.Unmarshal(res.Result, &text); err != nil {
			e.t.Fatal(err)
		}
		if len(text) > 40_000 {
			e.t.Errorf("%s gave %d bytes", tool, len(text))
		}
	}
	return text, res
}

func (e *inqEnv) read(path string) (string, bridgeResponse) {
	e.t.Helper()
	return e.call("repo_read", map[string]any{"repository": "app", "path": path})
}

func (e *inqEnv) search(q string) string {
	e.t.Helper()
	text, res := e.call("repo_search", map[string]any{"repository": "app", "query": q, "ignore_case": true})
	if !res.OK {
		e.t.Fatalf("search: %+v", res)
	}
	return text
}

func testKey(t *testing.T) string {
	t.Helper()
	_, k, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: append(der, der...)}))
}

// SM-INQ-010, SM-INQ-011: only regular text files of the pinned commit are read, whatever a path tries.
func TestInquiryReadsOnlyTheRepository(t *testing.T) {
	ran := filepath.Join(t.TempDir(), "ran")
	program := "touch " + ran + "; cat"
	e := newInqEnv(t, map[string]string{
		"README.md": "needle in the readme\n", "docs/a.md": "needle in a doc\n", "main.go": "// needle in source\n", "conf/app.yaml": "x: needle\n", "other.yaml": "x: needle\n",
		".env": "x needle\n", "docs/.ENV.md": "needle\n", "Secrets/a.md": "needle\n", "docs/id_rsa.md": "needle\n", "AGENTS.md": "needle\n", ".github/Claude.md": "needle\n",
		"docs/bin.md": "needle\x00\n", "docs/latin.md": "needle \xff\n", "docs/big.md": "needle\n" + strings.Repeat("a line of text\n", 80_000),
		".gitattributes": "*.md filter=evil diff=evil\n", "docs/empty.md": "", "docs/ghp_" + strings.Repeat("a1B2", 8) + ".md": "needle\n"})
	for name, to := range map[string]string{"docs/link.md": "../.env", "docs/abs.md": "/etc/passwd", "linked": "docs"} {
		if err := os.Symlink(to, filepath.Join(e.origin, name)); err != nil {
			t.Fatal(err)
		}
	}
	sub := t.TempDir()
	gitRun(t, sub, "init", "-q")
	gitRun(t, sub, "commit", "-q", "--allow-empty", "-m", "x")
	gitRun(t, e.origin, "update-index", "--add", "--cacheinfo", "160000,"+gitRun(t, sub, "rev-parse", "HEAD")+",docs/sub.md")
	first := e.commit(nil)
	e.pin()
	if e.pins[e.repo] != first {
		t.Fatalf("pinned %q, want %q", e.pins[e.repo], first)
	}
	// What the branch gets later is not read, and programs the copy's configuration names are not run.
	e.commit(map[string]string{"README.md": "changed\n", "docs/new.md": "needle\n"})
	dir := filepath.Join(e.a.inquirySources(e.run), e.repo)
	for _, k := range []string{"filter.evil.smudge", "filter.evil.clean", "diff.evil.textconv", "diff.external", "core.fsmonitor", "core.sshCommand"} {
		gitRun(t, dir, "config", k, program)
	}

	for path, want := range map[string]string{"README.md": "1: needle in the readme\n", "docs/a.md": "needle in a doc", "main.go": "needle in source", "conf/app.yaml": "x: needle", "docs/empty.md": "is empty"} {
		if text, res := e.read(path); !res.OK || !strings.Contains(text, want) {
			t.Errorf("%s: %q %+v", path, text, res)
		}
	}
	records := len(e.records)
	for _, path := range []string{"other.yaml", ".env", "docs/.ENV.md", "Secrets/a.md", "docs/id_rsa.md", "AGENTS.md", ".github/Claude.md", "docs/bin.md", "docs/latin.md", "docs/big.md",
		"docs/link.md", "docs/abs.md", "linked/a.md", "docs/sub.md", "docs", "docs/new.md", "nope.md", "docs/ghp_" + strings.Repeat("a1B2", 8) + ".md", ".git/config"} {
		if _, res := e.read(path); res.OK || res.Error != errNoFile.Error() {
			t.Errorf("%s: %+v", path, res)
		}
	}
	for _, path := range []string{"", "..", "../README.md", "docs/../README.md", "/README.md", "/etc/passwd", dir + "/config", "-README.md", "--help", "HEAD:README.md", ":(top)README.md",
		"HEAD~1", "main@{1}", "docs//a.md", "docs\\a.md", "docs/a.md\n"} {
		if _, res := e.read(path); res.OK || res.Code != string(apperr.CodeInvalid) {
			t.Errorf("%q: %+v", path, res)
		}
		if path == "" {
			continue // a search of everything
		}
		if _, res := e.call("repo_search", map[string]any{"repository": "app", "query": "needle", "path": path}); res.OK {
			t.Errorf("a search in %q: %+v", path, res)
		}
	}
	if len(e.records) != records {
		t.Error("a refused read was recorded")
	}

	text := e.search("NEEDLE")
	if !strings.HasPrefix(text, "4 matching lines") {
		t.Errorf("search: %s", text)
	}
	list, _ := e.call("repo_list", map[string]any{"repository": "app"})
	for _, s := range []string{text, list} {
		for _, no := range []string{"other.yaml", "env", "ENV", "ecrets", "rsa", "AGENTS", "Claude", "big", "link", "abs", "sub.md", "new.md", "ghp_", "gitattributes"} {
			if strings.Contains(s, no) {
				t.Errorf("%q is in %q", no, s)
			}
		}
	}
	// A listing opens no file, so it names those that turn out to be no text.
	if !strings.HasSuffix(list, "\nREADME.md\nconf/app.yaml\ndocs/a.md\ndocs/bin.md\ndocs/empty.md\ndocs/latin.md\nmain.go\n") {
		t.Errorf("list: %q", list)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("git ran a program")
	}
	for _, args := range []map[string]any{{"repository": "other", "path": "README.md"}, {"path": "README.md"}, {"repository": e.repo, "path": "README.md"}, {"repository": "app", "path": "README.md", "commit": "HEAD"}} {
		if _, res := e.call("repo_read", args); res.OK {
			t.Errorf("%v: %+v", args, res)
		}
	}
	// Another run's token reads nothing.
	if res := e.a.bridgeCall(e.ctx, bridgeRequest{Run: e.run, Token: bridgeToken + "x", Tool: "repo_read", Args: json.RawMessage(`{"repository":"app","path":"README.md"}`)}); res.OK || res.Error != "unauthenticated run" {
		t.Errorf("a wrong token: %+v", res)
	}
}

// SM-INQ-012, SM-INQ-013: no record, no content; and every call goes by the settings of that moment.
func TestInquiryReadNeedsItsRecord(t *testing.T) {
	e := newInqEnv(t, map[string]string{"README.md": "one\ntwo needle\nthree\n", "docs/a.md": "needle\n"})
	e.pin()
	calls := map[string]map[string]any{"repo_read": {"path": "README.md", "from": 2, "to": 2}, "repo_search": {"query": "needle"}, "repo_list": {}}
	each := func(what string, ok bool) {
		t.Helper()
		for tool, args := range calls {
			args["repository"] = "app"
			if text, res := e.call(tool, args); res.OK != ok || (!ok && (text != "" || res.Result != nil || strings.Contains(res.Error, "needle") || strings.Contains(res.Error, "docs/"))) {
				t.Errorf("%s: %s: %q %+v", what, tool, text, res)
			}
		}
	}
	each("recorded", true)
	for _, r := range e.records {
		if r.Version != 1 || r.Commit != e.pins[e.repo] || r.RepositoryID != e.repo {
			t.Errorf("record %+v", r)
		}
		if r.Kind == proto.ReadFile && (len(r.Items) != 1 || r.Items[0].LineFrom != 2 || r.Items[0].LineTo != 2 || r.Items[0].BlobID == "" || r.Items[0].Bytes == 0) {
			t.Errorf("record %+v", r)
		}
		if r.Kind == proto.ReadSearch && len(r.Items) != 2 || r.Kind == proto.ReadListing && r.Bytes == 0 {
			t.Errorf("record %+v", r)
		}
	}
	e.refuse = &proto.InquiryReply{Error: errUsedUp.Error(), Code: "rate_limited"}
	each("over budget", false)
	e.refuse = &proto.InquiryReply{}
	each("no number", false)
	e.refuse = nil
	ask := e.a.askInquiry
	e.a.askInquiry = func(ctx context.Context, c proto.InquiryCall) proto.InquiryReply {
		if c.Op == proto.InquiryRecord {
			return e.a.sendInquiryCall(ctx, c) // there is no connection
		}
		return ask(ctx, c)
	}
	each("disconnected", false)
	e.a.askInquiry = nil
	each("disconnected before", false)
	e.a.askInquiry = ask
	e.scope.ReadsLeft = 0
	each("no reads left", false)
	e.scope.ReadsLeft, e.scope.BytesLeft = 1, 100
	each("no bytes left", false)
	e.scope.BytesLeft = 600_000
	e.scope.DeniedPaths = []string{"readme.md"}
	if _, res := e.read("README.md"); res.OK {
		t.Error("a path denied meanwhile is readable")
	}
	if text := e.search("needle"); strings.Contains(text, "README.md") {
		t.Errorf("a path denied meanwhile is found: %s", text)
	}
	e.scope.DeniedPaths, e.scope.Level = nil, "project_summary"
	if _, res := e.read("docs/a.md"); res.OK {
		t.Error("a lower level still reads documentation")
	}
}

// SM-INQ-014: a secret is masked in the whole file before a range or a search sees it, on results of any size.
func TestInquiryReadsAreMasked(t *testing.T) {
	key := testKey(t)
	lines := strings.Split(strings.TrimSpace(key), "\n")
	long := strings.Repeat("word ", 4_000)
	var many strings.Builder
	for i := range 5_000 {
		fmt.Fprintf(&many, "line %d of many\n", i+1)
	}
	e := newInqEnv(t, map[string]string{"docs/key.md": "before\n" + key + "after\n", "conf/a.yaml": "password: correcthorse\n", "docs/long.md": long + "\nnext\n", "docs/many.md": many.String()})
	e.pin()
	for from := 1; from <= len(lines)+2; from++ {
		text, res := e.call("repo_read", map[string]any{"repository": "app", "path": "docs/key.md", "from": from})
		if !res.OK {
			t.Fatalf("%+v", res)
		}
		for _, l := range lines[1 : len(lines)-1] {
			if strings.Contains(text, l) {
				t.Errorf("from %d: a line of the key", from)
			}
		}
		if !strings.Contains(text, fmt.Sprintf("%d: after\n", len(lines)+2)) {
			t.Errorf("from %d: %q", from, text)
		}
	}
	for _, q := range []string{lines[1][:10], lines[len(lines)-2][:6], "correcthorse"} {
		if text := e.search(q); !strings.HasPrefix(text, "0 matching lines") {
			t.Errorf("a search finds a secret: %s", text)
		}
	}
	// The part of a line that doesn't fit is named and can't be read; the lines after it can.
	text, _ := e.read("docs/long.md")
	if !strings.Contains(text, "[line cut after 10000 of 20000 bytes; the rest can't be read]") || !strings.Contains(text, "\n2: next\n") {
		t.Errorf("long line: %q", text[max(0, len(text)-200):])
	}
	text, _ = e.read("docs/many.md")
	var end int
	if _, after, ok := strings.Cut(text, "go on with from="); !ok {
		t.Fatalf("a file that doesn't fit: %q", text[:200])
	} else if _, err := fmt.Sscanf(after, "%d", &end); err != nil {
		t.Fatal(err)
	}
	if text, _ = e.call("repo_read", map[string]any{"repository": "app", "path": "docs/many.md", "from": end}); !strings.Contains(text, fmt.Sprintf("\n%d: line %d of many\n", end, end)) {
		t.Errorf("from %d: %q", end, text[:200])
	}
	if text := e.search("of many"); !strings.HasPrefix(text, "50 matching lines") || !strings.Contains(text, "cut short after 50 lines") {
		t.Errorf("many matches: %q", text[:200])
	}
}

// SM-INQ-010: one search stops at its limits and says so.
func TestInquirySearchStops(t *testing.T) {
	files := map[string]string{}
	for i := range 20 {
		files[fmt.Sprintf("docs/%02d.md", i)] = strings.Repeat("some text\n", 100)
	}
	e := newInqEnv(t, files)
	e.pin()
	times, count, size := searchTime, searchFiles, searchBytes
	t.Cleanup(func() { searchTime, searchFiles, searchBytes = times, count, size })
	for what, set := range map[string]func(){
		"after 3 files":     func() { searchFiles = 3 },
		"after 0 MiB":       func() { searchBytes = 2500 },
		"at its time limit": func() { searchTime = 0 },
	} {
		searchTime, searchFiles, searchBytes = times, count, size
		set()
		if text := e.search("nothing"); !strings.HasPrefix(text, "0 matching") || !strings.Contains(text, "cut short "+what) {
			t.Errorf("%s: %s", what, text)
		}
	}
	if n := len(e.records); n != 3 {
		t.Errorf("%d records: a search without a hit counts too", n)
	}
}

// SM-INQ-010, SM-INQ-013: a second run gets the first one's commit; the copies go when a run ends, also after a crash; a
// repository that can't be fetched leaves nothing.
func TestInquirySources(t *testing.T) {
	e := newInqEnv(t, map[string]string{"README.md": "first\n"})
	e.pin()
	first := e.pins[e.repo]
	e.commit(map[string]string{"README.md": "second\n"})
	gone := func(run string) bool {
		_, err := os.Lstat(e.a.inquirySources(run))
		return os.IsNotExist(err)
	}
	row := getRun(t, e.a, e.run)
	row.State = proto.RunExited
	if err := e.a.j.updateRun(e.ctx, row); err != nil {
		t.Fatal(err)
	}
	e.a.o.Runner = runnertest.New()
	e.a.runEndHooks(e.ctx, row, false)
	e.a.drain(10 * time.Second)
	if !gone(e.run) {
		t.Error("the copies outlived their run")
	}
	// Left behind by a crash: of an ended run and of one the journal doesn't know.
	unknown := ids.New(ids.Run)
	for _, run := range []string{e.run, unknown} {
		if err := os.MkdirAll(e.a.inquirySources(run), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	ended := e.run
	e.run = ids.New(ids.Run)
	e.insert(e.run)
	e.pin()
	if !gone(ended) || !gone(unknown) || gone(e.run) {
		t.Error("the sweep took the wrong copies")
	}
	if text, _ := e.read("README.md"); e.pins[e.repo] != first || !strings.Contains(text, "1: first\n") {
		t.Errorf("the second run reads %q", text)
	}

	fails := func(what string) {
		t.Helper()
		if err := e.a.pinInquirySources(e.ctx, e.run, bridgeToken); err == nil || !gone(e.run) {
			t.Errorf("%s: %v, copies gone %v", what, err, gone(e.run))
		}
	}
	size := maxInquirySources
	maxInquirySources = 10
	fails("too big")
	maxInquirySources = size
	origin := e.origin
	for _, url := range []string{"", "ext::sh -c true", filepath.Join(origin, "nope")} {
		e.origin = url
		fails(url)
	}
	e.origin = origin
	e.pins[e.repo] = strings.Repeat("a", 40)
	fails("a commit that isn't there")
	e.pins[e.repo] = ""
	ask := e.a.askInquiry
	e.a.askInquiry = func(ctx context.Context, c proto.InquiryCall) proto.InquiryReply {
		if c.Op == proto.InquiryPin {
			return proto.InquiryReply{Error: "no"}
		}
		return ask(ctx, c)
	}
	fails("not pinned")
	e.a.askInquiry = func(ctx context.Context, c proto.InquiryCall) proto.InquiryReply {
		if c.Op == proto.InquiryPin {
			row := getRun(t, e.a, e.run)
			row.State = proto.RunExited
			if err := e.a.j.updateRun(ctx, row); err != nil {
				t.Error(err)
			}
		}
		return ask(ctx, c)
	}
	fails("ended meanwhile")
}

// The bridge serves an inquiry's names only to an inquiry run, and that run nothing else.
func TestInquiryNamesNeedAnInquiryCatalog(t *testing.T) {
	names := func(inquiry bool) (out []string) {
		t.Helper()
		for _, x := range fetchCatalog(context.Background(), func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
			obj := json.RawMessage(`{"type":"object"}`)
			return json.Marshal([]proto.AgentTool{{Name: "repo_read", InputSchema: obj}, {Name: "bash", InputSchema: obj}, {Name: "spaceman_x", InputSchema: obj}})
		}, inquiry) {
			out = append(out, x.Name)
		}
		return out
	}
	if got := fmt.Sprint(names(true), names(false)); got != "[repo_read] [spaceman_x]" {
		t.Error(got)
	}
}
