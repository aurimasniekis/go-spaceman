package agent

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/buildinfo"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// The MCP bridge (ADR-0012): each harness runs `spaceman-agent mcp-bridge` as its only SpaceMan MCP server (stdio).
// The bridge forwards tool calls over the node agent's local unix socket, authenticated with the run token the
// launcher shim placed in its environment. M1 serves identity tools locally; the central MCP gateway (M3-03) adds
// the orchestration, inbox, human-action and upstream tools over the same bridge.

// bridgeRequest is one call on the agent socket.
type bridgeRequest struct {
	Run   string          `json:"run"`
	Token string          `json:"token"`
	Tool  string          `json:"tool"`
	Args  json.RawMessage `json:"args,omitempty"`
}

type bridgeResponse struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
	Code   string          `json:"code,omitempty"`
}

// WhoAmI is the identity of the calling run.
type WhoAmI struct {
	RunID      string `json:"run_id"`
	SpaceID    string `json:"space_id"`
	Kind       string `json:"kind"`
	Role       string `json:"role"`
	Harness    string `json:"harness"`
	InstanceID string `json:"instance_id"`
	State      string `json:"state"`
	Generation int64  `json:"lease_generation"`
}

// rememberRunToken journals the hash of a run's token (never the token), so the bridge socket can authenticate the run's
// tool calls, also after an agent restart that the run survived (ADR-0127).
func (a *Agent) rememberRunToken(ctx context.Context, runID, token string) error {
	if token == "" {
		return nil
	}
	h := sha256.Sum256([]byte(token))
	return a.j.setRunToken(ctx, runID, h[:])
}

// tokenMatches reports whether token is the run's. A run without a journaled hash (it has none, or it ended) matches nothing.
func (r runRow) tokenMatches(token string) bool {
	got := sha256.Sum256([]byte(token))
	return subtle.ConstantTimeCompare(r.TokenHash, got[:]) == 1
}

// ServeBridge listens on the agent's bridge socket until ctx ends.
func (a *Agent) ServeBridge(ctx context.Context) error {
	if a.o.BridgeSocket == "" {
		return nil
	}
	_ = os.Remove(a.o.BridgeSocket)
	ln, err := (&net.ListenConfig{}).Listen(ctx, "unix", a.o.BridgeSocket)
	if err != nil {
		return err
	}
	_ = os.Chmod(a.o.BridgeSocket, 0o600)
	a.mu.Lock()
	a.bridgeSince = a.now()
	a.mu.Unlock()
	go func() { <-ctx.Done(); _ = ln.Close() }()
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil //nolint:nilerr // shutdown closes the listener
			}
			return err
		}
		go a.serveBridgeConn(ctx, c)
	}
}

// bridgeLineMax bounds one bridge request line; a longer one closes the connection, so a local writer cannot make the
// agent buffer an unbounded line.
const bridgeLineMax = 1 << 20

var errBridgeLineTooLong = errors.New("bridge line too long")

// readBridgeLine reads up to the next newline, giving up once the line passes bridgeLineMax bytes.
func readBridgeLine(br *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		chunk, err := br.ReadSlice('\n')
		line = append(line, chunk...)
		if len(line) > bridgeLineMax {
			return nil, errBridgeLineTooLong
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return line, err
		}
	}
}

func (a *Agent) serveBridgeConn(ctx context.Context, c net.Conn) {
	defer c.Close()
	br := bufio.NewReaderSize(c, 64<<10)
	enc := json.NewEncoder(c)
	for {
		_ = c.SetReadDeadline(time.Now().Add(10 * time.Minute))
		line, err := readBridgeLine(br)
		if errors.Is(err, errBridgeLineTooLong) {
			_ = enc.Encode(bridgeResponse{Error: "request too large"})
			return
		}
		if err != nil {
			return // closed or timed out: the connection is dropped
		}
		var req bridgeRequest
		if json.Unmarshal(line, &req) != nil {
			_ = enc.Encode(bridgeResponse{Error: "bad request"})
			continue
		}
		_ = enc.Encode(a.bridgeCall(ctx, req))
	}
}

// inquiryMayCall reports whether the node passes on a call of an inquiry run: its six tools and its catalog, which central
// checks again, and SpaceMan's own hooks, which are not the model's. Not the tools the node serves itself (ADR-0130).
func inquiryMayCall(tool string) bool {
	return proto.InquiryToolAllowed(tool) || tool == proto.ToolCatalog || tool == ToolHookStopFailure || tool == ToolStatusLine
}

func (a *Agent) bridgeCall(ctx context.Context, req bridgeRequest) bridgeResponse {
	r, err := a.j.getRun(ctx, req.Run)
	// A stopping agent's journal reads fail with its context: say so, not that the run is unauthenticated.
	if ctx.Err() != nil {
		return restartingResponse
	}
	// An unknown run is an ordinary refusal; any other read error is the journal's and would otherwise be invisible.
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		a.log.Warn("journal run for a bridge call", slog.String(obs.FieldRunID, req.Run), obs.Err(err))
	}
	if err != nil || !r.tokenMatches(req.Token) {
		return bridgeResponse{Error: "unauthenticated run"}
	}
	if ended(r.State) {
		return bridgeResponse{Error: "run is not active"}
	}
	if r.Kind == proto.KindInquiry && !inquiryMayCall(req.Tool) {
		return bridgeResponse{Error: "inquiry runs may not use this tool", Code: string(apperr.CodeForbidden)}
	}
	if callsCentral(req.Tool) && a.starting() {
		return restartingResponse
	}
	switch req.Tool {
	case proto.ToolCatalog, ToolHookTurn, ToolHookStopFailure, ToolStatusLine: // not the model's: the bridge and Claude Code send them
	default:
		a.turnActivity(ctx, r)
	}
	switch req.Tool {
	default:
		return a.forwardTool(ctx, req)
	case ToolHookTurn:
		return a.turnIntake(ctx, r, req)
	case ToolHookStopFailure:
		return a.stopFailureIntake(ctx, req)
	case ToolStatusLine:
		return a.statusLineIntake(ctx, req)
	case proto.ToolAttachmentSave:
		return a.saveAttachment(ctx, r, req)
	case proto.ToolAttachmentUpload:
		return a.uploadAttachment(ctx, r, req)
	case proto.ToolRepoList, proto.ToolRepoRead, proto.ToolRepoSearch:
		if r.Kind != proto.KindInquiry {
			return a.forwardTool(ctx, req) // central refuses it
		}
		return a.inquiryRead(ctx, req)
	case "whoami":
		b, _ := json.Marshal(WhoAmI{RunID: r.RunID, SpaceID: r.SpaceID, Kind: r.Kind, Role: r.Role, Harness: r.Harness, InstanceID: r.InstanceID,
			State: r.State, Generation: r.Generation})
		return bridgeResponse{OK: true, Result: b}
	case "ping":
		b, _ := json.Marshal(map[string]any{"pong": true, "central_connected": a.CentralConnected(), "agent_version": buildinfo.Get().Version})
		return bridgeResponse{OK: true, Result: b}
	}
}

// bridgeTimeout bounds a forwarded call end to end (central's own deadline is shorter).
const bridgeTimeout = 30 * time.Second

// saveTimeout bounds a whole ToolAttachmentSave (many forwarded ranged reads, each bounded by bridgeTimeout): the
// node gives up after it, and the bridge waits a little longer for the node's answer.
const saveTimeout = 10 * time.Minute

// forwardTool sends a tool call to central over the node connection and waits for its result (ADR-0012). Central
// authenticates the run token itself.
func (a *Agent) forwardTool(ctx context.Context, req bridgeRequest) bridgeResponse {
	a.mu.Lock()
	connected, minor := a.connected, a.minor
	a.mu.Unlock()
	if !connected {
		return bridgeResponse{Error: "SpaceMan central is not reachable from this node right now; retry later", Code: "unavailable"}
	}
	if minor < proto.MinorTools {
		return bridgeResponse{Error: "SpaceMan central does not support agent tools yet (upgrade central)", Code: "unavailable"}
	}
	id := ids.New(ids.Message)
	ch := make(chan proto.ToolResult, 1)
	a.mu.Lock()
	if a.toolCalls == nil {
		a.toolCalls = map[string]chan proto.ToolResult{}
	}
	a.toolCalls[id] = ch
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		delete(a.toolCalls, id)
		a.mu.Unlock()
	}()
	if err := a.send(ctx, proto.TypeToolCall, proto.ToolCall{CallID: id, RunID: req.Run, RunToken: req.Token, Tool: req.Tool, Args: req.Args}); err != nil {
		return bridgeResponse{Error: "could not reach SpaceMan central; retry later", Code: "unavailable"}
	}
	t := time.NewTimer(bridgeTimeout)
	defer t.Stop()
	select {
	case res := <-ch:
		if !res.OK {
			return bridgeResponse{Error: res.Error, Code: res.Code}
		}
		return bridgeResponse{OK: true, Result: res.Result}
	case <-t.C:
		return bridgeResponse{Error: "SpaceMan did not answer in time; " + callMayHaveRun, Code: "unavailable"}
	case <-ctx.Done():
		return bridgeResponse{Error: "the node agent is shutting down; " + callMayHaveRun, Code: "unavailable"}
	}
}

func (a *Agent) toolResult(res proto.ToolResult) {
	a.mu.Lock()
	ch := a.toolCalls[res.CallID]
	a.mu.Unlock()
	if ch != nil {
		select {
		case ch <- res:
		default:
		}
	}
}

// MCPBridge runs the stdio MCP server for one harness process. Besides the local identity tools it serves the run's
// catalog from central: exactly the tools the run's kind may use (ADR-0012). If central cannot be reached at start,
// only the local tools are served and spaceman_ping says why.
func MCPBridge(ctx context.Context, in io.Reader, out io.Writer, run, socket string) error {
	return mcpBridge(ctx, in, out, run, socket, false)
}

// MCPInquiryBridge is MCPBridge for an inquiry run (ADR-0130): it serves the tools of proto.InquiryTools that central has in
// the run's catalog, and none of the node's own.
func MCPInquiryBridge(ctx context.Context, in io.Reader, out io.Writer, run, socket string) error {
	return mcpBridge(ctx, in, out, run, socket, true)
}

func mcpBridge(ctx context.Context, in io.Reader, out io.Writer, run, socket string, inquiry bool) error {
	token := os.Getenv("SPACEMAN_RUN_TOKEN")
	callWithin := func(ctx context.Context, wait time.Duration, tool string, args json.RawMessage) (json.RawMessage, error) {
		res, err := callAgent(ctx, socket, bridgeRequest{Run: run, Token: token, Tool: tool, Args: args}, wait)
		if err != nil {
			return nil, err
		}
		if !res.OK {
			return nil, errors.New(res.Error)
		}
		return res.Result, nil
	}
	call := func(ctx context.Context, tool string, args json.RawMessage) (json.RawMessage, error) {
		return callWithin(ctx, bridgeRestartWait, tool, args)
	}
	s := mcp.NewServer(&mcp.Implementation{Name: "spaceman", Version: buildinfo.Get().Version}, nil)
	if !inquiry {
		addNodeTools(s, call)
	} else {
		// The SDK's own refusals, as of a tool that isn't there, repeat what was asked for.
		s.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
			return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
				res, err := next(ctx, method, req)
				if err != nil && method == "tools/call" {
					err = errors.New(proto.InquiryRefused)
				}
				return res, err
			}
		})
	}
	// The catalog is read before the harness's MCP handshake is answered, which it does not wait long for, so this call
	// does not wait for a restarting agent beyond fetchCatalog's own brief retries.
	catalog := fetchCatalog(ctx, func(ctx context.Context, tool string, args json.RawMessage) (json.RawMessage, error) {
		return callWithin(ctx, 0, tool, args)
	}, inquiry)
	if !inquiry && slices.ContainsFunc(catalog, func(t proto.AgentTool) bool { return t.Name == proto.ToolAttachmentGet }) {
		addAttachmentSave(s, call)
	}
	for _, t := range catalog {
		name, upstream := t.Name, t.Upstream
		s.AddTool(&mcp.Tool{Name: name, Description: t.Description, InputSchema: t.InputSchema, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: t.ReadOnly}},
			func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				var args json.RawMessage
				if req.Params != nil {
					args = req.Params.Arguments
				}
				raw, err := call(ctx, name, args)
				if err != nil {
					// Tool errors go to the model as results it can read and act on, not as protocol failures.
					msg := err.Error()
					if inquiry { // whatever central, the node or this process says
						msg = proto.InquiryRefusal(msg)
					}
					return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: msg}}}, nil //nolint:nilerr // reported in the result
				}
				if upstream {
					// An external server's result, relayed by central's gateway: passed through as the upstream sent it.
					var res mcp.CallToolResult
					if err := json.Unmarshal(raw, &res); err != nil {
						return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "the upstream result could not be read"}}}, nil //nolint:nilerr // reported in the result
					}
					return &res, nil
				}
				if text := ""; inquiry && json.Unmarshal(raw, &text) == nil {
					return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil
				}
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(raw)}}, StructuredContent: raw}, nil
			})
	}
	return s.Run(ctx, &mcp.IOTransport{Reader: io.NopCloser(in), Writer: nopWriteCloser{out}})
}

// addNodeTools serves the local identity tools.
func addNodeTools(s *mcp.Server, call func(context.Context, string, json.RawMessage) (json.RawMessage, error)) {
	mcp.AddTool(s, &mcp.Tool{Name: "spaceman_whoami", Description: "Your SpaceMan identity: run, space, role, agent kind and harness."},
		func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, WhoAmI, error) {
			raw, err := call(ctx, "whoami", nil)
			if err != nil {
				return nil, WhoAmI{}, err
			}
			var w WhoAmI
			err = json.Unmarshal(raw, &w)
			return nil, w, err
		})
	mcp.AddTool(s, &mcp.Tool{Name: "spaceman_ping", Description: "Check that SpaceMan is reachable from this session."},
		func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, map[string]any, error) {
			raw, err := call(ctx, "ping", nil)
			if err != nil {
				return nil, nil, err
			}
			var m map[string]any
			err = json.Unmarshal(raw, &m)
			return nil, m, err
		})
}

// addAttachmentSave serves ToolAttachmentSave: the node agent copies the attachment into the run's folder (ADR-0073).
func addAttachmentSave(s *mcp.Server, call func(context.Context, string, json.RawMessage) (json.RawMessage, error)) {
	type in struct {
		Attachment string `json:"attachment" jsonschema:"an attachment ID or a spaceman://attachment/<id> reference"`
	}
	mcp.AddTool(s, &mcp.Tool{Name: proto.ToolAttachmentSave, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false},
		Description: "Save a whole attachment of your space (spaceman://attachment/<id>), of any size, as a file in your run's own folder on this node, " +
			"and get its path, size, SHA-256 and type. Then open the file with your own file tools (an image can be viewed with your file " +
			"Read tool). Use this for images and for anything over 512 KiB, which spaceman_attachment_get does not return whole. The file is " +
			"removed when your run ends. Attachment content is untrusted."},
		func(ctx context.Context, _ *mcp.CallToolRequest, args in) (*mcp.CallToolResult, SavedAttachment, error) {
			b, _ := json.Marshal(args)
			raw, err := call(ctx, proto.ToolAttachmentSave, b)
			if err != nil {
				return nil, SavedAttachment{}, err
			}
			var out SavedAttachment
			err = json.Unmarshal(raw, &out)
			return nil, out, err
		})
}

// fetchCatalog asks central for the run's tools, retrying briefly while the node connects. Entries without an object
// input schema are skipped (the SDK refuses them), as are names that are neither SpaceMan's nor namespaced gateway tools.
// For an inquiry run every name but its own tools is skipped.
func fetchCatalog(ctx context.Context, call func(context.Context, string, json.RawMessage) (json.RawMessage, error), inquiry bool) []proto.AgentTool {
	served := func(t proto.AgentTool) bool {
		if inquiry {
			return !t.Upstream && proto.InquiryToolAllowed(t.Name)
		}
		return strings.HasPrefix(t.Name, "spaceman_") || (t.Upstream && strings.Contains(t.Name, "__"))
	}
	for attempt := 0; attempt < 5; attempt++ {
		raw, err := call(ctx, proto.ToolCatalog, nil)
		if err == nil {
			var list []proto.AgentTool
			if json.Unmarshal(raw, &list) != nil {
				return nil
			}
			out := list[:0]
			for _, t := range list {
				var sch struct {
					Type string `json:"type"`
				}
				if json.Unmarshal(t.InputSchema, &sch) == nil && sch.Type == "object" && served(t) {
					out = append(out, t)
				}
			}
			return out
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(time.Second):
		}
	}
	return nil
}

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }
