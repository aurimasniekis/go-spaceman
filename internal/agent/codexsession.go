package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/harness"
)

// Codex chooses its session ID itself, so a fresh Codex run learns it from the rollout file Codex writes under
// CODEX_HOME/sessions once the conversation has started (docs/contracts/harnesses.md). Without it the conversation could
// not be resumed after the run is stopped.

// maxCodexMeta bounds a rollout's first line, which holds the session's base instructions too.
const maxCodexMeta = 4 << 20

// codexSession returns the ID of the conversation a fresh Codex run started, or "" while there is none: the earliest
// session recorded since the launch that is the program's own. The sessions of its sub-agents, and of a codex exec or
// MCP server the agent started from its shell with the same CODEX_HOME, are not.
func (a *Agent) codexSession(ctx context.Context, r runRow) string {
	if r.Harness != harness.KindCodex || r.InstanceID == "" {
		return ""
	}
	workdir := a.workdirOf(ctx, r.SpaceID)
	if workdir == "" {
		return ""
	}
	// The run's own agent can write here: a root keeps links from leading out of the folder.
	root, err := os.OpenRoot(filepath.Join(a.spaceDir(workdir), "instances", r.InstanceID, "codex"))
	if err != nil {
		return ""
	}
	defer func() { _ = root.Close() }()
	files, _ := fs.Glob(root.FS(), "sessions/*/*/*/rollout-*.jsonl")
	launched := time.UnixMicro(r.CreatedAt)
	var id string
	var first time.Time
	for _, name := range files {
		fi, err := root.Lstat(name)
		if err != nil || !fi.Mode().IsRegular() || fi.ModTime().Before(launched) {
			continue
		}
		got, at, ok := codexRollout(root, name)
		if ok && !at.Before(launched) && (id == "" || at.Before(first)) {
			id, first = got, at
		}
	}
	return id
}

// codexRollout reads a rollout's first line: the conversation it belongs to and when that began. ok is false for a
// session that is not a program's own, or a file that isn't a rollout.
func codexRollout(root *os.Root, name string) (id string, at time.Time, ok bool) {
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0) // not blocking: a FIFO may have taken its place
	if err != nil {
		return "", at, false
	}
	defer func() { _ = f.Close() }()
	line, err := bufio.NewReader(io.LimitReader(f, maxCodexMeta)).ReadBytes('\n')
	if err != nil {
		return "", at, false // still being written, or too long
	}
	var rec struct {
		Type    string `json:"type"`
		Payload struct {
			ID        string          `json:"id"`
			Timestamp time.Time       `json:"timestamp"`
			Parent    string          `json:"parent_thread_id"`
			Source    json.RawMessage `json:"source"`
		} `json:"payload"`
	}
	if json.Unmarshal(line, &rec) != nil || rec.Type != "session_meta" || rec.Payload.Parent != "" || !harness.ValidCodexSession(rec.Payload.ID) {
		return "", at, false
	}
	// A plain name is a program (cli, vscode); sub-agents and internal sessions are objects.
	var source string
	if len(rec.Payload.Source) > 0 && json.Unmarshal(rec.Payload.Source, &source) != nil || source == "exec" || source == "mcp" {
		return "", at, false
	}
	return rec.Payload.ID, rec.Payload.Timestamp, true
}
