package hc

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/obs"
)

// Reconnecting (ADR-0127): a core may restart, crash or be upgraded while its holder keeps the programs running, and the
// next core on the same state adopts them under the same core ID, addresses and PIDs (docs/contracts/herdr-core.md S-9,
// S-10). A Runner from NewReconnecting therefore dials again when its connection ends. It repairs only the connection:
//
//   - Calls never wait for the core. While it is away they fail at once with runner.ErrUnavailable, and a call that was
//     already sent also carries runner.ErrUncertain. The caller decides what may be repeated.
//   - Streams and subscriptions end with their connection. The consumer opens them again, and a new subscription starts
//     with a snapshot, which is what the agent reconciles from.

// ErrCoreChanged means another core (a different core ID) answers on the socket. Terminal addresses such as "t7" are only
// unique on their own core, so continuing could stop or type into a program that is not ours.
var ErrCoreChanged = errors.New("hc: another herdr-core core answers on the socket")

// ReconnectOptions tune NewReconnecting. The zero value dials the first connection's socket and never starts a core.
type ReconnectOptions struct {
	// Start, when set, is used instead of dialing once the core has been away for StartAfter: it starts the core when
	// none answers (EnsureCore). Only for an agent that owns its core. It must stay unset when something else runs the core
	// (ADR-0127, the external runner mode): a second core would then be started beside the one its owner is bringing back.
	// Without it the core is only waited for.
	Start      func(context.Context) (*Client, error)
	StartAfter time.Duration
	// MinBackoff and MaxBackoff bound the wait between attempts, which doubles (defaults 50 ms and 2 s).
	MinBackoff, MaxBackoff time.Duration
	// CoreChanged, when set, is called once with ErrCoreChanged when another core answers. The Runner then gives up.
	CoreChanged func(error)
	// Problem, when set, says what is wrong with where the connected core runs, "" when nothing is (Runner.Problem).
	Problem func(context.Context, *Client) string
	Log     *slog.Logger
}

func (o ReconnectOptions) withDefaults() ReconnectOptions {
	if o.MinBackoff <= 0 {
		o.MinBackoff = 50 * time.Millisecond
	}
	if o.MaxBackoff <= 0 {
		o.MaxBackoff = 2 * time.Second
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	return o
}

const (
	// attemptTimeout bounds one attempt, so a core that accepts but never answers the handshake can't stop the retries.
	attemptTimeout = 15 * time.Second
	// stableAfter is how long a connection must last for the backoff to start over: a core that accepts and dies right
	// away is not dialed in a tight loop.
	stableAfter = 10 * time.Second
)

// NewReconnecting wraps a connected client and replaces its connection whenever it ends, until ctx ends or the Runner is
// closed. Pass the context whose end begins the agent's shutdown: a core stopped along with the agent must not be started
// again.
func NewReconnecting(ctx context.Context, c *Client, o ReconnectOptions) *Runner {
	o = o.withDefaults()
	ctx, cancel := context.WithCancel(ctx)
	r := New(c)
	r.stop = cancel
	r.problem = o.Problem
	go r.keepConnected(ctx, o)
	return r
}

func (r *Runner) keepConnected(ctx context.Context, o ReconnectOptions) {
	backoff := o.MinBackoff
	for {
		c, since := r.client(), time.Now()
		select {
		case <-ctx.Done():
			return
		case <-c.Done():
		}
		_ = c.Close() // the reader ended; release the socket
		if ctx.Err() != nil {
			return
		}
		if time.Since(since) >= stableAfter {
			backoff = o.MinBackoff
		}
		lost := time.Now()
		o.Log.Warn("herdr-core connection lost; reconnecting (its programs may still run)", obs.Err(c.Err()))
		next := r.redial(ctx, o, lost, &backoff)
		if next == nil {
			return
		}
		r.mu.Lock()
		if r.closed {
			r.mu.Unlock()
			_ = next.Close()
			return
		}
		r.c = next
		r.mu.Unlock()
		select {
		case r.reconnected <- struct{}{}:
		default: // one pending signal is enough
		}
		o.Log.Info("herdr-core connection restored", slog.Duration("away", time.Since(lost)), slog.String("hc_version", next.hello.Version))
	}
}

// redial tries until the same core answers; nil when ctx ended or another core answered.
func (r *Runner) redial(ctx context.Context, o ReconnectOptions, lost time.Time, backoff *time.Duration) *Client {
	c := dialUntil(ctx, o, r.client().socket, lost, backoff)
	if c == nil {
		return nil
	}
	if id := c.hello.Core.ID; id != r.coreID {
		_ = c.Close()
		o.Log.Error("another herdr-core core answers on the socket; not using it", slog.String("hc_core", id), slog.String("expected", r.coreID))
		if o.CoreChanged != nil {
			o.CoreChanged(ErrCoreChanged)
		}
		return nil
	}
	return c
}

// WaitCore dials socket until a core answers or ctx ends (then it returns ctx's error). It never starts a core: this is how
// an agent with an external runner host finds its core (ADR-0127), whichever of the two starts first.
func WaitCore(ctx context.Context, socket string, log *slog.Logger) (*Client, error) {
	o := ReconnectOptions{Log: log}.withDefaults()
	c, err := attempt(ctx, o, socket, 0)
	if err == nil {
		return c, nil
	}
	if ctx.Err() == nil {
		o.Log.Warn("herdr-core does not answer; waiting for the runner host", slog.String("socket", socket), obs.Err(err))
	}
	backoff := o.MinBackoff
	if c = dialUntil(ctx, o, socket, time.Now(), &backoff); c == nil {
		return nil, ctx.Err()
	}
	return c, nil
}

// dialUntil tries until a core answers, whichever it is; nil when ctx ended.
func dialUntil(ctx context.Context, o ReconnectOptions, socket string, lost time.Time, backoff *time.Duration) *Client {
	last := ""
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(*backoff):
		}
		*backoff = min(*backoff*2, o.MaxBackoff)
		c, err := attempt(ctx, o, socket, time.Since(lost))
		if ctx.Err() != nil {
			if c != nil {
				_ = c.Close()
			}
			return nil
		}
		if err != nil {
			if msg := err.Error(); msg != last { // once per reason, not per attempt
				last = msg
				o.Log.Warn("herdr-core is not reachable; still trying", obs.Err(err))
			}
			continue
		}
		return c
	}
}

func attempt(ctx context.Context, o ReconnectOptions, socket string, away time.Duration) (*Client, error) {
	ctx, cancel := context.WithTimeout(ctx, attemptTimeout)
	defer cancel()
	if o.Start != nil && away >= o.StartAfter {
		return o.Start(ctx)
	}
	return Dial(ctx, socket)
}
