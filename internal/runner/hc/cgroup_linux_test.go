package hc

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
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

// lookup answers for the test process, the runner host here, with host and for any other process, the core, with core.
// An empty group can't be read.
func lookup(host, core string) cgroupLookup {
	return func(pid int) (string, error) {
		g := core
		if pid == os.Getpid() {
			g = host
		}
		if g == "" {
			return "", errors.New("unreadable")
		}
		return g, nil
	}
}

func TestRunHostWarnsAboutACoreOutsideItsCgroup(t *testing.T) {
	// Any unit name: only the two groups are compared.
	const own = "/system.slice/my-runner.service"
	const warning, unknown = "level=WARN msg=\"herdr-core runs outside", "can't check whether herdr-core runs"
	for name, tc := range map[string]struct {
		host, core    string
		warn, unknown int
	}{
		"inside":             {host: own, core: own},
		"outside":            {host: own, core: "/user.slice/session-3.scope", warn: 2},
		"core unreadable":    {host: own, unknown: 2},
		"own cgroup unknown": {core: own, unknown: 2},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeHC(t)
			var log logBuffer
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() {
				done <- RunHost(ctx, HostOptions{Core: f.o, Version: "test", StartAfter: 50 * time.Millisecond, StopTimeout: 10 * time.Second,
					Log: slog.New(slog.NewTextHandler(&log, nil)), cgroup: lookup(tc.host, tc.core)})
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
	// The test process holds the lock, so it is the runner host; the core is its child in the same group.
	outside := corePlacementProblem(f.o.Home, lookup("/r.service", "/user.scope"))
	if got := outside(c); got != "" {
		t.Errorf("without a runner host: %q", got)
	}
	lock, err := LockCore(context.Background(), f.o.Home, CoreOwner{Owner: OwnerRunnerHost, Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Release() }()
	for name, tc := range map[string]struct {
		check func(*Client) string
		want  string
	}{
		"inside, really": {check: CorePlacementProblem(f.o.Home)},
		"outside":        {check: outside, want: CoreOutsideMessage},
		"unreadable":     {check: corePlacementProblem(f.o.Home, lookup("/r.service", ""))},
	} {
		if got := tc.check(c); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}
