package agent

import (
	"context"
	"errors"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/runner"
)

// While herdr-core restarts, every runner call fails with runner.ErrUnavailable although the programs run on (ADR-0127).
// Work that must not be dropped because of that (a stop, a launch) goes through awaitCore. Work the next snapshot repeats
// anyway (the monitor's reads) just fails, and so does anything on the session's reader, which must keep taking lease
// grants: a node that waits there for its core would let its leases run out.

// coreRetry is how often a caller that waits for the runner's core tries again. The runner reconnects by itself, so a try
// while it is away costs nothing.
var coreRetry = 250 * time.Millisecond

// launchCoreWait bounds each wait of a launch for the core; after it the launch fails, so central learns why the run does
// not start.
var launchCoreWait = 30 * time.Second

// awaitCore runs op, and again while it fails because the core is away, until the core answered (op's result, which may
// be another error), ctx ended, the agent drains, or limit passed (0: no limit). The last error is returned then. op is
// repeated even when the core may have acted on it already (runner.ErrUncertain), so it must be safe to repeat.
func (a *Agent) awaitCore(ctx context.Context, limit time.Duration, op func() error) error {
	start := time.Now()
	for {
		err := op()
		if !errors.Is(err, runner.ErrUnavailable) || limit > 0 && time.Since(start) >= limit || !a.pauseForCore(ctx) {
			return err
		}
	}
}

// pauseForCore waits coreRetry; false when ctx ended or the agent drains, so nothing should be tried again.
func (a *Agent) pauseForCore(ctx context.Context) bool {
	a.bgMu.Lock()
	stopping := a.stopping
	a.bgMu.Unlock()
	if stopping {
		return false
	}
	select {
	case <-ctx.Done():
		return false
	case <-time.After(coreRetry):
		return true
	}
}

// listCore is Runner.List through awaitCore.
func (a *Agent) listCore(ctx context.Context, limit time.Duration, labels map[string]string) (found []runner.Process, err error) {
	err = a.awaitCore(ctx, limit, func() error {
		found, err = a.o.Runner.List(ctx, labels, true)
		return err
	})
	return found, err
}

// getCore is Runner.Get through awaitCore, without a limit.
func (a *Agent) getCore(ctx context.Context, id string) (p *runner.Process, err error) {
	err = a.awaitCore(ctx, 0, func() error {
		p, err = a.o.Runner.Get(ctx, id)
		return err
	})
	return p, err
}

// answerFromCore runs op until the core answered it: also after an error of a core that is reachable, when only an answer
// tells whether a program runs. runner.ErrNotFound is an answer; any other error means the agent is stopping. op must be
// safe to repeat.
func (a *Agent) answerFromCore(ctx context.Context, op func() error) error {
	logged := false
	for {
		err := op()
		if err == nil || errors.Is(err, runner.ErrNotFound) {
			return err
		}
		if !logged && !errors.Is(err, runner.ErrUnavailable) {
			logged = true
			a.log.Warn("herdr-core did not answer; asking again", obs.Err(err))
		}
		if !a.pauseForCore(ctx) {
			return err
		}
	}
}

// askCore is Runner.Get through answerFromCore.
func (a *Agent) askCore(ctx context.Context, id string) (p *runner.Process, err error) {
	err = a.answerFromCore(ctx, func() error {
		p, err = a.o.Runner.Get(ctx, id)
		return err
	})
	return p, err
}

// killCore is Runner.Kill through awaitCore, without a limit. Killing twice is harmless: addresses are never reused.
func (a *Agent) killCore(ctx context.Context, id string) error {
	return a.awaitCore(ctx, 0, func() error {
		_, err := a.o.Runner.Kill(ctx, id)
		return err
	})
}

// interruptCore interrupts a program once: an interrupt that may have arrived is not repeated, since a second Esc means
// something else to some harnesses. The caller kills the program when it does not end.
func (a *Agent) interruptCore(ctx context.Context, id string) {
	_ = a.awaitCore(ctx, 0, func() error {
		_, err := a.o.Runner.Interrupt(ctx, id)
		if errors.Is(err, runner.ErrUncertain) {
			return nil
		}
		return err
	})
}
