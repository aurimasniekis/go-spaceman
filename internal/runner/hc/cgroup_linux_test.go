package hc

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// holderPID is the holder the fake core names; no process has it.
const holderPID = 1 << 30

// lookup answers for the test process, the runner host here, with host, for holderPID with the last argument if given and
// for any other process, the core, with core. An empty group can't be read.
func lookup(host, core string, holder ...string) cgroupLookup {
	return func(pid int) (string, error) {
		g := core
		switch {
		case pid == os.Getpid():
			g = host
		case pid == holderPID && len(holder) > 0:
			g = holder[0]
		}
		if g == "" {
			return "", errors.New("unreadable")
		}
		return g, nil
	}
}

// argv answers for the test process with the command line own and for holderPID as a holder.
func argv(own ...string) argsLookup {
	return func(pid int) ([]string, error) {
		switch pid {
		case os.Getpid():
			return own, nil
		case holderPID:
			return []string{"herdr-core", "hold", "--socket", "/x"}, nil
		}
		return nil, os.ErrNotExist
	}
}

func TestRunHostWarnsAboutACoreOutsideItsCgroup(t *testing.T) {
	// Any unit name: only the two groups are compared.
	const own = "/system.slice/my-runner.service"
	const warning, unknown = "level=WARN msg=\"herdr-core runs outside", "can't check whether herdr-core runs"
	const holderWarning, holderUnknown = "level=WARN msg=\"the herdr-core holder", "can't check whether herdr-core's holder"
	const away = "/user.slice/session-3.scope"
	for name, tc := range map[string]struct {
		host, core, holder string // holder: its group; noHolder: the core names none
		holderPID          int
		warn, unknown      int
		hWarn, hUnknown    int
	}{
		"no holder, inside":      {host: own, core: own},
		"no holder, outside":     {host: own, core: away, warn: 2},
		"no holder, unreadable":  {host: own, unknown: 2},
		"own cgroup unknown":     {core: own, unknown: 2},
		"both inside":            {host: own, core: own, holder: own, holderPID: holderPID},
		"holder outside":         {host: own, core: own, holder: away, holderPID: holderPID, hWarn: 2},
		"both outside":           {host: own, core: away, holder: away, holderPID: holderPID, warn: 2, hWarn: 2},
		"holder unreadable":      {host: own, core: own, holderPID: holderPID, hUnknown: 2},
		"holder is no such here": {host: own, core: own, holder: away, holderPID: holderPID + 1, hUnknown: 2},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeHC(t)
			if tc.holderPID != 0 {
				f.set("holder", strconv.Itoa(tc.holderPID))
			}
			var log logBuffer
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() {
				done <- RunHost(ctx, HostOptions{Core: f.o, Version: "test", StartAfter: 50 * time.Millisecond, StopTimeout: 10 * time.Second,
					Log: slog.New(slog.NewTextHandler(&log, nil)), cgroup: lookup(tc.host, tc.core, tc.holder), args: argv("test")})
			}()
			said := func(msg string, n int) {
				t.Helper()
				for end := time.Now().Add(20 * time.Second); strings.Count(log.String(), msg) < n; time.Sleep(10 * time.Millisecond) {
					if time.Now().After(end) {
						t.Fatalf("%q not logged %d times:\n%s", msg, n, log.String())
					}
				}
			}
			said("herdr-core is running", 1)
			// The look at the holder asks the core: kill it only after the answer.
			eventually(t, "the holder is asked for", func() bool { return f.state("asked") != "" })
			first := f.state("pid")
			f.kill() // the check is made again for the core that comes back
			said("herdr-core is back", 1)
			cancel() // the host checks before it looks at ctx again
			if err := result(t, done); err != nil {
				t.Fatal(err)
			}
			if got := strings.Count(log.String(), warning); got != tc.warn {
				t.Errorf("%d warnings, want %d:\n%s", got, tc.warn, log.String())
			}
			if got := strings.Count(log.String(), unknown); got != tc.unknown {
				t.Errorf("%d times unknown, want %d:\n%s", got, tc.unknown, log.String())
			}
			if got := strings.Count(log.String(), holderWarning); got != tc.hWarn {
				t.Errorf("%d holder warnings, want %d:\n%s", got, tc.hWarn, log.String())
			}
			if got := strings.Count(log.String(), holderUnknown); got != tc.hUnknown {
				t.Errorf("%d times holder unknown, want %d:\n%s", got, tc.hUnknown, log.String())
			}
			// It only warns: one start for the first core, one after the crash, and the stop at the end.
			if f.state("pid") == first || strings.Count(f.state("calls"), "server stop") != 1 {
				t.Errorf("calls:\n%s", f.state("calls"))
			}
		})
	}
}

func TestCorePlacementProblem(t *testing.T) {
	f := newFakeHC(t)
	c, err := EnsureCore(context.Background(), f.o)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if pid, err := c.peerPID(); err != nil || strconv.Itoa(pid) != f.state("pid") {
		t.Fatalf("peer %d, %v; the core is %s", pid, err, f.state("pid"))
	}
	if g, err := procCgroup(os.Getpid()); err != nil || !strings.HasPrefix(g, "/") {
		t.Fatalf("own cgroup %q, %v", g, err)
	}
	if a, err := procArgs(os.Getpid()); err != nil || !slices.Equal(a, os.Args) {
		t.Fatalf("own command line %q, %v", a, err)
	}
	// The test process holds the lock, so it is the runner host; the core is its child in the same group.
	const own, away = "/r.service", "/user.scope"
	runnerHost := argv("spaceman-agent", "runner-host", "--config", "/etc/a.yaml")
	check := func(cgroup cgroupLookup, args argsLookup) string {
		return corePlacementProblem(f.o.Home, cgroup, args)(context.Background(), c)
	}
	if got := check(lookup(own, away), runnerHost); got != "" {
		t.Errorf("without a runner host: %q", got)
	}
	lock, err := LockCore(context.Background(), f.o.Home, CoreOwner{Owner: OwnerRunnerHost, Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Release() }()
	f.set("holder", strconv.Itoa(holderPID))
	for name, tc := range map[string]struct {
		cgroup cgroupLookup
		args   argsLookup
		want   string
	}{
		"both inside, core really": {cgroup: func(pid int) (string, error) {
			if pid == holderPID {
				pid = os.Getpid()
			}
			return procCgroup(pid)
		}},
		"core outside":      {cgroup: lookup(own, away, own), want: CoreOutsideMessage},
		"holder outside":    {cgroup: lookup(own, own, away), want: HolderOutsideMessage},
		"both outside":      {cgroup: lookup(own, away, away), want: CoreOutsideMessage},
		"core unreadable":   {cgroup: lookup(own, "", own)},
		"holder unreadable": {cgroup: lookup(own, own, "")},
		// The agent on a host, the runner host in a container: the lock names the runner host by its ID in the container,
		// and here that is another process, such as the host's init.
		"runner host in a container": {
			cgroup: lookup("/init.scope", "/system.slice/docker-0a.scope", "/system.slice/docker-0a.scope"),
			args:   argv("/sbin/init"),
		},
	} {
		if tc.args == nil {
			tc.args = runnerHost
		}
		if got := check(tc.cgroup, tc.args); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
	// The same with /proc's command lines: the lock's process was not started as a runner host.
	if got := check(lookup(own, away, away), procArgs); got != "" {
		t.Errorf("a lock owner that is no runner host: %q", got)
	}
}

// The holder's ID is the core's view of it: when the core's process can't be found here, as in another PID namespace, the
// ID names some other process or none, so it is not looked up even when a holder by that ID is here.
func TestHolderOutsideWithoutTheCoresProcess(t *testing.T) {
	f := newFakeHC(t)
	c, err := EnsureCore(context.Background(), f.o)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	f.set("holder", strconv.Itoa(holderPID))
	// Not a *net.UnixConn: peerPID can't ask the socket for its peer.
	c.conn = struct{ net.Conn }{c.conn}
	outside, _, _, err := holderOutside(context.Background(), c, os.Getpid(), lookup("/r.service", "/r.service", "/user.scope"),
		argv("spaceman-agent", "runner-host"))
	if outside || err == nil || !strings.Contains(err.Error(), "find the core's process") {
		t.Fatalf("outside %v, %v", outside, err)
	}
}
