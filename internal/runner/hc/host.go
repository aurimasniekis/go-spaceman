package hc

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/obs"
)

// HostOptions configure RunHost.
type HostOptions struct {
	Core    CoreOptions
	Version string // this build, recorded in the core lock
	// StartAfter is how long the core may be away before the host starts it (default 1 s). A restarting core comes back by
	// itself, and a service manager that signals the whole unit stops the core just before the host sees its own signal.
	StartAfter time.Duration
	// StopTimeout bounds stopping the core and its programs (default 30 s).
	StopTimeout time.Duration
	Log         *slog.Logger

	cgroup cgroupLookup // tests; nil: /proc
	args   argsLookup   // tests; nil: /proc
}

// hostStartTimeout bounds one start of the core. It runs to its end even when the host is told to stop meanwhile, so the
// stop that follows meets a core that is either up or not started.
const hostStartTimeout = attemptTimeout

// probeTimeout bounds the look for a core that already runs, before the host's own start.
const probeTimeout = 5 * time.Second

// RunHost owns the herdr-core core until ctx ends (ADR-0127): it starts the core, starts it again whenever it dies (the
// holder keeps the programs meanwhile, S-9) and at the end stops it with its programs. It connects to nothing but the core's
// local socket and knows nothing about spaces or runs. It stays the parent service of every run on the node, so it returns
// early only when the core can't be started at first, or when another core (ErrCoreChanged) took the socket: the programs of
// the one it owned can't be managed any more, and its unit or container must end them.
func RunHost(ctx context.Context, o HostOptions) error {
	if o.StartAfter <= 0 {
		o.StartAfter = time.Second
	}
	if o.StopTimeout <= 0 {
		o.StopTimeout = 30 * time.Second
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.cgroup == nil {
		o.cgroup = procCgroup
	}
	if o.args == nil {
		o.args = procArgs
	}
	if err := o.Core.validate(); err != nil {
		return err
	}
	lock, err := LockCore(ctx, o.Core.Home, CoreOwner{Owner: OwnerRunnerHost, Version: o.Version})
	if err != nil {
		return err
	}
	defer func() { _ = lock.Release() }()

	probe, cancel := context.WithTimeout(ctx, probeTimeout)
	c, err := Dial(probe, o.Core.Socket)
	cancel()
	if err == nil {
		// Its programs live where that core was started, so they don't end with this host's unit or container.
		_ = c.Close()
		o.Log.Warn("a herdr-core core already runs; using it. Its programs may belong to another unit or container")
	}
	if ctx.Err() != nil {
		return o.stop(ctx) // told to stop before anything was started
	}
	start := func(ctx context.Context) (*Client, error) {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), hostStartTimeout)
		defer cancel()
		return EnsureCore(ctx, o.Core)
	}
	c, err = start(ctx)
	if err != nil {
		return err
	}
	id := c.hello.Core.ID
	o.Log.Info("herdr-core is running", slog.String("hc_core", id), slog.String("hc_version", c.hello.Version))
	o.checkPlacement(ctx, c)

	ro := ReconnectOptions{Start: start, StartAfter: o.StartAfter, Log: o.Log}.withDefaults()
	backoff := ro.MinBackoff
	for {
		since := time.Now()
		select {
		case <-ctx.Done():
			_ = c.Close()
			return o.stop(ctx)
		case <-c.Done():
		}
		_ = c.Close()
		if time.Since(since) >= stableAfter {
			backoff = ro.MinBackoff
		}
		if ctx.Err() == nil {
			o.Log.Warn("herdr-core went away; bringing it back (its programs keep running)", obs.Err(c.Err()))
		}
		lost := time.Now()
		if c = dialUntil(ctx, ro, o.Core.Socket, lost, &backoff); c == nil {
			return o.stop(ctx)
		}
		if got := c.hello.Core.ID; got != id {
			_ = c.Close()
			return fmt.Errorf("%w (%s, expected %s)", ErrCoreChanged, got, id)
		}
		o.Log.Info("herdr-core is back", slog.Duration("away", time.Since(lost)), slog.String("hc_version", c.hello.Version))
		o.checkPlacement(ctx, c)
	}
}

// checkPlacement warns when the core the host is connected to, or the holder that core starts new programs with, runs
// outside the host's own cgroup, whatever its unit is called. It only warns: stopping or moving either would end runs.
func (o HostOptions) checkPlacement(ctx context.Context, c *Client) {
	outside, core, host, err := coreOutside(c, os.Getpid(), o.cgroup)
	switch {
	case err != nil:
		o.Log.Info("can't check whether herdr-core runs in the runner host's cgroup", obs.Err(err))
	case outside:
		o.Log.Warn("herdr-core runs outside the runner host's cgroup, for example after hc was run by hand: programs it starts "+
			"may miss this unit's or container's sandbox and limits and may not end with it. To move it back, drain the node "+
			"and restart the runner host", slog.String("core_cgroup", core), slog.String("host_cgroup", host))
	}
	// A stop that arrives meanwhile does not cancel the look: it is short.
	outside, holder, host, err := holderOutside(context.WithoutCancel(ctx), c, os.Getpid(), o.cgroup, o.args)
	switch {
	case err != nil:
		o.Log.Info("can't check whether herdr-core's holder is in the runner host's cgroup", obs.Err(err))
	case outside:
		o.Log.Warn("the herdr-core holder that starts new runs is outside the runner host's cgroup, for example after hc was "+
			"run by hand: programs it starts may miss this unit's or container's sandbox and limits and may not end with it. To "+
			"replace it, drain the node, stop the runner host, and start it again after 10 seconds (a restart is too quick)",
			slog.String("holder_cgroup", holder), slog.String("host_cgroup", host))
	}
}

// stop ends the core with its programs. It always asks hc, which does nothing without a core (S-11): a failed handshake
// doesn't mean there is none (another protocol generation, say). A core that is already gone can't stop its programs; then
// the end of the unit or container does.
func (o HostOptions) stop(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), o.StopTimeout)
	defer cancel()
	o.Log.Info("stopping herdr-core and its programs")
	return StopCore(ctx, o.Core)
}
