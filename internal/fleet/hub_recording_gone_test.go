package fleet

import (
	"context"
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/recording"
)

// ADR-0114: from minor 19 central answers a recording message for a run it will never store with a gone recording.ack:
// refused for a run that does not exist, is another node's or is in another space, deleted for a run whose recording
// was deleted. A node below 19 gets what it got before: no answer for a refused run, the chunk's highest sequence for a
// deleted recording.
func TestHubRecordingGoneAtMinor19(t *testing.T) {
	e := newStaleEnv(t)
	e.exec(`INSERT INTO nodes (id, name, state, created_at, created_by, updated_at) VALUES ('nod_1', 'n1', 'active', 0, 't', 0)`)
	e.exec(`INSERT INTO nodes (id, name, state, created_at, created_by, updated_at) VALUES ('nod_2', 'n2', 'active', 0, 't', 0)`)
	e.exec(`INSERT INTO spaces (id, slug, name, node_id, state, workdir, created_at, created_by, updated_at) VALUES ('spc_a', 'aaa', 'A', 'nod_1', 'active', 'a', 0, 't', 0)`)
	e.exec(`INSERT INTO spaces (id, slug, name, node_id, state, workdir, created_at, created_by, updated_at) VALUES ('spc_b', 'bbb', 'B', 'nod_2', 'active', 'b', 0, 't', 0)`)
	const (
		other   = "run_00000000000000000000000001" // nod_2's run
		deleted = "run_00000000000000000000000002"
		unknown = "run_00000000000000000000000009" // no row
	)
	e.run(other, "spc_b", "nod_2", "running", e.us(-time.Hour))
	e.run(deleted, "spc_a", "nod_1", "exited", e.us(-time.Hour))
	e.exec(`UPDATE runs SET recording_deleted_at = 1 WHERE id = ?`, deleted)
	dir := t.TempDir()
	e.svc.opts.RecordingsDir = dir
	e.svc.rec = newRecordings(dir, nil, nil, e.clk.Now)
	t.Cleanup(e.svc.rec.cancel)
	ctx := e.ctx
	send := func(minor int, runID, spaceID string, seqs ...uint64) []proto.RecordingAck {
		t.Helper()
		s := &session{nodeID: "nod_1", minor: minor, out: make(chan []byte, 8), done: make(chan struct{}), log: slog.New(slog.DiscardHandler)}
		c := proto.RecordingChunk{RunID: runID, SpaceID: spaceID, Records: []json.RawMessage{}}
		for _, n := range seqs {
			b, _ := json.Marshal(recording.Record{Seq: n, T: int64(n), Kind: recording.KindOut, Data: []byte("x")})
			c.Records = append(c.Records, b)
		}
		b, err := proto.Encode("msg_1", proto.TypeRecording, e.t0, c)
		if err != nil {
			t.Fatal(err)
		}
		env, err := proto.Decode(b)
		if err != nil {
			t.Fatal(err)
		}
		_ = e.svc.hub.handle(ctx, s, env) // a refusal is logged by the hub and leaves the connection open
		select {
		case <-s.done:
			t.Fatal("a refusal closed the connection")
		default:
		}
		var acks []proto.RecordingAck
		for len(s.out) > 0 {
			got, err := proto.Decode(<-s.out)
			if err != nil || got.Type != proto.TypeRecordingAck {
				t.Fatalf("message %s %v, want recording.ack", got.Type, err)
			}
			var ack proto.RecordingAck
			if err := got.Decode(&ack); err != nil {
				t.Fatal(err)
			}
			acks = append(acks, ack)
		}
		return acks
	}
	for _, tc := range []struct {
		name           string
		runID, spaceID string
	}{
		{"another node's run", other, "spc_b"},
		{"no such run", unknown, "spc_a"},
		{"another space", deleted, "spc_b"},
	} {
		if acks := send(proto.MinorRecordingGone-1, tc.runID, tc.spaceID); len(acks) != 0 {
			t.Fatalf("%s at minor 18: %+v, want no answer (as before)", tc.name, acks)
		}
		acks := send(proto.MinorRecordingGone, tc.runID, tc.spaceID)
		if len(acks) != 1 || acks[0].RunID != tc.runID || acks[0].Gone != proto.RecordingRefused || acks[0].Seq != 0 {
			t.Fatalf("%s at minor 19: %+v, want one gone=refused ack", tc.name, acks)
		}
	}
	if acks := send(proto.MinorRecordingGone-1, deleted, "spc_a", 4, 5); len(acks) != 1 || acks[0].Seq != 5 || acks[0].Gone != "" {
		t.Fatalf("deleted recording at minor 18: %+v, want an ack of 5 without gone", acks)
	}
	acks := send(proto.MinorRecordingGone, deleted, "spc_a")
	if len(acks) != 1 || acks[0].Gone != proto.RecordingDeleted {
		t.Fatalf("deleted recording's probe at minor 19: %+v, want gone=deleted", acks)
	}
	// A read of the run that failed is no answer: the refusal is not certain, and the node asks again.
	cancelled, cancel := context.WithCancel(e.ctx)
	cancel()
	ctx = cancelled
	if acks := send(proto.MinorRecordingGone, other, "spc_b"); len(acks) != 0 {
		t.Fatalf("a failed read at minor 19: %+v, want no answer", acks)
	}
	ctx = e.ctx
	// An old agent decoding the new ack ignores the field it does not know.
	b, _ := json.Marshal(acks[0])
	var old struct {
		RunID string `json:"run_id"`
		Seq   uint64 `json:"seq"`
	}
	if err := json.Unmarshal(b, &old); err != nil || old.RunID != deleted {
		t.Fatalf("an older decoder: %+v %v", old, err)
	}
}
