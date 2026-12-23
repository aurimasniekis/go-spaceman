package app_test

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/agent"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	hns "github.com/aurimasniekis/go-spaceman/internal/harness"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// ADR-0126 (simulated: in-process agent, fake runner): of an ended worker, a Codex worker and a running one, the node
// deletes only the ended worker's folder, once central holds its transcript and its end is past the retention.
func TestInstancePruneEndToEnd(t *testing.T) {
	t.Parallel()
	e := newFleetEnv(t)
	ctx := context.Background()
	e.enroll()
	e.startAgent()
	nodes, _ := e.c.Fleet.ListNodes(ctx)
	eventually(t, "node connected", func() bool { n, _ := e.c.Fleet.GetNode(ctx, nodes[0].ID); return n.Connected })
	sp, err := e.c.Fleet.CreateSpace(ctx, admin, fleet.CreateSpaceInput{Slug: "prune", Name: "Prune", NodeID: nodes[0].ID})
	if err != nil {
		t.Fatal(err)
	}
	bindStubAccounts(t, e.c, sp.ID)
	eventually(t, "lease granted", func() bool { s, _ := e.c.Fleet.GetSpace(ctx, sp.ID); return s.Lease != nil && s.Lease.Valid })
	launch := func(harness string) *fleet.Run {
		r, err := e.c.Fleet.LaunchRun(ctx, admin, sp.ID, fleet.LaunchInput{Kind: "worker", Role: "implementor", Harness: harness})
		if err != nil {
			t.Fatal(err)
		}
		eventually(t, "run running", func() bool { return e.run1(r.ID).Observed == "running" })
		return e.run1(r.ID)
	}
	done, codex, live := launch(hns.KindClaude), launch(hns.KindCodex), launch(hns.KindClaude)
	eventually(t, "session known", func() bool { return e.run1(done.ID).SessionID != "" })
	folder := func(r *fleet.Run) string {
		return filepath.Join(e.agentDir, "spaces", sp.Workdir, "instances", r.InstanceID)
	}
	p := filepath.Join(folder(done), "claude", "projects", "-work", e.run1(done.ID).SessionID+".jsonl")
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("{\"type\":\"user\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, r := range []*fleet.Run{done, codex} {
		if _, err := e.c.Fleet.StopRun(ctx, admin, r.ID, "kill", "done"); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, "transcript stored", func() bool {
		u, err := e.c.Usage.ForRun(ctx, sp.ID, done.ID)
		return err == nil && u.Final && u.Transcript != nil && u.Transcript.State == "stored" && e.run1(codex.ID).Observed == "exited"
	})

	// Both sides see the ends two days ago. A report that a run was stopping made central queue one more stop, which waits for
	// the node's next command or connection and would mark the journal's row as changed now: it was delivered back then too.
	const ago = int64(48 * time.Hour / time.Microsecond)
	e.stopAgent()
	j, err := sql.Open("sqlite", "file:"+filepath.Join(e.agentDir, "journal", store.DBFile))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := j.ExecContext(ctx, `UPDATE runs SET updated_at = updated_at - ? WHERE state = 'exited'`, ago); err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	if err := e.c.Store.W().TxNamed(ctx, "test.age", func(tx *store.Tx) error {
		if _, err := tx.SQL.ExecContext(ctx, `UPDATE node_commands SET state = 'accepted' WHERE kind = 'run.stop' AND state IN ('pending', 'sent')`); err != nil {
			return err
		}
		_, err := tx.SQL.ExecContext(ctx, `UPDATE runs SET ended_at = ended_at - ? WHERE ended_at IS NOT NULL`, ago)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	aj, err := agent.OpenJournal(ctx, filepath.Join(e.agentDir, "journal"), discard(), nil)
	if err != nil {
		t.Fatal(err)
	}
	actx, cancel := context.WithCancel(ctx)
	a := agent.New(aj, agent.Options{DataDir: e.agentDir, CentralURL: e.srv.URL, Credential: e.cred, Runner: e.run,
		RunnerInfo: proto.RunnerInfo{Kind: "fake", CoreID: "fakecore"}, HarnessBinaries: map[string]string{hns.KindClaude: "/usr/bin/true", hns.KindCodex: "/usr/bin/true"},
		AgentBinary: "/usr/bin/true", BridgeSocket: e.bridge, ReconnectMax: 200 * time.Millisecond, MemoryStatusInterval: 200 * time.Millisecond, Capacity: 4, Log: testLog(),
		InstancePrune: &agent.InstancePruneOptions{Retention: 24 * time.Hour, FirstDelay: time.Second, Interval: 2 * time.Second}})
	e.agent, e.agentFn, e.agentJ, e.done = a, cancel, aj, make(chan struct{})
	go func() { _ = a.Run(actx); close(e.done) }()

	eventually(t, "the ended instance's folder deleted", func() bool {
		_, err := os.Lstat(folder(done))
		return os.IsNotExist(err)
	})
	for name, r := range map[string]*fleet.Run{"codex": codex, "live": live} {
		if _, err := os.Lstat(folder(r)); err != nil {
			t.Errorf("the %s instance's folder: %v", name, err)
		}
	}
	if o := e.run1(live.ID).Observed; o != "running" {
		t.Errorf("the live run is %s", o)
	}
}

// Mixed versions: central answers a node of minor 21, and refuses the message from an older node, which keeps its connection.
func TestInstancePruneProtocolMinors(t *testing.T) {
	t.Parallel()
	e := newFleetEnv(t)
	ctx := context.Background()
	e.enroll()
	nodes, _ := e.c.Fleet.ListNodes(ctx)
	sp, err := e.c.Fleet.CreateSpace(ctx, admin, fleet.CreateSpaceInput{Slug: "prune", Name: "Prune", NodeID: nodes[0].ID})
	if err != nil {
		t.Fatal(err)
	}
	const unknown = "ins_00000000000000000000000000"
	check := proto.InstancePruneCheck{CheckID: "c1", SpaceID: sp.ID, Instances: []string{unknown}, RetentionNS: int64(time.Hour)}

	n := dialRawNode(t, e, proto.MinorInstancePrune)
	n.next(t, proto.TypeWelcome)
	n.send(t, proto.TypeInstancePruneCheck, check)
	var v proto.InstancePruneVerdict
	if err := n.next(t, proto.TypeInstancePruneVerdict).Decode(&v); err != nil {
		t.Fatal(err)
	}
	if v.CheckID != "c1" || len(v.Instances) != 1 || v.Instances[0].Prune || v.Instances[0].InstanceID != unknown {
		t.Fatalf("verdict %+v", v)
	}
	_ = n.conn.CloseNow()

	old := dialRawNode(t, e, proto.MinorInstancePrune-1)
	var w proto.Welcome
	if err := old.next(t, proto.TypeWelcome).Decode(&w); err != nil || w.Minor != proto.MinorInstancePrune-1 {
		t.Fatalf("welcome %+v %v", w, err)
	}
	old.send(t, proto.TypeInstancePruneCheck, check)
	select {
	case env, ok := <-waitType(old, proto.TypeInstancePruneVerdict):
		t.Fatalf("an older session got %v (open %v)", env.Type, ok)
	case <-time.After(time.Second):
	}
}

// waitType delivers the first message of a type, or closes when the connection ends.
func waitType(n *rawNode, typ string) <-chan proto.Envelope {
	out := make(chan proto.Envelope, 1)
	go func() {
		defer close(out)
		for env := range n.ch {
			if env.Type == typ {
				out <- env
				return
			}
		}
	}()
	return out
}
