package agent

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/runner"
)

type placedRunner struct {
	runner.Runner
	problem     atomic.Value
	reconnected chan struct{}
}

func (p *placedRunner) Problem(context.Context) string { s, _ := p.problem.Load().(string); return s }
func (p *placedRunner) Reconnected() <-chan struct{}   { return p.reconnected }

// ADR-0127: a core that came back in the wrong place is reported as the runner's error at once, not at the next interval.
func TestCapabilitiesReportRunnerPlacement(t *testing.T) {
	a, _ := ccAgent(t, t.TempDir(), nil, nil)
	p := &placedRunner{Runner: a.o.Runner, reconnected: make(chan struct{}, 1)}
	a.o.Runner = p
	fc := newWSCentral(t, proto.MinorHarnessVersion)
	runAgent(t, a, fc)

	if got := fc.next(t, proto.TypeHello).Runner.Error; got != "" {
		t.Fatalf("hello: runner error %q", got)
	}
	p.problem.Store("core elsewhere")
	p.reconnected <- struct{}{}
	for got := ""; got != "core elsewhere"; {
		got = fc.next(t, proto.TypeNodeCapabilities).Runner.Error
	}
}
