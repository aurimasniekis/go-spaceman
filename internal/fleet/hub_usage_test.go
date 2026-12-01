package fleet

import (
	"context"
	"log/slog"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// fakeUsage answers every report with ack and settled.
type fakeUsage struct {
	ack     proto.UsageAck
	settled bool
	reports int
}

func (f *fakeUsage) Report(_ context.Context, _ string, rep proto.UsageReport) (proto.UsageAck, bool) {
	f.reports++
	a := f.ack
	a.RunID = rep.RunID
	return a, f.settled
}

func (f *fakeUsage) Chunk(context.Context, string, proto.TranscriptChunk) proto.TranscriptAck {
	return proto.TranscriptAck{}
}

// ADR-0112: from minor 18 the hub answers a final usage report once it is settled (stored or refused for good); an idle
// report, a report that failed in a way that may pass, and any report of a session below minor 18 get no usage.ack.
func TestUsageAckOnlyForSettledFinalReportsAtMinor18(t *testing.T) {
	e := ulEnv(t)
	cases := []struct {
		name    string
		minor   int
		final   bool
		settled bool
		ack     proto.UsageAck
		want    bool
	}{
		{"final stored", proto.MinorUsageAck, true, true, proto.UsageAck{Final: true}, true},
		{"final refused", proto.MinorUsageAck, true, true, proto.UsageAck{Error: "the run is not assigned to this node"}, true},
		{"final not settled", proto.MinorUsageAck, true, false, proto.UsageAck{}, false},
		{"idle", proto.MinorUsageAck, false, true, proto.UsageAck{}, false},
		{"old node", proto.MinorUsageAck - 1, true, true, proto.UsageAck{Final: true}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fu := &fakeUsage{ack: c.ack, settled: c.settled}
			e.svc.hub.Usage = fu
			s := &session{nodeID: "nod_1", seq: 1, minor: c.minor, out: make(chan []byte, 4), done: make(chan struct{}), log: slog.New(slog.DiscardHandler)}
			b, err := proto.Encode(ids.New(ids.Message), proto.TypeUsage, e.t0, proto.UsageReport{RunID: "run_1", Source: proto.UsageUnavailable, Final: c.final})
			if err != nil {
				t.Fatal(err)
			}
			env, err := proto.Decode(b)
			if err != nil {
				t.Fatal(err)
			}
			if err := e.svc.hub.handle(e.ctx, s, env); err != nil {
				t.Fatal(err)
			}
			e.svc.hub.work.Wait()
			if fu.reports != 1 {
				t.Fatalf("%d reports stored", fu.reports)
			}
			select {
			case out := <-s.out:
				if !c.want {
					t.Fatalf("unexpected answer %s", out)
				}
				env, err := proto.Decode(out)
				if err != nil {
					t.Fatal(err)
				}
				var ack proto.UsageAck
				if env.Type != proto.TypeUsageAck || env.Decode(&ack) != nil || ack != (proto.UsageAck{RunID: "run_1", Final: c.ack.Final, Error: c.ack.Error}) {
					t.Fatalf("answer %s %+v", env.Type, ack)
				}
			default:
				if c.want {
					t.Fatal("no usage.ack")
				}
			}
		})
	}
}
