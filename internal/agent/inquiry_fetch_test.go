package agent

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/runner/runnertest"
)

// newFetchEnv is an agent with the locked launch and the real fetch. The run is not launched yet.
func newFetchEnv(t *testing.T) (*inqEnv, *runnertest.Fake, string) {
	t.Helper()
	e := newInqEnv(t, map[string]string{"README.md": "first\n"})
	a, f, dir := inquiryAgent(t, "2.1.358", nil)
	a.pinSources, a.askInquiry = a.pinInquirySources, e.central
	e.a, e.run = a, ids.New(ids.Run)
	return e, f, dir
}

func (e *inqEnv) launch() {
	p := inquiryPayload()
	p.RunToken = bridgeToken
	launchInquiry(e.a, e.run, p)
}

func (e *inqEnv) copies() bool {
	_, err := os.Lstat(e.a.inquirySources(e.run))
	return err == nil
}

// silentGit is the address of a Git server that takes connections and never answers. Each connection is told.
func silentGit(t *testing.T) (string, <-chan struct{}) {
	t.Helper()
	l, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	came := make(chan struct{}, 8)
	var conns []net.Conn
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			conns = append(conns, c)
			came <- struct{}{}
		}
	}()
	t.Cleanup(func() {
		_ = l.Close()
		<-done
		for _, c := range conns {
			_ = c.Close()
		}
	})
	return "git://" + l.Addr().String() + "/app.git", came
}

// SM-INQ-010, SM-INQ-019: while a repository is slow to come, other launches of the space go on. A stop, the time limit and
// the end of the agent stop the fetch: no program starts, no copy is left and the run says one of the fixed texts.
func TestInquiryFetchIsEnded(t *testing.T) {
	limit := inquiryFetchLimit
	t.Cleanup(func() { inquiryFetchLimit = limit })
	for what, tc := range map[string]struct {
		limit  time.Duration
		end    func(e *inqEnv)
		state  string
		reason string
		err    string
	}{
		"a stop":           {limit, func(e *inqEnv) { e.a.stop(e.ctx, e.run, "interrupt", time.Second, "test") }, proto.RunExited, "stopped before start", ""},
		"the time limit":   {3 * time.Second, func(*inqEnv) {}, proto.RunFailed, "", proto.InquiryNoSource},
		"the agent's stop": {limit, func(e *inqEnv) { e.a.drain(10 * time.Second) }, proto.RunFailed, "", errRestartedBeforeStart},
	} {
		inquiryFetchLimit = tc.limit
		e, f, dir := newFetchEnv(t)
		url, came := silentGit(t)
		e.origin, e.pins[e.repo] = url, strings.Repeat("a", 40) // pinned, so the first connection is the fetch itself
		done := make(chan struct{})
		go func() { defer close(done); e.launch() }()
		select {
		case <-came:
		case <-done:
			t.Fatalf("%s: the launch ended before the fetch: %+v", what, getRun(t, e.a, e.run))
		case <-time.After(30 * time.Second):
			t.Fatalf("%s: no fetch", what)
		}
		if tc.limit == limit { // the fetch lasts until it is ended
			if !e.copies() {
				t.Errorf("%s: no copy during the fetch", what)
			}
			if l := e.a.guardLock(ccSpace); !l.TryLock() {
				t.Errorf("%s: the fetch holds the space's guard lock", what)
			} else {
				l.Unlock()
				ccLaunch(e.a, "run_w1")
				if r := getRun(t, e.a, "run_w1"); r.State != proto.RunRunning {
					t.Errorf("%s: a worker launched meanwhile is %s: %s", what, r.State, r.Error)
				}
			}
		}
		tc.end(e)
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Fatalf("%s: the fetch goes on", what)
		}
		e.a.drain(10 * time.Second)
		if r := getRun(t, e.a, e.run); r.State != tc.state || r.Reason != tc.reason || r.Error != tc.err || r.report(time.Now()).Error != tc.err {
			t.Errorf("%s: run %s, reason %q, error %q", what, r.State, r.Reason, r.Error)
		}
		if e.copies() {
			t.Errorf("%s: the copies are left", what)
		}
		noProgram(t, what, f, dir, e.run)
	}
}

// noProgram checks that no program was started for the run and that neither its secrets nor its folders are left.
func noProgram(t *testing.T, what string, f *runnertest.Fake, dir, run string) {
	t.Helper()
	for _, s := range f.Specs {
		if s.Name == RunName(run) {
			t.Errorf("%s: a program was started", what)
		}
	}
	if _, err := os.Lstat(filepath.Join(dir, "runs", run, SecretsFile)); err == nil {
		t.Errorf("%s: the secrets file is left", what)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "inquiries", "*")); len(left) != 0 {
		t.Errorf("%s: folders left: %v", what, left)
	}
}

// SM-INQ-010, SM-INQ-019: the copies are there while the program runs, where the last look before the start does not take
// them for a repository around its folders, and go with every way a run ends after its fetch.
func TestInquiryCopiesGoWithTheRun(t *testing.T) {
	// Fetched, and then the lock can't be established.
	e, f, dir := newFetchEnv(t)
	e.a.managedSettings = []string{filepath.Join(dir, "claude-bin")}
	e.launch()
	e.a.drain(10 * time.Second)
	if r := getRun(t, e.a, e.run); e.pins[e.repo] == "" || r.State != proto.RunFailed || r.Error != errInquiryLock || e.copies() {
		t.Errorf("no lock: pinned %q, run %s: %s, copies %v", e.pins[e.repo], r.State, r.Error, e.copies())
	}
	noProgram(t, "no lock", f, dir, e.run)

	// Stopped after the fetch, before the start.
	e, f, dir = newFetchEnv(t)
	e.a.pinSources = func(ctx context.Context, run, token string) error {
		err := e.a.pinInquirySources(ctx, run, token)
		if !e.copies() {
			t.Error("nothing was fetched")
		}
		e.a.stop(ctx, run, "interrupt", time.Second, "test")
		return err
	}
	e.launch()
	e.a.drain(10 * time.Second)
	if r := getRun(t, e.a, e.run); r.State != proto.RunExited || e.copies() {
		t.Errorf("stopped: run %s: %s, copies %v", r.State, r.Error, e.copies())
	}
	noProgram(t, "stopped", f, dir, e.run)

	// The program ran and exited, or the core lost it.
	for what, end := range map[string]func(e *inqEnv, f *runnertest.Fake, term string) error{
		"exited": func(e *inqEnv, f *runnertest.Fake, term string) error {
			f.Exit(term, 0, "exited")
			return e.a.reconcileRunner(e.ctx)
		},
		"lost": func(e *inqEnv, f *runnertest.Fake, term string) error {
			if err := f.Remove(e.ctx, term); err != nil {
				return err
			}
			return e.a.reconcileRunner(e.ctx)
		},
	} {
		e, f, _ := newFetchEnv(t)
		e.launch()
		r := getRun(t, e.a, e.run)
		if r.State != proto.RunRunning || !e.copies() {
			t.Fatalf("%s: run %s: %s, copies %v", what, r.State, r.Error, e.copies())
		}
		if err := end(e, f, r.TerminalID); err != nil {
			t.Fatal(err)
		}
		e.a.drain(10 * time.Second)
		if r := getRun(t, e.a, e.run); !ended(r.State) || e.copies() {
			t.Errorf("%s: run %s, copies %v", what, r.State, e.copies())
		}
	}

	// The agent died during the fetch: the next one finds the run without a program.
	for _, state := range []string{proto.RunPending, proto.RunStarting} {
		e, _, _ := newFetchEnv(t)
		if err := e.a.j.insertRun(e.ctx, runRow{RunID: e.run, SpaceID: ccSpace, Generation: 1, Kind: proto.KindInquiry, TerminalName: RunName(e.run),
			InstanceID: ids.New(ids.Instance), Desired: "running", State: proto.RunPending}); err != nil {
			t.Fatal(err)
		}
		r := getRun(t, e.a, e.run)
		r.State = state
		if err := e.a.j.updateRun(e.ctx, r); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(e.a.inquirySources(e.run), e.repo), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := e.a.reconcileRunner(e.ctx); err != nil {
			t.Fatal(err)
		}
		e.a.drain(10 * time.Second)
		r = getRun(t, e.a, e.run)
		if got := r.report(time.Now()).Error; !ended(r.State) || e.copies() || got != r.Error {
			t.Errorf("a crash while %s: run %s, error %q reported as %q, copies %v", state, r.State, r.Error, got, e.copies())
		}
	}
}
