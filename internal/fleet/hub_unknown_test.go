package fleet

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

type lockedLog struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// lines are the log lines whose message holds msg.
func (l *lockedLog) lines(msg string) []map[string]any {
	var out []map[string]any
	for _, s := range strings.Split(l.String(), "\n") {
		var m map[string]any
		if json.Unmarshal([]byte(s), &m) == nil && strings.Contains(fmt.Sprint(m["msg"]), msg) {
			out = append(out, m)
		}
	}
	return out
}

// probe asks central for what it holds of a run's recording, as a starting node does, and returns the answer.
func probe(t *testing.T, conn *websocket.Conn, runID, spaceID string) proto.RecordingAck {
	t.Helper()
	sendProbe(t, conn, runID, spaceID)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for {
		_, b, err := conn.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		env, err := proto.Decode(b)
		if err != nil || env.Type != proto.TypeRecordingAck {
			continue
		}
		var a proto.RecordingAck
		if err := env.Decode(&a); err != nil {
			t.Fatal(err)
		}
		return a
	}
}

func sendProbe(t *testing.T, conn *websocket.Conn, runID, spaceID string) {
	t.Helper()
	b, err := proto.Encode(ids.New(ids.Message), proto.TypeRecording, time.Now(), proto.RecordingChunk{RunID: runID, SpaceID: spaceID})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(context.Background(), websocket.MessageText, b); err != nil {
		t.Fatal(err)
	}
}

// Runs central has no row for (a purged space's) are refused as before, but summed up per connection: one line with how
// many and which spaces. A run that exists and is not this node's stays a warning, naming central's own row.
func TestRefusedRecordingsOfUnknownRunsAreSummedUp(t *testing.T) {
	const summary, foreign = "recordings refused for runs central has no record of", "recording for a run not assigned to this node"
	for _, tc := range []struct {
		name  string
		delay time.Duration // 0: the connection's end logs the summary
	}{{"at the connection's end", 0}, {"after the delay", 200 * time.Millisecond}} {
		t.Run(tc.name, func(t *testing.T) {
			e := newNodeEnv(t)
			log := &lockedLog{}
			e.svc.opts.Log = slog.New(slog.NewJSONHandler(log, nil))
			e.svc.hub.unknownDelay = tc.delay
			other, err := e.svc.CreateNode(e.ctx, audit.System, CreateNodeInput{Name: "node-b"})
			if err != nil {
				t.Fatal(err)
			}
			e.exec(`INSERT INTO spaces (id, slug, name, node_id, state, workdir, created_at, created_by, updated_at) VALUES ('spc_other', 'other', 'Other', ?, 'active', 'o', 0, 't', 0)`, other.Node.ID)
			e.run("run_other", "spc_other", other.Node.ID, "exited", nil)
			conn := dialNode(t, e.url, e.cred)
			if err := sendHello(t, conn); err != nil {
				t.Fatal(err)
			}
			spaces := []string{ids.New(ids.Space), ids.New(ids.Space)}
			slices.Sort(spaces)
			var runs []string
			for i := range 6 {
				runs = append(runs, ids.New(ids.Run))
				if a := probe(t, conn, runs[i], spaces[i%2]); a.RunID != runs[i] || a.Gone != proto.RecordingRefused {
					t.Fatalf("answer %+v", a)
				}
			}
			// Asked again (a node below minor 19 is not told to stop), and IDs that are no IDs.
			probe(t, conn, runs[0], spaces[0])
			probe(t, conn, ids.New(ids.Run), "planted\nspace "+strings.Repeat("x", 5000))
			if a := probe(t, conn, "run_other", "spc_planted"); a.Gone != proto.RecordingRefused {
				t.Fatalf("answer %+v", a)
			}
			waitUntil(t, "the foreign run's warning", func() bool { return len(log.lines(foreign)) > 0 })
			if tc.delay == 0 {
				if l := log.lines(summary); len(l) != 0 {
					t.Fatalf("summary before the connection ended: %v", l)
				}
				_ = conn.CloseNow()
			}
			waitUntil(t, "the summary", func() bool { return len(log.lines(summary)) > 0 })
			sum := log.lines(summary)
			if len(sum) != 1 || sum[0]["runs"] != float64(7) || sum[0]["runs_with_malformed_space_id"] != float64(1) ||
				fmt.Sprint(sum[0]["space_ids"]) != fmt.Sprint(spaces) {
				t.Errorf("summary %v", sum)
			}
			warn := log.lines(foreign)
			if len(warn) != 1 || warn[0]["spaceman.run_id"] != "run_other" || warn[0]["spaceman.space_id"] != "spc_other" {
				t.Errorf("foreign run: %v", warn)
			}
			if s := log.String(); strings.Contains(s, "planted") || strings.Contains(s, runs[1]) {
				t.Errorf("the node's IDs were logged: %s", s)
			}
		})
	}
}
