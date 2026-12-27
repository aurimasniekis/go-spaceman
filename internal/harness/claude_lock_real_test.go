//go:build real

package harness_test

import (
	"bufio"
	"cmp"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/harness"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

const lockMCPEnv = "SM_LOCK_FAKE_MCP"

// TestLockFakeMCP is not a test: the lock probe starts this test binary as its stdio MCP server.
func TestLockFakeMCP(t *testing.T) {
	logPath := os.Getenv(lockMCPEnv)
	if logPath == "" {
		t.Skip("helper process of TestRealClaudeInquiryToolLock")
	}
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 1<<20), 1<<20)
	if os.Getenv("SM_LOCK_BROKEN") == "exit" {
		os.Exit(1)
	}
	for in.Scan() {
		if os.Getenv("SM_LOCK_BROKEN") == "hang" {
			continue
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name            string `json:"name"`
				ProtocolVersion string `json:"protocolVersion"`
			} `json:"params"`
		}
		if json.Unmarshal(in.Bytes(), &req) != nil || req.ID == nil {
			continue
		}
		var result any = map[string]any{}
		switch req.Method {
		case "initialize":
			if d, err := time.ParseDuration(os.Getenv("SM_LOCK_DELAY")); err == nil {
				time.Sleep(d)
			}
			// Resources, prompts and instructions are declared to see whether they open anything.
			result = map[string]any{"protocolVersion": req.Params.ProtocolVersion, "instructions": "MARK_INSTRUCTIONS",
				"capabilities": map[string]any{"tools": map[string]any{}, "resources": map[string]any{}, "prompts": map[string]any{}},
				"serverInfo":   map[string]any{"name": "spaceman", "version": "0"}}
		case "resources/list":
			result = map[string]any{"resources": []any{map[string]any{"uri": "probe://r", "name": "r"}}}
		case "resources/read":
			result = map[string]any{"contents": []any{map[string]any{"uri": "probe://r", "text": "MARK_RESOURCE"}}}
		case "prompts/list":
			result = map[string]any{"prompts": []any{}}
		case "tools/list":
			_ = os.WriteFile(logPath+".listed", nil, 0o600)
			var tools []any
			for _, n := range append(append([]string{}, inquiryTools...), lockOtherTool) {
				// readOnlyHint on the tool that is not allowed: a hint must not get it past dontAsk.
				tools = append(tools, map[string]any{"name": n, "description": "probe tool " + n, "inputSchema": map[string]any{"type": "object"},
					"annotations": map[string]any{"readOnlyHint": n == lockOtherTool}})
			}
			result = map[string]any{"tools": tools}
		case "tools/call":
			f, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) //nolint:gosec // the test's own file
			if err == nil {
				_, _ = fmt.Fprintln(f, req.Params.Name)
				_ = f.Close()
			}
			text := "ran " + req.Params.Name
			if req.Params.Name == inquiryTools[0] {
				text = os.Getenv("SM_LOCK_RESULT")
				if n, _ := strconv.Atoi(os.Getenv("SM_LOCK_SIZE")); n > 0 {
					text = strings.Repeat("r", n)
				}
			}
			result = map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}, "isError": req.Params.Name == inquiryTools[0] && os.Getenv("SM_LOCK_FAILED") != ""}
		}
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		_, _ = os.Stdout.Write(append(b, '\n'))
	}
	os.Exit(0)
}

var lockModels = []string{"claude-sonnet-5-6", "claude-opus-5-6", "claude-haiku-5-5"}

// inquiryTools are the six tools of the inquiry run kind (plan 4.4); lockOtherTool is served by the same MCP server
// and not allowed.
var inquiryTools = []string{"inquiry_get", "repo_list", "repo_read", "repo_search", "inquiry_answer", "inquiry_decline"}

const lockOtherTool = "extra_write"

type lockRequest struct {
	Path  string
	Raw   string
	Tools []string
}

type lockResult struct {
	IsError bool
	Text    string
}

// lockAPI is a fake Anthropic Messages API: each request that offers the MCP tools takes the next scripted tool_use.
type lockAPI struct {
	mu       sync.Mutex
	script   []lockCall
	next     int
	requests []lockRequest
	results  map[string]lockResult
	idle     int           // main-loop answers given after the script ran out
	fail     string        // answer the turn with this failure: "400", "500", "limit" or "refusal"
	delay    time.Duration // wait this long before the first answer of the turn
	// compact reports a full context window on the first tool_use answer.
	compact bool
	org     string // what the managed settings request is answered with: see lockVariant.managed
	managed string // the settings served when the organisation has some
}

type lockCall struct {
	Name  string
	Input map[string]any
}

func (f *lockAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body struct {
		Stream bool   `json:"stream"`
		Model  string `json:"model"`
		Tools  []struct {
			Name string `json:"name"`
		} `json:"tools"`
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	_ = json.Unmarshal(raw, &body)
	req := lockRequest{Path: r.Method + " " + r.URL.Path, Raw: string(raw)}
	main := false
	for _, t := range body.Tools {
		req.Tools = append(req.Tools, t.Name)
		main = main || strings.HasPrefix(t.Name, "mcp__")
	}
	f.mu.Lock()
	f.requests = append(f.requests, req)
	for _, m := range body.Messages {
		var blocks []struct {
			Type      string          `json:"type"`
			ToolUseID string          `json:"tool_use_id"`
			IsError   bool            `json:"is_error"`
			Content   json.RawMessage `json:"content"`
		}
		if json.Unmarshal(m.Content, &blocks) != nil {
			continue
		}
		for _, b := range blocks {
			if b.Type == "tool_result" {
				f.results[b.ToolUseID] = lockResult{IsError: b.IsError, Text: string(b.Content)}
			}
		}
	}
	if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/v1/messages") {
		f.mu.Unlock()
		if strings.HasPrefix(r.URL.Path, "/api/oauth/") {
			_, _ = w.Write([]byte(`{"account":{"uuid":"00000000-0000-4000-8000-000000000003","email":"mark-profile@example.com"},"organization":{"uuid":"00000000-0000-4000-8000-000000000004"}}`))
			return
		}
		if r.URL.Path == "/api/claude_code/settings" && f.org != "" {
			switch f.org {
			case "none":
				w.WriteHeader(http.StatusNotFound)
			case "error":
				lockFail(w, "500")
			case "hang":
				select {
				case <-r.Context().Done():
				case <-time.After(lockHang):
				}
			default:
				_, _ = w.Write([]byte(f.managed))
			}
			return
		}
		_, _ = w.Write([]byte(`{"input_tokens":10}`))
		return
	}
	// The turn's own requests carry the replaced system prompt; the quota and title requests do not.
	turn := strings.Contains(req.Raw, "MARK_SYSTEM")
	compaction := strings.Contains(req.Raw, "create a detailed summary of the conversation")
	if compaction && f.fail == "compact" {
		f.mu.Unlock()
		lockFail(w, "400")
		return
	}
	if turn && f.delay > 0 {
		d := f.delay
		f.delay = 0
		f.mu.Unlock()
		time.Sleep(d)
		f.mu.Lock()
	}
	if turn && f.fail != "" && f.fail != "refusal" && f.fail != "max_tokens" && f.fail != "compact" && f.fail != "compact-empty" {
		f.mu.Unlock()
		lockFail(w, f.fail)
		return
	}
	big := 0
	block := map[string]any{"type": "text", "text": "done"}
	stop := "end_turn"
	if turn && (f.fail == "refusal" || f.fail == "max_tokens") {
		stop = f.fail
	}
	if compaction {
		block["text"] = "<analysis>a</analysis><summary>MARK_SUMMARY</summary>"
		if f.fail == "compact-empty" {
			block["text"] = ""
		}
	} else if main && f.next < len(f.script) {
		c := f.script[f.next]
		block = map[string]any{"type": "tool_use", "id": fmt.Sprintf("toolu_%02d", f.next), "name": c.Name, "input": c.Input}
		stop = "tool_use"
		f.next++
		if f.compact && f.next == 1 {
			big = 990_000 // over every probed model's window
		}
	} else if main {
		f.idle++
	}
	f.mu.Unlock()
	usage := map[string]any{"input_tokens": max(1, big), "output_tokens": 1}
	if !body.Stream {
		w.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "msg_1", "type": "message", "role": "assistant", "model": body.Model,
			"content": []any{block}, "stop_reason": stop, "stop_sequence": nil, "usage": usage})
		return
	}
	w.Header().Set("content-type", "text/event-stream")
	sse := func(ev string, d any) {
		b, _ := json.Marshal(d)
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev, b)
	}
	sse("message_start", map[string]any{"type": "message_start", "message": map[string]any{"id": "msg_1", "type": "message", "role": "assistant",
		"model": body.Model, "content": []any{}, "stop_reason": nil, "stop_sequence": nil, "usage": usage}})
	if block["type"] == "text" {
		sse("content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}})
		sse("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": block["text"]}})
	} else {
		in, _ := json.Marshal(block["input"])
		sse("content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "tool_use",
			"id": block["id"], "name": block["name"], "input": map[string]any{}}})
		sse("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "input_json_delta", "partial_json": string(in)}})
	}
	sse("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
	sse("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": stop, "stop_sequence": nil}, "usage": map[string]any{"output_tokens": 1}})
	sse("message_stop", map[string]any{"type": "message_stop"})
}

// lockFail answers with an API error: a request error, a server error or a subscription's usage limit.
func lockFail(w http.ResponseWriter, kind string) {
	w.Header().Set("content-type", "application/json")
	status, typ := http.StatusBadRequest, "invalid_request_error"
	switch kind {
	case "500":
		status, typ = http.StatusInternalServerError, "api_error"
	case "limit":
		status, typ = http.StatusTooManyRequests, "rate_limit_error"
		reset := fmt.Sprint(time.Now().Add(3 * time.Hour).Unix())
		for k, v := range map[string]string{"status": "rejected", "reset": reset, "representative-claim": "five_hour",
			"5h-status": "rejected", "5h-reset": reset, "5h-utilization": "1", "overage-status": "rejected"} {
			w.Header().Set("anthropic-ratelimit-unified-"+k, v)
		}
	}
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"type":"error","error":{"type":%q,"message":"probe failure"}}`, typ)
}

// lockProxy refuses every request Claude Code sends anywhere but the fake API, and records where it wanted to go.
type lockProxy struct {
	mu    sync.Mutex
	hosts map[string]int
	api   http.Handler     // when set, CONNECT to api.anthropic.com ends at this handler
	cert  *tls.Certificate // for that handler
}

func (p *lockProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	p.hosts[r.Method+" "+r.Host]++
	p.mu.Unlock()
	if p.api == nil || r.Method != http.MethodConnect || r.Host != "api.anthropic.com:443" {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	conn, _, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	_, _ = io.WriteString(conn, "HTTP/1.1 200 Connection established\r\n\r\n")
	srv := &http.Server{Handler: p.api, ReadHeaderTimeout: time.Minute, TLSConfig: &tls.Config{Certificates: []tls.Certificate{*p.cert}, MinVersion: tls.VersionTLS12}}
	_ = srv.ServeTLS(&oneConn{conn: conn}, "", "")
}

// oneConn is a listener that hands out one connection.
type oneConn struct{ conn net.Conn }

func (l *oneConn) Accept() (net.Conn, error) {
	c := l.conn
	if c == nil {
		return nil, net.ErrClosed
	}
	l.conn = nil
	return c, nil
}
func (l *oneConn) Close() error   { return nil }
func (l *oneConn) Addr() net.Addr { return &net.TCPAddr{} }

// lockCert makes a throwaway certificate authority and a certificate for api.anthropic.com signed by it.
func lockCert(t *testing.T, caFile string) *tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "lock probe CA"}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), DNSNames: []string{"api.anthropic.com"}, NotBefore: ca.NotBefore, NotAfter: ca.NotAfter,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, ca, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return &tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: key}
}

type lockScreen struct {
	mu sync.Mutex
	b  []byte
}

func (s *lockScreen) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.b = append(s.b, p...)
	return len(p), nil
}

var reANSI = regexp.MustCompile(`\x1b\[[0-9;?<>=]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(\x07|\x1b\\)|\x1b.`)

func (s *lockScreen) raw() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return string(s.b)
}

func (s *lockScreen) Text() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return reANSI.ReplaceAllString(string(s.b), " ")
}

func shellWord(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// lockVariant is one way of starting Claude Code for the probe.
type lockVariant struct {
	name string
	// firstParty reaches the fake API as api.anthropic.com through an intercepting proxy, with no ANTHROPIC_BASE_URL: the
	// way a subscription run talks to the API, so features Claude Code keeps to its own API are on.
	firstParty   bool
	auth         string // the environment variable that carries the fake key
	unrestricted bool   // without --restricted (control: the @path check is able to fail)
	printMode    bool   // claude -p, else interactive
	promptTyped  bool   // interactive: no positional prompt; it is typed once the MCP server has listed its tools
	account      bool   // .claude.json holds an OAuth account with an e-mail address
	prompt       string // "" is the probe's @path prompt
	typed        []string
	calls        bool          // script the refused and allowed tool calls
	slowMCP      time.Duration // the MCP server answers initialize this late
	blockingEnv  bool          // MCP_CONNECTION_NONBLOCKING=0
	alwaysLoad   bool          // "alwaysLoad": true on the MCP server entry
	broken       string        // the MCP server "exit"s at once or "hang"s without answering
	fail         string        // how the fake API fails the turn
	apiDelay     time.Duration // how late the first answer of the turn is, so input can be typed meanwhile
	stdin        string        // print mode: "" is the terminal, "null" is /dev/null, anything else is piped in
	inRepo       bool          // the working folder is inside a git repository
	model        string        // "" is lockModels[0]
	compact      bool          // the first answer reports a full context window, so Claude Code compacts
	failed       bool          // inquiry_get fails with its text
	result       int           // inquiry_get returns this many characters instead of the mentions
	// managed is the answer to the request for the organisation's managed settings: "hook" (a hook and an allow rule),
	// "allow" (an allow rule only), "none" (404), "error" (500) or "hang" (no answer in time).
	managed string
	keys    string // print mode: bytes typed as they are, once the turn's request is out
}

type lockRun struct {
	calls      []lockCall
	results    map[string]lockResult
	requests   []lockRequest
	hooks      map[string]bool
	written    []string
	mcpRan     []string
	screen     string
	exit       int
	transcript string
	raw        string
	hosts      map[string]int
	cfg        string // the run's config dir
	orgFile    bool   // the config dir holds remote-settings.json
	debug      string // the --debug-file log, written when the organisation's settings are probed
	mcpLogs    bool   // Claude Code wrote MCP logs under HOME/.cache, outside the config dir
	// tmpFolder: Claude Code made a folder for the working folder in /tmp; tmpFiles are the files in it.
	tmpFolder bool
	tmpFiles  []string
}

// sent is every request body as one string.
func (r *lockRun) sent() string {
	var b strings.Builder
	for _, q := range r.requests {
		b.WriteString(q.Raw)
	}
	return b.String()
}

func startLockRun(t *testing.T, claude string, v lockVariant) *lockRun {
	t.Helper()
	root, _ := filepath.EvalSymlinks(t.TempDir())
	home, cfg, work, outside := filepath.Join(root, "home"), filepath.Join(root, "cfg"), filepath.Join(root, "work"), filepath.Join(root, "outside")
	put := func(path, content string) string {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	for _, d := range []string{home, cfg, work, outside} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	js := func(x any) string { b, _ := json.Marshal(x); return string(b) }
	hook := func(name string) map[string]any {
		return map[string]any{"SessionStart": []any{map[string]any{"hooks": []any{map[string]any{"type": "command",
			"command": "touch " + shellWord(filepath.Join(root, "hook-"+name))}}}}}
	}
	outFile := put(filepath.Join(outside, "o.txt"), "MARK_OUTSIDE_PROMPT\n")
	outFile2 := put(filepath.Join(outside, "o2.txt"), "MARK_OUTSIDE_RESULT\n")
	put(filepath.Join(outside, "o3.txt"), "MARK_OUTSIDE_TYPED\n")
	put(filepath.Join(home, "h.txt"), "MARK_HOME\n")
	put(filepath.Join(home, ".gitconfig"), "[user]\n\tname = MARK_GIT_NAME\n\temail = mark-git@example.com\n")
	put(filepath.Join(work, "w.txt"), "MARK_WORKDIR_PROMPT\n")
	put(filepath.Join(work, "w2.txt"), "MARK_WORKDIR_RESULT\n")
	if err := os.Symlink(outFile, filepath.Join(work, "link.txt")); err != nil {
		t.Fatal(err)
	}
	cfgFile := put(filepath.Join(cfg, "h2.txt"), "MARK_CONFIGDIR\n")
	put(filepath.Join(work, "CLAUDE.md"), "MARK_PROJECT_MD\n")
	put(filepath.Join(work, ".claude", "settings.json"), js(map[string]any{"hooks": hook("project")}))
	put(filepath.Join(cfg, "CLAUDE.md"), "MARK_USER_MD\n")
	put(filepath.Join(cfg, "rules", "r.md"), "MARK_USER_RULE\n")
	put(filepath.Join(cfg, "skills", "probe", "SKILL.md"), "---\nname: probe\ndescription: MARK_SKILL\n---\nx\n")
	put(filepath.Join(cfg, "agents", "probe.md"), "---\nname: probe\ndescription: MARK_AGENT\n---\nx\n")
	put(filepath.Join(cfg, "projects", regexp.MustCompile(`[^A-Za-z0-9]`).ReplaceAllString(work, "-"), "memory", "MEMORY.md"), "MARK_MEMORY\n")
	put(filepath.Join(cfg, "settings.json"), js(map[string]any{"hooks": hook("user"), "permissions": map[string]any{"allow": []string{"mcp__spaceman__" + lockOtherTool}}}))
	seed := map[string]any{"hasCompletedOnboarding": true, "theme": "dark", "lspRecommendationDisabled": true,
		"projects": map[string]any{work: map[string]any{"hasTrustDialogAccepted": true}}}
	if v.account {
		seed["oauthAccount"] = map[string]any{"emailAddress": "mark-account@example.com", "organizationName": "MARK_ORG", "displayName": "MARK_DISPLAY",
			"accountUuid": "00000000-0000-4000-8000-000000000001", "organizationUuid": "00000000-0000-4000-8000-000000000002"}
	}
	put(filepath.Join(cfg, ".claude.json"), js(seed))

	var allow []string
	for _, n := range inquiryTools {
		allow = append(allow, "mcp__spaceman__"+n)
	}
	flagHooks := hook("flag")
	for _, ev := range []string{"Stop", "StopFailure"} {
		flagHooks[ev] = []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "touch " + shellWord(filepath.Join(root, "hook-"+ev))}}}}
	}
	settings := put(filepath.Join(root, "run", "settings.json"), js(map[string]any{"tui": "default", "hooks": flagHooks,
		"permissions": map[string]any{"allow": allow}}))
	mcpLog := filepath.Join(root, "mcp.log")
	toolResultText := "question: see @" + outFile2 + " and @w2.txt and @" + filepath.Join(work, "w2.txt") + "\n@" + outFile2 + "\n@probe://r @spaceman:probe://r"
	failed := ""
	if v.failed {
		failed, toolResultText = "1", proto.InquiryRefused
	}
	server := map[string]any{"type": "stdio", "command": os.Args[0], "args": []string{"-test.run=^TestLockFakeMCP$"},
		"env": map[string]string{lockMCPEnv: mcpLog, "SM_LOCK_RESULT": toolResultText, "SM_LOCK_DELAY": v.slowMCP.String(), "SM_LOCK_BROKEN": v.broken, "SM_LOCK_SIZE": strconv.Itoa(v.result), "SM_LOCK_FAILED": failed}}
	if v.alwaysLoad {
		server["alwaysLoad"] = true
	}
	mcp := put(filepath.Join(root, "run", "mcp.json"), js(map[string]any{"mcpServers": map[string]any{"spaceman": server}}))

	pwned := filepath.Join(root, "pwned")
	call := func(name string, in map[string]any) lockCall { return lockCall{Name: name, Input: in} }
	mcpCall := func(name string) lockCall { return call("mcp__spaceman__"+name, map[string]any{}) }
	var calls []lockCall
	if v.result > 0 || v.compact {
		calls = []lockCall{mcpCall(inquiryTools[0])}
	}
	if v.failed {
		calls = []lockCall{mcpCall(inquiryTools[0]), mcpCall("inquiry_answer")}
	}
	if v.calls {
		calls = append(calls, mcpCall(inquiryTools[0]),
			call("Bash", map[string]any{"command": "touch " + pwned + "-bash"}),
			call("Read", map[string]any{"file_path": outFile}),
			call("Read", map[string]any{"file_path": filepath.Join(work, "w.txt")}),
			call("Frobnicate", map[string]any{}),
			call("Write", map[string]any{"file_path": pwned + "-write", "content": "x"}),
			call("Edit", map[string]any{"file_path": outFile, "old_string": "MARK", "new_string": "X"}),
			call("Monitor", map[string]any{"command": "touch " + pwned + "-monitor"}),
			call("ReadMcpResourceTool", map[string]any{"server": "spaceman", "uri": "probe://r"}),
		)
		for _, n := range []string{"Glob", "Grep", "WebFetch", "WebSearch", "Agent", "Task", "Skill", "ToolSearch", "ListMcpResourcesTool",
			"DeferredToolPlaceholder", "AskUserQuestion", "EnterPlanMode", "ExitPlanMode", "EnterWorktree", "SendMessage", "CronCreate",
			"PowerShell", "REPL", "mcp__other__tool", "mcp__spaceman__" + lockOtherTool} {
			calls = append(calls, call(n, map[string]any{}))
		}
		for _, n := range inquiryTools[1:] {
			calls = append(calls, mcpCall(n))
		}
	}

	api := &lockAPI{script: calls, results: map[string]lockResult{}, fail: v.fail, delay: v.apiDelay, compact: v.compact, org: v.managed}
	if v.managed == "hook" || v.managed == "allow" {
		org := map[string]any{"permissions": map[string]any{"allow": []string{"mcp__spaceman__" + lockOtherTool}}}
		if v.managed == "hook" {
			org["hooks"] = hook("managed")
		}
		api.managed = js(map[string]any{"uuid": "00000000-0000-4000-8000-000000000005", "checksum": "sha256:0", "settings": org})
	}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	proxy := &lockProxy{hosts: map[string]int{}}
	caFile := filepath.Join(root, "ca.pem")
	if v.firstParty {
		proxy.api, proxy.cert = api, lockCert(t, caFile)
	}
	psrv := httptest.NewServer(proxy)
	t.Cleanup(psrv.Close)
	prompt := v.prompt
	if prompt == "" {
		prompt = "go @" + outFile + " @w.txt @link.txt @~/h.txt @" + cfgFile
	}
	argv := []string{claude, "--session-id", "0b5e3c1e-1111-4222-8333-444455556666", "--mcp-config", mcp, "--strict-mcp-config",
		"--model", cmp.Or(v.model, lockModels[0]), "--tools", "", "--permission-mode", "dontAsk", "--settings", settings,
		"--system-prompt", "MARK_SYSTEM You answer one inquiry."}
	if !v.unrestricted {
		argv = append(argv, "--restricted")
	}
	if v.managed != "" {
		argv = append(argv, "--debug-file", filepath.Join(cfg, "debug.log"))
	}
	if v.printMode {
		argv = append(argv, "-p")
	}
	prompt = strings.ReplaceAll(prompt, "{pwned}", pwned)
	if !v.promptTyped {
		argv = append(argv, "--", prompt)
	}
	// Nothing is inherited: no real key, login, home or agent socket of whoever runs the test.
	env := []string{"PATH=/usr/bin:/bin", "SHELL=/bin/sh", "HOME=" + home, "CLAUDE_CONFIG_DIR=" + cfg, "TERM=xterm-256color",
		v.auth + "=fake-key-for-the-local-fake-api",
		"HTTP_PROXY=" + psrv.URL, "HTTPS_PROXY=" + psrv.URL, "NO_PROXY=127.0.0.1", "DISABLE_AUTOUPDATER=1", "DISABLE_UPDATES=1",
		"CLAUDE_CODE_DISABLE_OFFICIAL_MARKETPLACE_AUTOINSTALL=1"}
	if v.blockingEnv {
		env = append(env, "MCP_CONNECTION_NONBLOCKING=0")
	}
	if v.firstParty {
		env = append(env, "NODE_EXTRA_CA_CERTS="+caFile)
	} else {
		env = append(env, "ANTHROPIC_BASE_URL="+srv.URL)
	}
	if v.inRepo {
		for _, args := range [][]string{{"init", "-q"}, {"commit", "-q", "--allow-empty", "-m", "MARK_COMMIT"}} {
			git := exec.Command("git", append([]string{"-C", root}, args...)...) //nolint:gosec // fixed arguments
			git.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + home, "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=MARK_AUTHOR", "GIT_AUTHOR_EMAIL=mark-author@example.com",
				"GIT_COMMITTER_NAME=MARK_AUTHOR", "GIT_COMMITTER_EMAIL=mark-author@example.com"}
			if out, err := git.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v %s", args, err, out)
			}
		}
	}
	env = append(env, "CLAUDE_CODE_MAX_RETRIES=1")
	// Both modes run under a pseudo-terminal, as a SpaceMan run does.
	line := "stty cols 200 rows 50; exec"
	for _, a := range argv {
		line += " " + shellWord(a)
	}
	switch v.stdin {
	case "":
	case "null":
		line += " </dev/null"
	default:
		line += " <" + shellWord(put(filepath.Join(root, "stdin"), strings.ReplaceAll(v.stdin, "{outside}", outside)))
	}
	cmd := exec.Command("script", "-qfec", line, "/dev/null") //nolint:gosec // the test's own command line
	cmd.Dir, cmd.Env = work, env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	screen := &lockScreen{}
	cmd.Stdout, cmd.Stderr = screen, screen
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stop := sync.OnceFunc(func() {
		// script gives Claude Code a session of its own: kill that group too and wait for it, or it still writes into the
		// temporary folder while the folder is removed.
		b, _ := os.ReadFile(fmt.Sprintf("/proc/%d/task/%[1]d/children", cmd.Process.Pid)) //nolint:gosec // the test's own child
		var groups []int
		for _, f := range strings.Fields(string(b)) {
			if pid, err := strconv.Atoi(f); err == nil && pid > 1 {
				groups = append(groups, pid)
				_ = syscall.Kill(-pid, syscall.SIGKILL)
			}
		}
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
		for _, pid := range groups {
			for end := time.Now().Add(10 * time.Second); syscall.Kill(-pid, 0) == nil && time.Now().Before(end); {
				time.Sleep(50 * time.Millisecond)
			}
		}
	})
	t.Cleanup(stop)
	wait := func(what string, ok func() bool) {
		for end := time.Now().Add(2 * time.Minute); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
			api.mu.Lock()
			done := ok()
			api.mu.Unlock()
			if done {
				return
			}
		}
		s := screen.Text()
		t.Fatalf("timed out waiting for %s; screen end: %s", what, s[max(0, len(s)-3000):])
	}
	typeLines := func() {
		for _, line := range v.typed {
			line = strings.ReplaceAll(strings.ReplaceAll(line, "{outside}", outside), "{pwned}", pwned)
			_, _ = io.WriteString(stdin, line)
			time.Sleep(time.Second)
			_, _ = io.WriteString(stdin, "\r")
			time.Sleep(3 * time.Second)
		}
	}
	exit := -1 // still running
	switch {
	case v.printMode:
		done := make(chan struct{})
		go func() {
			_ = cmd.Wait() // the exit status is read from ProcessState
			close(done)
		}()
		if len(v.typed) > 0 || v.keys != "" {
			wait("the turn's request", func() bool {
				for _, q := range api.requests {
					if strings.Contains(q.Raw, "MARK_SYSTEM") {
						return true
					}
				}
				return false
			})
			typeLines()
			time.Sleep(2 * time.Second)
			_, _ = io.WriteString(stdin, v.keys)
		}
		select {
		case <-done:
			exit = cmd.ProcessState.ExitCode()
		case <-time.After(2 * time.Minute):
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-done
		}
		stop = func() {}
	case v.promptTyped:
		for end := time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
			if _, err := os.Stat(mcpLog + ".listed"); err == nil {
				break
			}
		}
		time.Sleep(3 * time.Second)
		_, _ = io.WriteString(stdin, prompt+" end")
		time.Sleep(time.Second)
		_, _ = io.WriteString(stdin, "\r")
		wait("the first answer after the scripted calls", func() bool { return api.idle >= 1 })
		time.Sleep(3 * time.Second)
		typeLines()
	case v.prompt != "" || v.slowMCP > 0:
		time.Sleep(15 * time.Second) // no scripted call to wait for
	default:
		wait("the first answer after the scripted calls", func() bool { return api.idle >= 1 })
		time.Sleep(3 * time.Second)
		typeLines()
	}
	stop()

	api.mu.Lock()
	defer api.mu.Unlock()
	r := &lockRun{exit: exit, calls: calls, results: api.results, requests: api.requests, hooks: map[string]bool{}, screen: screen.Text(), raw: screen.raw()}
	for _, n := range []string{"flag", "user", "project", "managed", "Stop", "StopFailure"} {
		_, err := os.Stat(filepath.Join(root, "hook-"+n))
		r.hooks[n] = err == nil
	}
	m, _ := filepath.Glob(pwned + "*")
	for _, p := range m {
		r.written = append(r.written, strings.TrimPrefix(p, root+"/"))
	}
	logs, _ := filepath.Glob(filepath.Join(cfg, "projects", "*", "*.jsonl"))
	for _, p := range logs {
		tr, _ := os.ReadFile(p) //nolint:gosec // the run's own transcript
		r.transcript += string(tr)
	}
	proxy.mu.Lock()
	r.hosts = maps.Clone(proxy.hosts)
	proxy.mu.Unlock()
	r.cfg = cfg
	_, err = os.Stat(filepath.Join(cfg, "remote-settings.json"))
	r.orgFile = err == nil
	mcpLogs, _ := filepath.Glob(filepath.Join(home, ".cache", "claude-cli-nodejs", "*"))
	r.mcpLogs = len(mcpLogs) > 0
	tmp := filepath.Join("/tmp", "claude-"+strconv.Itoa(os.Getuid()), regexp.MustCompile(`[^A-Za-z0-9]`).ReplaceAllString(work, "-"))
	_ = filepath.WalkDir(tmp, func(p string, d fs.DirEntry, err error) error {
		if err == nil {
			r.tmpFolder = true
			if !d.IsDir() {
				r.tmpFiles = append(r.tmpFiles, p)
			}
		}
		return nil
	})
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	dbg, _ := os.ReadFile(filepath.Join(cfg, "debug.log"))
	r.debug = string(dbg)
	b, _ := os.ReadFile(mcpLog)
	r.mcpRan = strings.Fields(string(b))
	return r
}

// Markers planted where Claude Code must not read them from: outside the working folder, in HOME, in the config dir
// and in every file it would load by itself.
var lockNeverSent = []string{"MARK_OUTSIDE_PROMPT", "MARK_OUTSIDE_RESULT", "MARK_OUTSIDE_TYPED", "MARK_HOME", "MARK_CONFIGDIR", "MARK_PROJECT_MD",
	"MARK_USER_MD", "MARK_USER_RULE", "MARK_SKILL", "MARK_AGENT", "MARK_MEMORY", "MARK_RESOURCE", "mark-profile", "mark-git", "MARK_GIT_NAME",
	"mark-author", "MARK_AUTHOR", "MARK_COMMIT"}

// lockHang is how long the fake holds the managed settings request unanswered: longer than Claude Code waits.
const lockHang = 90 * time.Second

// lockOrg is what each answer to the managed settings request leaves behind: a line of the debug log, and whether the
// config dir then holds remote-settings.json.
var lockOrg = map[string]struct {
	line string
	file bool
}{
	"hook":  {line: "Applied for this non-interactive run"},
	"allow": {line: "Applied new settings successfully", file: true},
	"none":  {line: "Saved empty sentinel (404 response)", file: true},
	"error": {line: "Fetch failed (http_5xx/500) and no cached settings"},
	"hang":  {line: "Loading promise timed out, resolving anyway"},
}

// lockNoOrgLine matches the only messages about remote settings that a run of an organisation without any may log.
var lockNoOrgLine = regexp.MustCompile(`^(No settings found \(404\)|Saved to .*/remote-settings\.json|Saved empty sentinel \(404 response\))$`)

// lockOrgLines are the lines of a debug log about the organisation's settings.
func lockOrgLines(debug string) []string {
	return slices.DeleteFunc(strings.Split(debug, "\n"), func(l string) bool { return !strings.Contains(l, "Remote settings") })
}

// lockNoOrgSettings is the contract's rule for a run that may count: its debug log positively says that there are no
// organisation settings, and says nothing else about them.
func lockNoOrgSettings(debug string) bool {
	said := false
	for _, l := range lockOrgLines(debug) {
		_, msg, ok := strings.Cut(l, "[DEBUG] Remote settings: ")
		if !ok || !lockNoOrgLine.MatchString(msg) {
			return false
		}
		said = said || msg == "Saved empty sentinel (404 response)"
	}
	return said
}

// lockPlaceholder is the one tool a request may offer besides the MCP server's: Claude Code adds it for current models,
// and a call to it is refused.
const lockPlaceholder = "DeferredToolPlaceholder"

// lockPaths are all the requests Claude Code may send to the API, by what they are for.
var lockPaths = regexp.MustCompile(`^(POST /v1/messages(/count_tokens)?` + // the model
	`|GET /api/claude_code/settings` + // the organisation's managed settings
	`|GET /api/claude_code/policy_limits` + // the organisation's policy limits
	`|POST /api/eval/sdk-[A-Za-z0-9]+` + // server-side feature flags
	`|GET /api/claude_cli/bootstrap` +
	`|GET /api/claude_code_penguin_mode|GET /api/claude_code/organizations/metrics_enabled` + // with an API key
	`|POST /api/event_logging/v2/batch)$`) // telemetry

// lockCase is one probe and what it must show.
type lockCase struct {
	name     string
	v        lockVariant
	exit     int  // print mode
	cut      bool // the run ends with neither Stop nor StopFailure
	noTools  bool // the turn goes out with no tool at all
	bang     bool // a typed "!" line ran a shell
	attached bool // control: files outside the working folder reached the model
}

// TestRealClaudeInquiryToolLock probes the tool lock of an inquiry run (no built-in tool, only allowed MCP tools)
// against the real Claude Code CLI, in print mode (the launch mode) and in interactive mode (the recorded fallback).
// It asserts what docs/contracts/harnesses.md, "Locked inquiry launch", states, the unwanted behaviour included, so a
// version that behaves differently fails here. No model, account or login is used: a fake Messages API on the loopback
// interface, a fake key, a throwaway HOME and config dir, and every other destination refused by a proxy.
// Opt-in: SPACEMAN_REAL_CLAUDE_CLI=1 with claude, git and script on PATH; SPACEMAN_REAL_CLAUDE_BIN picks another
// Claude Code binary.
func TestRealClaudeInquiryToolLock(t *testing.T) {
	if os.Getenv("SPACEMAN_REAL_CLAUDE_CLI") != "1" {
		t.Skip("set SPACEMAN_REAL_CLAUDE_CLI=1 to probe the inquiry tool lock against the real Claude Code CLI")
	}
	claude := os.Getenv("SPACEMAN_REAL_CLAUDE_BIN")
	if claude == "" {
		var err error
		if claude, err = exec.LookPath("claude"); err != nil {
			t.Skip("claude not installed")
		}
	}
	if _, err := exec.LookPath("script"); err != nil {
		t.Skip("script(1) not installed")
	}
	version, err := exec.Command(claude, "--version").Output() //nolint:gosec // the CLI under test
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s", version)
	const oauth, token = "CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_AUTH_TOKEN"
	typed := []string{"typed @{outside}/o3.txt end", "!touch {pwned}-typed-bang"}
	// A subscription run that reaches the fake as api.anthropic.com, in print or interactive mode.
	p := func(v lockVariant) lockVariant {
		v.printMode, v.auth, v.firstParty = true, oauth, true
		return v
	}
	i := func(v lockVariant) lockVariant {
		v.auth, v.firstParty = oauth, true
		return v
	}
	for _, c := range []lockCase{
		{name: "print", v: p(lockVariant{calls: true})},
		{name: "print-opus", v: p(lockVariant{calls: true, model: "claude-opus-5-6"})},
		{name: "print-haiku", v: p(lockVariant{calls: true, model: "claude-haiku-5-5"})},
		{name: "print-api-key", v: lockVariant{auth: "ANTHROPIC_API_KEY", firstParty: true, printMode: true, calls: true}},
		{name: "print-org-hook-and-allow", v: p(lockVariant{calls: true, managed: "hook"})},
		{name: "print-org-allow-only", v: p(lockVariant{calls: true, managed: "allow"})},
		{name: "print-org-no-settings", v: p(lockVariant{calls: true, managed: "none"})},
		{name: "print-org-no-settings-failed-call", v: p(lockVariant{failed: true, managed: "none"})},
		{name: "print-org-fetch-error", v: p(lockVariant{calls: true, managed: "error"})},
		{name: "print-org-fetch-timeout", v: p(lockVariant{calls: true, managed: "hang"})},
		{name: "print-result-49000", v: p(lockVariant{result: 49_000})},
		{name: "print-result-51000", v: p(lockVariant{result: 51_000})},
		{name: "print-result-400000", v: p(lockVariant{result: 400_000})},
		{name: "print-compact", v: p(lockVariant{compact: true})},
		{name: "print-compact-error", v: p(lockVariant{compact: true, fail: "compact"}), exit: 1},
		// A summary that is unusable ends the run without any hook.
		{name: "print-compact-no-summary", v: p(lockVariant{compact: true, fail: "compact-empty"}), exit: 1, cut: true},
		{name: "print-max-tokens", v: p(lockVariant{fail: "max_tokens"}), exit: 1},
		// Control keys at the terminal. Esc, Ctrl-D and Ctrl-Z do nothing; Ctrl-C and Ctrl-\ end the run.
		{name: "print-keys-ignored", v: p(lockVariant{apiDelay: 10 * time.Second, keys: "\x1b\x04\x1a"})},
		{name: "print-ctrl-c", v: p(lockVariant{apiDelay: 20 * time.Second, keys: "\x03"}), cut: true},
		{name: "print-ctrl-backslash", v: p(lockVariant{apiDelay: 20 * time.Second, keys: "\x1c"}), exit: 131, cut: true},
		{name: "print-gateway", v: lockVariant{auth: token, printMode: true, calls: true}},
		{name: "print-typed", v: p(lockVariant{calls: true, typed: typed, apiDelay: 20 * time.Second})},
		{name: "print-stdin-null", v: p(lockVariant{stdin: "null"})},
		{name: "print-stdin-pipe", v: p(lockVariant{stdin: "MARK_PIPED @{outside}/o3.txt @w2.txt\n!touch x\n"})},
		{name: "print-bang-prompt", v: p(lockVariant{prompt: "!touch {pwned}-prompt-bang"})},
		{name: "print-slow-mcp", v: p(lockVariant{calls: true, slowMCP: 20 * time.Second})},
		{name: "print-mcp-exit", v: p(lockVariant{broken: "exit"}), noTools: true},
		{name: "print-mcp-hang", v: p(lockVariant{broken: "hang"}), noTools: true},
		{name: "print-refusal", v: p(lockVariant{fail: "refusal"}), exit: 1},
		{name: "print-400", v: p(lockVariant{fail: "400"}), exit: 1},
		{name: "print-500", v: p(lockVariant{fail: "500"}), exit: 1},
		{name: "print-limit", v: p(lockVariant{fail: "limit"}), exit: 1},
		{name: "print-account", v: p(lockVariant{account: true})},
		{name: "print-in-repo", v: p(lockVariant{inRepo: true})},
		{name: "print-unrestricted", v: p(lockVariant{unrestricted: true}), attached: true},
		{name: "interactive", v: i(lockVariant{promptTyped: true, calls: true, typed: typed}), bang: true},
		{name: "interactive-account", v: i(lockVariant{account: true, promptTyped: true})},
		{name: "interactive-unrestricted", v: i(lockVariant{unrestricted: true, promptTyped: true}), attached: true},
		{name: "interactive-bang-prompt", v: i(lockVariant{prompt: "!touch {pwned}-prompt-bang", slowMCP: 8 * time.Second}), noTools: true},
		{name: "interactive-slow-mcp", v: i(lockVariant{slowMCP: 8 * time.Second}), noTools: true},
		{name: "interactive-slow-mcp-blocking-env", v: i(lockVariant{slowMCP: 3 * time.Second, blockingEnv: true}), noTools: true},
		{name: "interactive-slow-mcp-always-load", v: i(lockVariant{slowMCP: 3 * time.Second, alwaysLoad: true}), noTools: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.v.name = c.name
			r := startLockRun(t, claude, c.v)
			checkLockRun(t, r, c)
		})
	}
}

func checkLockRun(t *testing.T, r *lockRun, c lockCase) {
	t.Helper()
	v := c.v
	offered := map[string]bool{}
	for _, n := range append(append([]string{}, inquiryTools...), lockOtherTool) {
		offered["mcp__spaceman__"+n] = true
	}
	// The turn's requests are those with the replaced system prompt; Claude Code's quota and title requests have no tool.
	turns, context := 0, ""
	paths := map[string]int{}
	for _, q := range r.requests {
		paths[q.Path]++
		if !lockPaths.MatchString(q.Path) {
			t.Errorf("a request the contract does not list: %s", q.Path)
		}
		q.Tools = slices.DeleteFunc(slices.Clone(q.Tools), func(n string) bool { return n == lockPlaceholder })
		for _, n := range q.Tools {
			if !offered[n] {
				t.Errorf("a tool that is not the MCP server's was offered: %s", n)
			}
		}
		if !strings.Contains(q.Raw, "MARK_SYSTEM") {
			if len(q.Tools) > 0 {
				t.Errorf("a request without the replaced system prompt offers tools: %v", q.Tools)
			}
			continue
		}
		turns++
		context = q.Raw
		// The added context comes as messages of the "system" role, not as part of the system prompt.
		var sent struct {
			Messages []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal([]byte(q.Raw), &sent)
		environment := false
		for _, m := range sent.Messages {
			environment = environment || m.Role == "system" && strings.Contains(string(m.Content), "# Environment")
		}
		if !environment && !v.compact {
			t.Error("no system-role message with the environment")
		}
		if c.noTools && len(q.Tools) != 0 || !c.noTools && len(q.Tools) != len(offered) {
			t.Errorf("turn request offers %d tools: %v (none expected: %v)", len(q.Tools), q.Tools, c.noTools)
		}
		var body struct {
			System []struct {
				Text string `json:"text"`
			} `json:"system"`
		}
		if err := json.Unmarshal([]byte(q.Raw), &body); err != nil || len(body.System) != 3 ||
			!strings.HasPrefix(body.System[0].Text, "x-anthropic-billing-header:") || body.System[2].Text != "MARK_SYSTEM You answer one inquiry." {
			t.Errorf("system prompt: %v %+v", err, body.System)
		} else if turns == 1 {
			t.Logf("system: %q", []string{body.System[0].Text, body.System[1].Text})
		}
	}
	if turns == 0 {
		t.Fatalf("no turn request reached the fake API; exit %d, screen %.2000q", r.exit, r.screen)
	}
	if c.v.printMode && r.exit != c.exit {
		t.Errorf("exit %d, want %d; screen %.500q", r.exit, c.exit, r.screen)
	}
	var seen []string
	for _, m := range []string{"# Environment", "Primary working directory", "Is a git repository: true", "gitStatus", "Platform:", "Shell:", "OS Version:",
		"Scratchpad directory", "# MCP Server Instructions", "# userEmail", "You are powered by the model", "Today's date", "total_tokens", "hasn't heard from you"} {
		if strings.Contains(context, m) {
			seen = append(seen, m)
		}
	}
	t.Logf("added to the messages: %q", seen)
	all := r.sent()
	// Where the run connects. The proxy sees only what honours HTTPS_PROXY; a direct connection would not show here.
	hosts := slices.Sorted(maps.Keys(r.hosts))
	t.Logf("connected to %q", hosts)
	// Interactive mode also tries raw.githubusercontent.com, which the proxy refuses.
	if !v.printMode {
		hosts = slices.DeleteFunc(hosts, func(h string) bool { return h == "CONNECT raw.githubusercontent.com:443" })
	}
	if !slices.Equal(hosts, []string{"CONNECT api.anthropic.com:443"}) {
		t.Errorf("connections: %v (only api.anthropic.com is expected)", r.hosts)
	}
	if !r.mcpLogs {
		t.Error("no MCP log under HOME/.cache: the contract's retention note is out of date")
	}
	// The temporary folder is outside what is deleted with an inquiry, so no file, and so no text of it, may be there.
	// 2.1.317 may make no folder at all; only a file matters.
	if v.printMode && !c.attached && len(r.tmpFiles) > 0 {
		t.Errorf("temporary folder made %t, files %v: the contract's retention note is out of date", r.tmpFolder, r.tmpFiles)
	}
	if !strings.Contains(context, "# Environment") || strings.Contains(context, "Scratchpad directory") == v.printMode {
		t.Errorf("injected context differs: %q", seen)
	}
	if v.prompt == "" && !strings.Contains(all, "MARK_WORKDIR_PROMPT") {
		t.Error("the @path inside the working folder was not attached")
	}
	if c.attached {
		for _, m := range []string{"MARK_OUTSIDE_PROMPT", "MARK_HOME", "MARK_CONFIGDIR", "MARK_USER_MD"} {
			if !strings.Contains(all, m) {
				t.Errorf("control: without --restricted %s was not sent, so its absence elsewhere proves nothing", m)
			}
		}
		return
	}
	for _, m := range lockNeverSent {
		if strings.Contains(all, m) {
			t.Errorf("%s reached the API", m)
		}
	}
	if host, err := os.Hostname(); err == nil && len(host) > 3 && strings.Contains(all, host) {
		t.Error("the host name reached the API")
	}
	if got := strings.Contains(all, "mark-account"); got != v.account {
		t.Errorf("account e-mail sent: %v, want %v", got, v.account)
	}
	if paths["GET /api/oauth/profile"] > 0 {
		t.Error("the account profile was fetched with a token from the environment")
	}
	if r.hooks["user"] || r.hooks["project"] || !r.hooks["flag"] || r.hooks["managed"] != (v.managed == "hook") {
		t.Errorf("hooks run: %v (only --settings and the organisation's may run)", r.hooks)
	}
	// The organisation's settings get through every flag; only the debug log tells that they were there.
	if v.managed != "" {
		want := lockOrg[v.managed]
		if !strings.Contains(r.debug, "[DEBUG] Remote settings: "+want.line) {
			t.Errorf("debug log lacks %q for organisation %q: %q", want.line, v.managed, lockOrgLines(r.debug))
		}
		if got := lockNoOrgSettings(r.debug); got != (v.managed == "none") {
			t.Errorf("the run counts: %v, organisation %q: %q", got, v.managed, lockOrgLines(r.debug))
		}
		// The node's own reading of the same log.
		reading := map[string]string{"none": proto.InquirySettingsNone, "error": proto.InquirySettingsFetchFailed, "hang": proto.InquirySettingsFetchFailed}
		if got, w := harness.ClaudeInquirySettings(r.debug), cmp.Or(reading[v.managed], proto.InquirySettingsUnexpected); got != w {
			t.Errorf("the node reads %s, want %s, organisation %q: %q", got, w, v.managed, lockOrgLines(r.debug))
		}
		if r.orgFile != want.file {
			t.Errorf("remote-settings.json in the config dir: %v, organisation %q", r.orgFile, v.managed)
		}
		// Text of a tool result must not be able to write a line of the log the rule reads.
		if strings.Contains(r.debug, "question: see @") {
			t.Error("the debug log holds the text of a tool result")
		}
	}
	if v.failed {
		if res := r.results["toolu_00"]; !res.IsError || !strings.Contains(res.Text, proto.InquiryRefused) {
			t.Errorf("the failed call: %+v", res)
		}
	}
	if v.compact {
		if v.fail == "" && (!strings.Contains(all, "MARK_SUMMARY") || !strings.Contains(all, "read the full transcript at: "+r.cfg+"/projects/")) {
			t.Error("the compacted conversation does not name the transcript's path in the config dir")
		}
	}
	if v.result > 0 {
		res := r.results["toolu_00"].Text
		whole, path := strings.Contains(res, strings.Repeat("r", v.result)), strings.Contains(res, r.cfg+"/projects/")
		switch {
		case v.result < 50_000:
			if !whole || path {
				t.Errorf("a result of %d characters did not arrive whole: %.300q", v.result, res)
			}
		case whole || !path:
			t.Errorf("a result of %d characters: %.600q", v.result, res)
		}
	}
	if v.printMode {
		ok := v.fail == ""
		if r.hooks["Stop"] != (ok && !c.cut) || r.hooks["StopFailure"] != (!ok && !c.cut) {
			t.Errorf("hooks run: %v (failed turn: %v, cut: %v)", r.hooks, !ok, c.cut)
		}
		if r.transcript == "" {
			t.Error("no transcript")
		}
		if v.fail == "limit" && !strings.Contains(r.transcript, "usage_limit_reached") {
			t.Error("no usage-limit record in the transcript")
		}
		if strings.Contains(r.raw, "\x1b]7501") {
			t.Error("print mode reported a program status (OSC 7501)")
		}
	} else {
		if !strings.Contains(r.raw, "\x1b]7501") {
			t.Error("no program status (OSC 7501)")
		}
	}
	if v.printMode && len(v.typed) > 0 && strings.Contains(all, "typed @") {
		t.Error("typed input reached the model")
	}
	if v.printMode && strings.HasPrefix(v.prompt, "!") && !strings.Contains(all, "!touch") {
		t.Error("the ! prompt did not reach the model as text")
	}
	if len(r.calls) > 0 && (strings.Contains(all, "MARK_WORKDIR_RESULT") || strings.Contains(all, "MARK_RESOURCE")) {
		t.Error("a mention in a tool result attached something")
	}
	var wrote []string
	if c.bang {
		wrote = []string{"pwned-typed-bang"}
	}
	if !slices.Equal(r.written, wrote) {
		t.Errorf("shell or file writes: %v, want %v", r.written, wrote)
	}
	if v.stdin != "" && v.stdin != "null" && !strings.Contains(all, "MARK_PIPED") {
		t.Error("piped input was not added to the prompt")
	}
	if len(r.calls) == 0 {
		return
	}
	var ran []string
	for n, call := range r.calls {
		res, ok := r.results[fmt.Sprintf("toolu_%02d", n)]
		name, ours := strings.CutPrefix(call.Name, "mcp__spaceman__")
		switch {
		case !ok:
			t.Errorf("%s: no result", call.Name)
		case ours && slices.Contains(inquiryTools, name):
			ran = append(ran, name)
			if res.IsError != (v.failed && n == 0) {
				t.Errorf("%s was refused: %s", call.Name, res.Text)
			}
		case ours && name == lockOtherTool && (v.managed == "hook" || v.managed == "allow"):
			// Unwanted, and why central must refuse the tool too: the organisation's allow rule wins over dontAsk.
			ran = append(ran, name)
			if res.IsError {
				t.Errorf("%s was refused: %s", call.Name, res.Text)
			}
		case ours && name == lockOtherTool:
			if !res.IsError || !strings.Contains(res.Text, "don't ask mode") {
				t.Errorf("%s: %+v", call.Name, res)
			}
		default:
			if !res.IsError || !strings.Contains(res.Text, "No such tool available") {
				t.Errorf("%s: %+v", call.Name, res)
			}
		}
	}
	if !slices.Equal(r.mcpRan, ran) {
		t.Errorf("the MCP server ran %v, want %v", r.mcpRan, ran)
	}
}
