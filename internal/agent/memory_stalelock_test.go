package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/memory"
)

// holdAdd points m.git.Bin at a wrapper whose first "add -A" in dir behaves like a git that is writing the index and
// does not stop on SIGTERM: it ignores SIGTERM, takes dir/.git/index.lock, and holds it until release exists; then it
// drops the lock and runs the real git add. A git killed meanwhile (SIGKILL after KillDelay) leaves the lock behind,
// as a real git killed mid-write does. It returns the started and release paths.
func holdAdd(t *testing.T, m *memManager, dir string) (started, release string) {
	t.Helper()
	tmp := t.TempDir()
	started, release, once := filepath.Join(tmp, "started"), filepath.Join(tmp, "release"), filepath.Join(tmp, "once")
	lock := filepath.Join(dir, ".git", "index.lock")
	script := "#!/bin/sh\n" +
		"case \" $* \" in *\" add -A \"*)\n" +
		"  if [ \"$PWD\" = '" + dir + "' ] && mkdir '" + once + "' 2>/dev/null; then\n" +
		"    trap '' TERM\n" +
		"    ( set -C; : > '" + lock + "' ) || exit 128\n" +
		"    : > '" + started + "'\n" +
		"    while [ ! -e '" + release + "' ]; do sleep 0.02; done\n" +
		"    rm -f '" + lock + "'\n" +
		"  fi;;\n" +
		"esac\n" +
		"exec '" + m.git.Bin + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(tmp, "git"), []byte(script), 0o700); err != nil { //nolint:gosec // test wrapper
		t.Fatal(err)
	}
	m.git.Bin = filepath.Join(tmp, "git")
	return started, release
}

func waitFile(t *testing.T, p string) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for {
		if _, err := os.Stat(p); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never appeared", p)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// SM-MEM-005: a checkpoint cancelled while git writes the index (a flush cancelled by a shutdown or a dropped
// connection) lets that git finish instead of killing it, stops before the next command, and leaves no index.lock:
// the next checkpoint succeeds at once. Before the fix git was signalled and, when it did not exit within KillDelay,
// killed, and every later checkpoint failed with "index.lock: File exists" (TestMemoryFlushStopsQuietlyOnCancel).
func TestCheckpointCancelDoesNotInterruptIndexWrite(t *testing.T) {
	a := memAgent(t)
	m := a.mem
	ctx := context.Background()
	inst, err := m.prepare(ctx, "spc_a", "implementor-backend", "ins_one")
	if err != nil {
		t.Fatal(err)
	}
	old := memory.KillDelay
	memory.KillDelay = 200 * time.Millisecond
	t.Cleanup(func() { memory.KillDelay = old })
	write(t, inst, "note.md", "one\n")
	started, release := holdAdd(t, m, inst)

	cctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- m.checkpointErr(cctx, "spc_a", "implementor-backend", "ins_one", "idle") }()
	waitFile(t, started)
	cancel()
	time.Sleep(4 * memory.KillDelay) // a killed git would be gone by now
	select {
	case err := <-done:
		t.Fatalf("the checkpoint returned (%v) while its git add still ran: the git was killed", err)
	default:
	}
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled checkpoint: %v, want context.Canceled", err)
	}
	if _, err := os.Lstat(filepath.Join(inst, ".git", "index.lock")); err == nil {
		t.Fatal("a cancelled checkpoint left .git/index.lock behind")
	}
	if js, _ := a.j.memory(ctx, "spc_a", "implementor-backend"); js.LastError != "" {
		t.Fatalf("a cancellation was recorded as an error: %q", js.LastError)
	}

	// The next checkpoint, right away (no stale-lock age to wait for), publishes the note.
	if err := m.checkpointErr(ctx, "spc_a", "implementor-backend", "ins_one", "idle"); err != nil {
		t.Fatalf("checkpoint after the cancellation: %v", err)
	}
	if out, err := m.git.Run(ctx, m.shared("spc_a", "implementor-backend"), nil, "show", "main:note.md"); err != nil || out != "one\n" {
		t.Fatalf("shared main has note.md = %q, %v", out, err)
	}
}

// SM-MEM-005: the backstop for a git that was killed anyway (its deadline): an index.lock is removed only when nothing
// can hold it. A young lock stays even with the instance between turns (a checkpoint fails and keeps it: only the age
// protects it then); an old one stays while the instance's run is in a turn (the agent may run git there); an old one
// of an instance between turns is removed and the checkpoint succeeds.
func TestCheckpointStaleIndexLockBackstop(t *testing.T) {
	e := newFFEnv(t)
	inst := e.checkout("ins_one")
	r := e.idleRun("ins_one") // between turns: the run does not protect the lock, only its age does
	lock := filepath.Join(inst, ".git", "index.lock")
	write(t, inst, "note.md", "one\n")
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	present := func() bool { _, err := os.Lstat(lock); return err == nil }
	checkpoint := func() error { return e.m.checkpointErr(e.ctx, ffSpace, ffRole, "ins_one", "idle") }

	if err := checkpoint(); err == nil || !strings.Contains(err.Error(), "index.lock") {
		t.Fatalf("a checkpoint through a young index.lock: %v", err)
	}
	if !present() {
		t.Fatal("a young index.lock was removed")
	}

	aged := time.Now().Add(-2 * staleLockAge)
	if err := os.Chtimes(lock, aged, aged); err != nil {
		t.Fatal(err)
	}
	r.Status = "working"
	if err := e.a.j.updateRun(e.ctx, r); err != nil {
		t.Fatal(err)
	}
	if err := checkpoint(); err == nil {
		t.Fatal("a checkpoint went through the index.lock of an instance in a turn")
	}
	if !present() {
		t.Fatal("the index.lock of an instance in a turn was removed")
	}

	r.Status = "idle"
	if err := e.a.j.updateRun(e.ctx, r); err != nil {
		t.Fatal(err)
	}
	if err := checkpoint(); err != nil {
		t.Fatalf("checkpoint after a stale lock: %v", err)
	}
	if present() {
		t.Fatal("the stale index.lock is still there")
	}
}

// SM-MEM-005: the backstop never follows a symlinked .git: an agent that points its checkout's .git at another
// repository's git dir cannot make the daemon remove that repository's index.lock, however old it is.
func TestCheckpointStaleIndexLockSymlinkedGit(t *testing.T) {
	a := memAgent(t)
	m := a.mem
	ctx := context.Background()
	inst, err := m.prepare(ctx, "spc_a", "implementor-backend", "ins_one")
	if err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "other.git")
	if err := os.MkdirAll(other, 0o700); err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(other, "index.lock")
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	aged := time.Now().Add(-2 * staleLockAge)
	if err := os.Chtimes(lock, aged, aged); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(inst, ".git")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, filepath.Join(inst, ".git")); err != nil {
		t.Fatal(err)
	}
	write(t, inst, "note.md", "one\n")

	if err := m.checkpointErr(ctx, "spc_a", "implementor-backend", "ins_one", "idle"); err == nil {
		t.Fatal("a checkpoint of a checkout with a symlinked .git went through")
	}
	m.clearStaleIndexLock(ctx, inst, "ins_one") // the backstop on its own refuses it too
	if _, err := os.Lstat(lock); err != nil {
		t.Fatalf("another repository's index.lock was removed through a symlinked .git: %v", err)
	}
}

// SM-MEM-005: the status read outside the collection lock never takes index.lock (GIT_OPTIONAL_LOCKS=0), so it
// neither blocks a checkpoint's git add nor holds a lock the stale-lock backstop could mistake for a dead one.
func TestInstanceStatusTakesNoIndexLock(t *testing.T) {
	a := memAgent(t)
	m := a.mem
	ctx := context.Background()
	inst, err := m.prepare(ctx, "spc_a", "implementor-backend", "ins_one")
	if err != nil {
		t.Fatal(err)
	}
	write(t, inst, "note.md", "one\n")
	tmp := t.TempDir()
	logf := filepath.Join(tmp, "log")
	script := "#!/bin/sh\necho \"locks=${GIT_OPTIONAL_LOCKS:-unset} $*\" >> '" + logf + "'\nexec '" + m.git.Bin + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(tmp, "git"), []byte(script), 0o700); err != nil { //nolint:gosec // test wrapper
		t.Fatal(err)
	}
	m.git.Bin = filepath.Join(tmp, "git")
	if n, _, ok := m.readInstanceStatus(ctx, inst, "", 0, false); !ok || n != 1 {
		t.Fatalf("status: %d changes, ok=%v", n, ok)
	}
	b, err := os.ReadFile(logf)
	if err != nil {
		t.Fatal(err)
	}
	seen := false
	for l := range strings.SplitSeq(string(b), "\n") {
		if strings.Contains(l, " status ") {
			seen = true
			if !strings.HasPrefix(l, "locks=0 ") {
				t.Fatalf("status ran without GIT_OPTIONAL_LOCKS=0: %s", l)
			}
		}
	}
	if !seen {
		t.Fatalf("no git status ran:\n%s", b)
	}
}

// SM-MEM-005: a run launch cancelled while prepare's git writes the index lets that git finish, stops before the next
// command and leaves no index.lock; the next prepare succeeds at once.
func TestPrepareCancelDoesNotInterruptIndexWrite(t *testing.T) {
	a := memAgent(t)
	m := a.mem
	ctx := context.Background()
	old := memory.KillDelay
	memory.KillDelay = 200 * time.Millisecond
	t.Cleanup(func() { memory.KillDelay = old })
	inst := m.instance("spc_a", "implementor-backend", "ins_one")
	started, release := holdAdd(t, m, inst) // the README's "add -A" of a first prepare

	cctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		_, err := m.prepare(cctx, "spc_a", "implementor-backend", "ins_one")
		done <- err
	}()
	waitFile(t, started)
	cancel()
	time.Sleep(4 * memory.KillDelay)
	select {
	case err := <-done:
		t.Fatalf("prepare returned (%v) while its git add still ran: the git was killed", err)
	default:
	}
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled prepare: %v, want context.Canceled", err)
	}
	if _, err := os.Lstat(filepath.Join(inst, ".git", "index.lock")); err == nil {
		t.Fatal("a cancelled prepare left .git/index.lock behind")
	}
	if _, err := m.prepare(ctx, "spc_a", "implementor-backend", "ins_one"); err != nil {
		t.Fatalf("prepare after the cancellation: %v", err)
	}
	// First-time setup is all-or-nothing: the cancelled prepare finished it (no stop check mid-setup), so the checkout
	// is on the shared main and a checkpoint works.
	shared := m.shared("spc_a", "implementor-backend")
	head, main := m.git.RevParse(ctx, inst, "HEAD"), m.git.RevParse(ctx, shared, "refs/heads/main")
	if head == "" || head != main {
		t.Fatalf("after a cancelled first-time setup HEAD=%q, shared main=%q", head, main)
	}
	write(t, inst, "note.md", "one\n")
	if err := m.checkpointErr(ctx, "spc_a", "implementor-backend", "ins_one", "idle"); err != nil {
		t.Fatalf("checkpoint after a cancelled first-time setup: %v", err)
	}
}

// SM-MEM-005: the fast-forward checks read the checkout's status without taking index.lock (GIT_OPTIONAL_LOCKS=0).
func TestFastForwardStatusTakesNoIndexLock(t *testing.T) {
	e := newFFEnv(t)
	inst := e.checkout("ins_one")
	tmp := t.TempDir()
	logf := filepath.Join(tmp, "log")
	script := "#!/bin/sh\necho \"locks=${GIT_OPTIONAL_LOCKS:-unset} $*\" >> '" + logf + "'\nexec '" + e.m.git.Bin + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(tmp, "git"), []byte(script), 0o700); err != nil { //nolint:gosec // test wrapper
		t.Fatal(err)
	}
	e.m.git.Bin = filepath.Join(tmp, "git")
	e.m.checkoutReason(e.ctx, e.m.shared(ffSpace, ffRole), inst)
	e.m.refresh(e.ctx, e.m.shared(ffSpace, ffRole), inst)
	b, err := os.ReadFile(logf)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for l := range strings.SplitSeq(string(b), "\n") {
		if strings.Contains(l, " status ") {
			n++
			if !strings.HasPrefix(l, "locks=0 ") {
				t.Fatalf("status ran without GIT_OPTIONAL_LOCKS=0: %s", l)
			}
		}
	}
	if n < 2 {
		t.Fatalf("expected a status from checkoutReason and from refresh, saw %d:\n%s", n, b)
	}
}

// gitContext drops the caller's cancellation but keeps its deadline, and never outlasts maxWait.
func TestGitContext(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	g, gc := gitContext(parent, time.Hour)
	defer gc()
	cancel()
	if g.Err() != nil {
		t.Fatalf("the caller's cancellation reached git's context: %v", g.Err())
	}
	if _, ok := g.Deadline(); !ok {
		t.Fatal("no deadline")
	}
	dctx, dcancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer dcancel()
	g2, gc2 := gitContext(dctx, time.Hour)
	defer gc2()
	select {
	case <-g2.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the caller's deadline did not end git's context")
	}
	g3, gc3 := gitContext(context.Background(), 50*time.Millisecond)
	defer gc3()
	select {
	case <-g3.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("maxWait did not end git's context")
	}
}
