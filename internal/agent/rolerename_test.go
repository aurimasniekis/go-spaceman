package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/aurimasniekis/go-spaceman/internal/harness"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/runner/runnertest"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// Role rename on the node (ADR-0093 §3.3, T-H3): the memory.rename command, the move of the role's memory folder, the
// deferral while a run of the role is active, crash recovery, duplicates, and the report until central acknowledges it.

const (
	rnSpace = "spc_rename00000000000000000000"
	rnID    = "rrn_rename00000000000000000001"
)

// rnAgent is a memory agent holding the lease of rnSpace at generation 1.
func rnAgent(t *testing.T) *Agent {
	t.Helper()
	a := memAgent(t)
	a.mem.base = context.Background()
	t.Cleanup(func() { a.drain(10 * time.Second) })
	a.leases[rnSpace] = leaseRow{SpaceID: rnSpace, Generation: 1, ExpiresAt: a.now().Add(time.Hour), Workdir: "rn"}
	return a
}

var rnSeq int

// rnCommand is a memory.rename command for rnID (a new command ID each call, like central's re-queued command).
func rnCommand(t *testing.T, from, to string) proto.Command {
	t.Helper()
	rnSeq++
	b, err := json.Marshal(proto.MemoryRename{RenameID: rnID, SpaceID: rnSpace, From: from, To: to})
	if err != nil {
		t.Fatal(err)
	}
	return proto.Command{CommandID: fmt.Sprintf("cmd_%026d", rnSeq), Kind: proto.CmdMemoryRename, SpaceID: rnSpace, Generation: 1, IdempotencyKey: "role-rename:" + rnID, Payload: b}
}

// rnWait waits until the journaled rename satisfies cond and returns it.
func rnWait(t *testing.T, a *Agent, what string, cond func(renameRow) bool) renameRow {
	t.Helper()
	var r renameRow
	waitUntil(t, what, func() bool {
		var found bool
		r, found, _ = a.j.roleRename(context.Background(), rnID)
		return found && cond(r)
	})
	return r
}

func (m *memManager) mainHead(ctx context.Context, spaceID, role string) string {
	return m.git.RevParse(ctx, m.shared(spaceID, role), "refs/heads/main")
}

// rnSeed gives role a collection with two instances: one with a published note central acknowledged, a later published
// commit central has not, a preserved conflict folder, and an edit left in a checkout (not checkpointed yet). It returns
// the acknowledged head.
func rnSeed(t *testing.T, a *Agent, role string) string {
	t.Helper()
	ctx := context.Background()
	m := a.mem
	one, err := m.prepare(ctx, rnSpace, role, "ins_one")
	if err != nil {
		t.Fatal(err)
	}
	write(t, one, "notes.md", "acked note\n")
	if err := m.checkpointErr(ctx, rnSpace, role, "ins_one", "test"); err != nil {
		t.Fatal(err)
	}
	acked := m.mainHead(ctx, rnSpace, role)
	write(t, one, "conflicts/ins-two-20261102T090000Z/README.md", "preserved\n")
	write(t, one, "later.md", "not acked yet\n")
	if err := m.checkpointErr(ctx, rnSpace, role, "ins_one", "test"); err != nil {
		t.Fatal(err)
	}
	two, err := m.prepare(ctx, rnSpace, role, "ins_two")
	if err != nil {
		t.Fatal(err)
	}
	write(t, two, "unsaved.md", "an edit no checkpoint saw\n")
	st, _ := a.j.memory(ctx, rnSpace, role)
	st.Acked, st.Retries, st.LastError, st.Conflicts, st.ConflictFolders = acked, 4, "error: role renamed", 1, []string{"ins-two-20261102T090000Z"}
	if err := a.j.putMemory(ctx, st); err != nil {
		t.Fatal(err)
	}
	// In-memory state of the old name that the move drops.
	m.mu.Lock()
	m.waiting[colKey(rnSpace, role)] = "msy_old"
	m.syncs[colKey(rnSpace, role)] = time.AfterFunc(time.Hour, func() {})
	m.timers[colKey(rnSpace, role)+"/ins_one"] = time.AfterFunc(time.Hour, func() {})
	m.mu.Unlock()
	return acked
}

func gitShow(t *testing.T, a *Agent, role, file string) string {
	t.Helper()
	out, err := a.mem.git.Run(context.Background(), a.mem.shared(rnSpace, role), nil, "show", "main:"+file)
	if err != nil {
		t.Fatalf("show %s in %s: %v", file, role, err)
	}
	return out
}

// SM-MEM-007: a rename with no run moves the folder, keeps every commit, the preserved conflict folder and the edit no
// checkpoint had seen, moves the sync state (backoff reset, acked kept) and drops the old name's in-memory state.
// Instance checkouts keep working under the new name.
func TestRoleRenameMovesMemory(t *testing.T) {
	a := rnAgent(t)
	ctx := context.Background()
	m := a.mem
	acked := rnSeed(t, a, "implementor")

	a.command(ctx, rnCommand(t, "implementor", "builder"))
	r := rnWait(t, a, "rename done", func(r renameRow) bool { return r.State == renameDone })
	if r.Result != proto.MemoryRenameOK || r.Acked {
		t.Fatalf("journaled outcome %+v", r)
	}
	if exists(filepath.Join(m.root, rnSpace, "implementor")) {
		t.Fatal("the old folder is still there")
	}
	for f, want := range map[string]string{"notes.md": "acked note\n", "later.md": "not acked yet\n", "unsaved.md": "an edit no checkpoint saw\n",
		"conflicts/ins-two-20261102T090000Z/README.md": "preserved\n"} {
		if got := gitShow(t, a, "builder", f); got != want {
			t.Fatalf("%s under the new name: %q", f, got)
		}
	}
	if c := m.collections(ctx); !slices.Equal(c, [][2]string{{rnSpace, "builder"}}) {
		t.Fatalf("collections %v", c)
	}
	st, _ := a.j.memory(ctx, rnSpace, "builder")
	if st.Acked != acked || st.Retries != 0 || st.LastError != "" || st.Conflicts != 1 || !slices.Equal(st.ConflictFolders, []string{"ins-two-20261102T090000Z"}) {
		t.Fatalf("sync state under the new name %+v", st)
	}
	if old, _ := a.j.memory(ctx, rnSpace, "implementor"); old.Acked != "" || old.Retries != 0 {
		t.Fatalf("sync state left under the old name %+v", old)
	}
	// The next sync bundles from the old acknowledged head: everything after it is pending under the new name.
	s := m.statusOf(ctx, rnSpace, "builder")
	if !s.Pending || s.Acked != acked || s.LocalCommits < 2 || s.Instances != 2 {
		t.Fatalf("status under the new name %+v", s)
	}
	m.mu.Lock()
	_, w := m.waiting[colKey(rnSpace, "implementor")]
	_, sy := m.syncs[colKey(rnSpace, "implementor")]
	_, tm := m.timers[colKey(rnSpace, "implementor")+"/ins_one"]
	m.mu.Unlock()
	if w || sy || tm {
		t.Fatalf("in-memory state of the old name kept: waiting %v sync %v timer %v", w, sy, tm)
	}
	// Both names are held from syncing until central acknowledges the ok.
	if !a.j.renameHeld(ctx, rnSpace, "builder") || !a.j.renameHeld(ctx, rnSpace, "implementor") {
		t.Fatal("a name of the open rename is not held")
	}
	// Checkouts still publish and refresh under the new name.
	two := m.instance(rnSpace, "builder", "ins_two")
	write(t, two, "after.md", "written after the move\n")
	if err := m.checkpointErr(ctx, rnSpace, "builder", "ins_two", "test"); err != nil {
		t.Fatal(err)
	}
	if got := gitShow(t, a, "builder", "after.md"); got != "written after the move\n" {
		t.Fatalf("publish after the move: %q", got)
	}
	one, err := m.prepare(ctx, rnSpace, "builder", "ins_one")
	if err != nil || read(t, one, "after.md") != "written after the move\n" {
		t.Fatalf("refresh after the move: %v", err)
	}
	// A checkpoint timer of the old name that fired anyway finds no checkout and writes nothing.
	if err := m.checkpointErr(ctx, rnSpace, "implementor", "ins_one", "idle"); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(m.root, rnSpace, "implementor")) {
		t.Fatal("a late checkpoint recreated the old folder")
	}

	// Central acknowledges the ok: the hold ends.
	a.roleRenamedAck(ctx, proto.MemoryRenamedAck{RenameID: rnID, Result: proto.MemoryRenameOK})
	if r, _, _ := a.j.roleRename(ctx, rnID); !r.Acked {
		t.Fatalf("ack not recorded %+v", r)
	}
	if a.j.renameHeld(ctx, rnSpace, "builder") || a.j.renameHeld(ctx, rnSpace, "implementor") {
		t.Fatal("still held after central acknowledged the ok")
	}
	stopTimers(m)
}

func stopTimers(m *memManager) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, t := range m.syncs {
		t.Stop()
	}
	for _, t := range m.timers {
		t.Stop()
	}
}

// A repeated memory.rename (the same command again, or central's re-queued one) answers ok again from the journal and
// moves nothing twice.
func TestRoleRenameDuplicateAnswersOK(t *testing.T) {
	a := rnAgent(t)
	ctx := context.Background()
	rnSeed(t, a, "implementor")
	c := rnCommand(t, "implementor", "builder")
	a.command(ctx, c)
	rnWait(t, a, "rename done", func(r renameRow) bool { return r.State == renameDone })
	a.roleRenamedAck(ctx, proto.MemoryRenamedAck{RenameID: rnID, Result: proto.MemoryRenameOK})
	head := a.mem.mainHead(ctx, rnSpace, "builder")
	// A leftover under the new name now must not be touched: the rename is done.
	for _, cmd := range []proto.Command{c, rnCommand(t, "implementor", "builder")} {
		a.command(ctx, cmd)
		r := rnWait(t, a, "ok to report again", func(r renameRow) bool { return !r.Acked })
		if r.State != renameDone || r.Result != proto.MemoryRenameOK {
			t.Fatalf("after a repeat %+v", r)
		}
		a.roleRenamedAck(ctx, proto.MemoryRenamedAck{RenameID: rnID, Result: proto.MemoryRenameOK})
	}
	if got := a.mem.mainHead(ctx, rnSpace, "builder"); got != head {
		t.Fatalf("a repeat changed the memory: %s → %s", head, got)
	}
	if exists(filepath.Join(a.mem.root, rnSpace, ".retained")) {
		t.Fatal("a repeat set the moved folder aside")
	}
	// A command reusing the rename ID for other names is refused.
	a.command(ctx, rnCommand(t, "implementor", "other"))
	if exists(filepath.Join(a.mem.root, rnSpace, "other")) {
		t.Fatal("moved by a command with other names")
	}
	stopTimers(a.mem)
}

// A run of either name active on the node defers the move (nothing changes); it moves once the run has ended.
func TestRoleRenameDeferredWhileRunActive(t *testing.T) {
	for _, role := range []string{"implementor", "builder"} {
		t.Run(role, func(t *testing.T) {
			a := rnAgent(t)
			ctx := context.Background()
			rnSeed(t, a, "implementor")
			run := runRow{RunID: "run_rename00000000000000000001", SpaceID: rnSpace, Generation: 1, Kind: "worker", Role: role, InstanceID: "ins_one",
				TerminalName: "r-x", Desired: "running", State: proto.RunRunning}
			if err := a.j.insertRun(ctx, run); err != nil {
				t.Fatal(err)
			}
			a.command(ctx, rnCommand(t, "implementor", "builder"))
			r := rnWait(t, a, "deferred", func(r renameRow) bool { return r.Result == proto.MemoryRenameDeferred })
			if r.State != renamePending || !strings.Contains(r.Message, run.RunID) {
				t.Fatalf("deferred rename %+v", r)
			}
			if !exists(a.mem.shared(rnSpace, "implementor")) || exists(filepath.Join(a.mem.root, rnSpace, "builder")) {
				t.Fatal("moved while a run was active")
			}
			// Still active: trying again changes nothing and does not report the same deferral again once acknowledged.
			a.roleRenamedAck(ctx, proto.MemoryRenamedAck{RenameID: rnID, Result: proto.MemoryRenameDeferred})
			a.retryRoleRenames(ctx, rnSpace)
			if r, _, _ := a.j.roleRename(ctx, rnID); !r.Acked || r.State != renamePending {
				t.Fatalf("a retry while still busy %+v", r)
			}
			run.State = proto.RunExited
			if err := a.j.updateRun(ctx, run); err != nil {
				t.Fatal(err)
			}
			a.retryRoleRenames(ctx, rnSpace) // what the run-ended path calls
			r = rnWait(t, a, "moved after the run ended", func(r renameRow) bool { return r.State == renameDone })
			if r.Result != proto.MemoryRenameOK || r.Acked || !exists(a.mem.shared(rnSpace, "builder")) {
				t.Fatalf("after the run ended %+v", r)
			}
			stopTimers(a.mem)
		})
	}
}

// A dream run in the space defers the move too: its workspace links the role's checkout under the old name.
func TestRoleRenameDeferredWhileDreamActive(t *testing.T) {
	a := rnAgent(t)
	ctx := context.Background()
	rnSeed(t, a, "implementor")
	if err := a.j.insertRun(ctx, runRow{RunID: "run_rename00000000000000000002", SpaceID: rnSpace, Generation: 1, Kind: "dreamer", Role: "dreamer",
		InstanceID: "ins_d", TerminalName: "r-d", State: proto.RunRunning}); err != nil {
		t.Fatal(err)
	}
	a.command(ctx, rnCommand(t, "implementor", "builder"))
	r := rnWait(t, a, "deferred", func(r renameRow) bool { return r.Result == proto.MemoryRenameDeferred })
	if !strings.Contains(r.Message, "dream run") || exists(filepath.Join(a.mem.root, rnSpace, "builder")) {
		t.Fatalf("dream: %+v", r)
	}
	stopTimers(a.mem)
}

// A crash after the folder was renamed, before the journal recorded it, is finished at start: the folder is not set
// aside as a leftover and the sync state moves.
func TestRoleRenameCrashMidMove(t *testing.T) {
	a := rnAgent(t)
	ctx := context.Background()
	acked := rnSeed(t, a, "implementor")
	if err := a.j.insertRoleRename(ctx, renameRow{ID: rnID, SpaceID: rnSpace, From: "implementor", To: "builder", State: renameMoving}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(a.mem.root, rnSpace)
	if err := os.Rename(filepath.Join(dir, "implementor"), filepath.Join(dir, "builder")); err != nil {
		t.Fatal(err)
	}
	a.retryRoleRenames(ctx, "") // agent start
	r, _, _ := a.j.roleRename(ctx, rnID)
	if r.State != renameDone || r.Result != proto.MemoryRenameOK {
		t.Fatalf("after the restart %+v", r)
	}
	if exists(filepath.Join(dir, ".retained")) || gitShow(t, a, "builder", "notes.md") != "acked note\n" {
		t.Fatal("the moved folder was set aside or lost")
	}
	if st, _ := a.j.memory(ctx, rnSpace, "builder"); st.Acked != acked || st.Retries != 0 {
		t.Fatalf("sync state %+v", st)
	}
	stopTimers(a.mem)
}

// A crash after the journal said moving but before the folder was renamed: the start renames it.
func TestRoleRenameCrashBeforeMove(t *testing.T) {
	a := rnAgent(t)
	ctx := context.Background()
	rnSeed(t, a, "implementor")
	if err := a.j.insertRoleRename(ctx, renameRow{ID: rnID, SpaceID: rnSpace, From: "implementor", To: "builder", State: renameMoving}); err != nil {
		t.Fatal(err)
	}
	a.retryRoleRenames(ctx, "")
	if r, _, _ := a.j.roleRename(ctx, rnID); r.State != renameDone || !exists(a.mem.shared(rnSpace, "builder")) || exists(filepath.Join(a.mem.root, rnSpace, "implementor")) {
		t.Fatalf("after the restart %+v", r)
	}
	stopTimers(a.mem)
}

// Nothing under either name: the rename is ok (the role never had memory on this node).
func TestRoleRenameNothingToMove(t *testing.T) {
	a := rnAgent(t)
	ctx := context.Background()
	a.command(ctx, rnCommand(t, "implementor", "builder"))
	r := rnWait(t, a, "rename done", func(r renameRow) bool { return r.State == renameDone })
	if r.Result != proto.MemoryRenameOK || exists(filepath.Join(a.mem.root, rnSpace, "builder")) {
		t.Fatalf("nothing to move %+v", r)
	}
}

// A folder already under the new name is a leftover: it is set aside under .retained, never merged, and its sync state
// is dropped; the renamed role's folder and state take the name.
func TestRoleRenameRetainsLeftover(t *testing.T) {
	for _, withFrom := range []bool{true, false} {
		t.Run(map[bool]string{true: "moved", false: "nothing to move"}[withFrom], func(t *testing.T) {
			a := rnAgent(t)
			ctx := context.Background()
			m := a.mem
			left, err := m.prepare(ctx, rnSpace, "builder", "ins_left")
			if err != nil {
				t.Fatal(err)
			}
			write(t, left, "leftover.md", "an old builder's note\n")
			if err := m.checkpointErr(ctx, rnSpace, "builder", "ins_left", "test"); err != nil {
				t.Fatal(err)
			}
			if err := a.j.putMemory(ctx, memRow{SpaceID: rnSpace, Role: "builder", Acked: "deadbeef", Retries: 7}); err != nil {
				t.Fatal(err)
			}
			var acked string
			if withFrom {
				acked = rnSeed(t, a, "implementor")
			}
			a.command(ctx, rnCommand(t, "implementor", "builder"))
			rnWait(t, a, "rename done", func(r renameRow) bool { return r.State == renameDone })
			kept := filepath.Join(m.root, rnSpace, ".retained", "rename-"+rnID+"-builder")
			if b, err := os.ReadFile(filepath.Join(kept, "instances", "ins_left", "leftover.md")); err != nil || string(b) != "an old builder's note\n" {
				t.Fatalf("leftover not retained: %q %v", b, err)
			}
			st, _ := a.j.memory(ctx, rnSpace, "builder")
			if st.Acked != acked || st.Retries != 0 {
				t.Fatalf("sync state %+v (want acked %q)", st, acked)
			}
			want := [][2]string{}
			if withFrom {
				want = [][2]string{{rnSpace, "builder"}}
				if _, err := m.git.Run(ctx, m.shared(rnSpace, "builder"), nil, "show", "main:leftover.md"); err == nil {
					t.Fatal("the leftover was merged into the renamed role")
				}
			}
			if c := m.collections(ctx); !slices.Equal(c, want) {
				t.Fatalf("collections %v, want %v (.retained is not one)", c, want)
			}
			if validMemoryKey(rnSpace, ".retained", "ins_x") {
				t.Fatal(".retained is a valid role key")
			}
			stopTimers(m)
		})
	}
}

// A move that fails is reported as error, stays journaled, and is tried again at the next start (not at a run's end).
func TestRoleRenameErrorRetriedAtStart(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	a := rnAgent(t)
	ctx := context.Background()
	rnSeed(t, a, "implementor")
	dir := filepath.Join(a.mem.root, rnSpace)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	a.command(ctx, rnCommand(t, "implementor", "builder"))
	r := rnWait(t, a, "failed", func(r renameRow) bool { return r.Result == proto.MemoryRenameError })
	if r.State != renameMoving {
		t.Fatalf("a failed rename move is journaled %q, want %q (the move was started)", r.State, renameMoving)
	}
	if !strings.Contains(r.Message, "move the folder") || !exists(a.mem.shared(rnSpace, "implementor")) {
		t.Fatalf("failed move %+v", r)
	}
	a.roleRenamedAck(ctx, proto.MemoryRenamedAck{RenameID: rnID, Result: proto.MemoryRenameError})
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	a.retryRoleRenames(ctx, rnSpace) // a run ended: a failed move waits for the start
	if r, _, _ := a.j.roleRename(ctx, rnID); r.State == renameDone {
		t.Fatal("a failed move was retried at a run's end")
	}
	a.retryRoleRenames(ctx, "") // agent start
	if r, _, _ := a.j.roleRename(ctx, rnID); r.State != renameDone || r.Result != proto.MemoryRenameOK || r.Acked {
		t.Fatalf("after the start %+v", r)
	}
	stopTimers(a.mem)
}

// A rename the node has not journaled is refused without a valid lease (central queues it again); a payload for another
// space is refused.
func TestRoleRenameNeedsLease(t *testing.T) {
	a := rnAgent(t)
	ctx := context.Background()
	c := rnCommand(t, "implementor", "builder")
	c.Generation = 2
	a.command(ctx, c)
	if _, found, _ := a.j.roleRename(ctx, rnID); found {
		t.Fatal("journaled without a lease")
	}
	c = rnCommand(t, "implementor", "builder")
	c.SpaceID = "spc_" + strings.Repeat("1", 26)
	a.command(ctx, c)
	if _, found, _ := a.j.roleRename(ctx, rnID); found {
		t.Fatal("journaled for another space")
	}
}

// An ack with an error (central does not know the rename) drops a rename that has not moved; an ack of an older outcome
// does not acknowledge the current one.
func TestRoleRenameAcks(t *testing.T) {
	a := rnAgent(t)
	ctx := context.Background()
	if err := a.j.insertRoleRename(ctx, renameRow{ID: rnID, SpaceID: rnSpace, From: "implementor", To: "builder", State: renamePending}); err != nil {
		t.Fatal(err)
	}
	if err := a.j.setRoleRenameResult(ctx, rnID, proto.MemoryRenameOK, ""); err != nil {
		t.Fatal(err)
	}
	a.roleRenamedAck(ctx, proto.MemoryRenamedAck{RenameID: rnID, Result: proto.MemoryRenameDeferred})
	if r, _, _ := a.j.roleRename(ctx, rnID); r.Acked {
		t.Fatal("an ack of an older outcome acknowledged the current one")
	}
	a.roleRenamedAck(ctx, proto.MemoryRenamedAck{RenameID: rnID, Result: proto.MemoryRenameOK, Error: "unknown rename"})
	r, _, _ := a.j.roleRename(ctx, rnID)
	if !r.Acked || r.State != renameDropped {
		t.Fatalf("refused rename %+v", r)
	}
	if a.j.renameHeld(ctx, rnSpace, "implementor") {
		t.Fatal("a dropped rename holds the name")
	}
	a.retryRoleRenames(ctx, "")
	if r, _, _ := a.j.roleRename(ctx, rnID); r.State != renameDropped {
		t.Fatalf("a dropped rename was tried again %+v", r)
	}
}

// rnCentral accepts the node, welcomes it at minor and forwards what it sends; send writes to the node.
type rnCentral struct {
	srv  *httptest.Server
	msgs chan proto.Envelope
	out  chan []byte
}

func newRNCentral(t *testing.T, minor int) *rnCentral {
	t.Helper()
	fc := &rnCentral{msgs: make(chan proto.Envelope, 256), out: make(chan []byte, 16)}
	fc.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{proto.Subprotocol}})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		conn.SetReadLimit(proto.MaxMessage)
		go func() {
			for {
				select {
				case b := <-fc.out:
					if conn.Write(r.Context(), websocket.MessageText, b) != nil {
						return
					}
				case <-r.Context().Done():
					return
				}
			}
		}()
		for {
			_, b, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			env, err := proto.Decode(b)
			if err != nil {
				return
			}
			fc.msgs <- env
			if env.Type == proto.TypeHello {
				fc.send(t, proto.TypeWelcome, proto.Welcome{NodeID: "nod_test", Minor: minor, HeartbeatInterval: time.Hour})
			}
		}
	}))
	t.Cleanup(fc.srv.Close)
	return fc
}

func (fc *rnCentral) send(t *testing.T, typ string, body any) {
	b, err := proto.Encode("msg_"+typ, typ, time.Now(), body)
	if err != nil {
		t.Error(err)
		return
	}
	fc.out <- b
}

// next decodes the next message of type typ into v, failing after a timeout.
func (fc *rnCentral) next(t *testing.T, typ string, v any) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case env := <-fc.msgs:
			if env.Type == typ {
				if err := env.Decode(v); err != nil {
					t.Fatal(err)
				}
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for %s", typ)
		}
	}
}

// Over a connection: the node advertises minor 14; a journaled outcome central has not acknowledged is sent again after
// the welcome; until the ack the new name does not sync; after it, the role syncs under the new name from the old
// acknowledged head.
func TestRoleRenameReportedUntilAcked(t *testing.T) {
	a := rnAgent(t)
	ctx := context.Background()
	acked := rnSeed(t, a, "implementor")
	stopTimers(a.mem)
	a.mem.waiting = map[string]string{}
	if err := a.j.insertRoleRename(ctx, renameRow{ID: rnID, SpaceID: rnSpace, From: "implementor", To: "builder", State: renamePending}); err != nil {
		t.Fatal(err)
	}
	a.retryRoleRenames(ctx, "") // moves; the report can't go out (not connected)
	a.o.Runner = runnertest.New()
	fc := newRNCentral(t, proto.MaxMinor)
	runAgent2(t, a, fc.srv.URL)
	var hello proto.Hello
	fc.next(t, proto.TypeHello, &hello)
	if hello.MaxMinor < proto.MinorRoleRename {
		t.Fatalf("the agent advertises minor %d, below %d", hello.MaxMinor, proto.MinorRoleRename)
	}
	var rep proto.MemoryRenamed
	fc.next(t, proto.TypeMemoryRenamed, &rep)
	if rep.RenameID != rnID || rep.SpaceID != rnSpace || rep.Result != proto.MemoryRenameOK {
		t.Fatalf("report %+v", rep)
	}
	// No sync of either name before the ack (the welcome's resume offered every collection).
	deadline := time.After(300 * time.Millisecond)
wait:
	for {
		select {
		case env := <-fc.msgs:
			if env.Type == proto.TypeMemorySync {
				t.Fatal("synced before central acknowledged the rename")
			}
		case <-deadline:
			break wait
		}
	}
	fc.send(t, proto.TypeMemoryRenamedAck, proto.MemoryRenamedAck{RenameID: rnID, Result: proto.MemoryRenameOK})
	var sy proto.MemorySync
	fc.next(t, proto.TypeMemorySync, &sy)
	if sy.SpaceID != rnSpace || sy.Role != "builder" || sy.Parent != acked {
		t.Fatalf("sync after the ack %+v (want parent %s)", sy, acked)
	}
	waitUntil(t, "ack journaled", func() bool { r, _, _ := a.j.roleRename(ctx, rnID); return r.Acked })
}

// runAgent2 runs the agent against a central at url until the test ends.
func runAgent2(t *testing.T, a *Agent, url string) {
	t.Helper()
	a.o.CentralURL, a.o.Credential = url, "spaceman_nd_test"
	a.o.BridgeSocket = filepath.Join(t.TempDir(), "b.sock")
	if a.o.ReconnectMax == 0 {
		a.o.ReconnectMax = 100 * time.Millisecond
	}
	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = a.Run(runCtx); close(done) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})
}

// A checkpoint of the old name that started before the move (it saw the checkout, then waited for the collection's
// lock) finds the checkout gone once it has the lock: it writes nothing and records no sync state under the old name.
func TestRoleRenameLateCheckpointWritesNothing(t *testing.T) {
	a := rnAgent(t)
	ctx := context.Background()
	m := a.mem
	rnSeed(t, a, "implementor")
	stopTimers(m)
	if err := a.j.putMemory(ctx, memRow{SpaceID: rnSpace, Role: "builder"}); err != nil {
		t.Fatal(err)
	}
	unlock := m.lock(colKey(rnSpace, "implementor"))
	errc := make(chan error, 1)
	go func() { errc <- m.checkpointErr(ctx, rnSpace, "implementor", "ins_one", "idle") }()
	time.Sleep(200 * time.Millisecond) // the checkpoint has seen the checkout and waits for the lock
	dir := filepath.Join(m.root, rnSpace)
	if err := os.Rename(filepath.Join(dir, "implementor"), filepath.Join(dir, "builder")); err != nil {
		t.Fatal(err)
	}
	if err := a.j.finishRoleRename(ctx, renameRow{ID: rnID, SpaceID: rnSpace, From: "implementor", To: "builder"}); err != nil {
		t.Fatal(err)
	}
	unlock()
	if err := <-errc; err != nil {
		t.Fatalf("late checkpoint: %v", err)
	}
	var n int
	if err := a.j.s.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_sync WHERE space_id = ? AND role = 'implementor'`, rnSpace).Scan(&n); err != nil || n != 0 {
		t.Fatalf("sync state written under the old name: %d %v", n, err)
	}
	if exists(filepath.Join(dir, "implementor")) {
		t.Fatal("the late checkpoint recreated the old folder")
	}
}

// The hello advertises the minor this agent implements, not whatever proto.MaxMinor becomes after a later central-side bump.
func TestAgentMaxMinorPinned(t *testing.T) {
	if agentMaxMinor != proto.MinorRecordingGone {
		t.Fatalf("agentMaxMinor %d, want %d (raise it with the code that speaks the new minor, never set it to proto.MaxMinor)", agentMaxMinor, proto.MinorRecordingGone)
	}
	if agentMaxMinor > proto.MaxMinor {
		t.Fatalf("agentMaxMinor %d above proto.MaxMinor %d", agentMaxMinor, proto.MaxMinor)
	}
}

// centralOnlyMinors lists protocol minors above agentMaxMinor that central speaks and this agent deliberately does not.
// Add a minor here, with the reason, only when the agent has no work for it; otherwise raise agentMaxMinor with the code.
// An empty list is the norm: a central bump without the agent bump (the 0.1.17 worktree-removal outage) must fail here.
var centralOnlyMinors = map[int]string{
	proto.MinorDiskUsage: "disk usage scanner (ADR-0121 T2) is not built yet; T2 raises agentMaxMinor and removes this entry",
}

// Every minor central accepts is either advertised by the agent or explicitly declared central-only.
func TestAgentMaxMinorCoversCentralMinors(t *testing.T) {
	for m := agentMaxMinor + 1; m <= proto.MaxMinor; m++ {
		if _, ok := centralOnlyMinors[m]; !ok {
			t.Errorf("proto.MaxMinor is %d but agentMaxMinor is %d: minor %d is neither advertised nor listed in centralOnlyMinors", proto.MaxMinor, agentMaxMinor, m)
		}
	}
	for m := range centralOnlyMinors {
		if m <= agentMaxMinor || m > proto.MaxMinor {
			t.Errorf("centralOnlyMinors lists %d, outside (agentMaxMinor %d, proto.MaxMinor %d]", m, agentMaxMinor, proto.MaxMinor)
		}
	}
}

// A launch of the old name of a pending or moving rename, or of a done one central has not acknowledged, is refused (it
// would create a fresh collection that strands edits); once acknowledged, or when dropped, the name is free.
func TestPrepareRefusesRenamedFrom(t *testing.T) {
	a := rnAgent(t)
	ctx := context.Background()
	defer func(w time.Duration) { renameAckWait = w }(renameAckWait)
	renameAckWait = 0
	for _, st := range []string{renamePending, renameMoving, "done-unacked", "done-acked", renameDropped} {
		state := strings.TrimSuffix(strings.TrimSuffix(st, "-unacked"), "-acked")
		if strings.HasPrefix(st, "done") {
			state = renameDone
		}
		id := "rrn_prep" + st
		if err := a.j.insertRoleRename(ctx, renameRow{ID: id, SpaceID: rnSpace, From: "from-" + st, To: "to-" + st, State: state}); err != nil {
			t.Fatal(err)
		}
		if st == "done-acked" {
			if err := a.j.setRoleRenameResult(ctx, id, proto.MemoryRenameOK, ""); err != nil {
				t.Fatal(err)
			}
			if err := a.j.ackRoleRename(ctx, id, proto.MemoryRenameOK, false); err != nil {
				t.Fatal(err)
			}
		}
		_, err := a.mem.prepare(ctx, rnSpace, "from-"+st, "ins_x")
		if st == "done-acked" || st == renameDropped {
			if err != nil {
				t.Fatalf("%s: prepare refused: %v", st, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), "being renamed") {
			t.Fatalf("%s: prepare of the old name: %v", st, err)
		}
		if exists(a.mem.shared(rnSpace, "from-"+st)) {
			t.Fatalf("%s: a collection was created under the old name", st)
		}
	}
	stopTimers(a.mem)
}

// A launch of a name held by a pending rename waits for the rename to be dropped (an admin close reaching the node)
// instead of failing at once.
func TestPrepareWaitsForPendingRename(t *testing.T) {
	a := rnAgent(t)
	ctx := context.Background()
	defer func(w time.Duration) { renameAckWait = w }(renameAckWait)
	renameAckWait = 5 * time.Second
	if err := a.j.insertRoleRename(ctx, renameRow{ID: "rrn_wait", SpaceID: rnSpace, From: "from-w", To: "to-w", State: renamePending}); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(100 * time.Millisecond)
		_, _ = a.j.closeRoleRename(ctx, "rrn_wait")
	}()
	if _, err := a.mem.prepare(ctx, rnSpace, "from-w", "ins_x"); err != nil {
		t.Fatalf("prepare did not wait for the drop: %v", err)
	}
	stopTimers(a.mem)
}

// rnMove journals a rename, moves it and takes central's ok acknowledgement.
func rnMove(t *testing.T, a *Agent, id, from, to string) {
	t.Helper()
	ctx := context.Background()
	r := renameRow{ID: id, SpaceID: rnSpace, From: from, To: to, State: renamePending}
	if err := a.j.insertRoleRename(ctx, r); err != nil {
		t.Fatal(err)
	}
	if res, msg := a.moveRoleMemory(ctx, r); res != proto.MemoryRenameOK {
		t.Fatalf("move %s->%s: %s %s", from, to, res, msg)
	}
	if err := a.j.ackRoleRename(ctx, id, proto.MemoryRenameOK, false); err != nil {
		t.Fatal(err)
	}
}

// A chain on one node (b->x, then a->b into the freed name) and a reused name: once central acknowledged a rename, the old
// name launches again; the new b has a's memory.
func TestPrepareAfterRenameChain(t *testing.T) {
	a := rnAgent(t)
	ctx := context.Background()
	for _, role := range []string{"a", "b"} {
		if _, err := a.mem.prepare(ctx, rnSpace, role, "ins_"+role); err != nil {
			t.Fatal(err)
		}
	}
	rnMove(t, a, "rrn_chain0000000000000000001", "b", "x")
	rnMove(t, a, "rrn_chain0000000000000000002", "a", "b")
	inst, err := a.mem.prepare(ctx, rnSpace, "b", "ins_new")
	if err != nil {
		t.Fatalf("prepare of the reused name b: %v", err)
	}
	if readme, _ := os.ReadFile(filepath.Join(inst, "README.md")); !strings.Contains(string(readme), "# a memory") {
		t.Fatalf("the new b does not hold a's memory: %q", readme)
	}
	if _, err := a.mem.prepare(ctx, rnSpace, "x", "ins_x"); err != nil {
		t.Fatalf("prepare of x: %v", err)
	}
	// a is free again and starts fresh.
	if _, err := a.mem.prepare(ctx, rnSpace, "a", "ins_a2"); err != nil {
		t.Fatalf("prepare of the freed name a: %v", err)
	}
	// x->y, acknowledged: x is reusable and starts a fresh collection.
	rnMove(t, a, "rrn_chain0000000000000000003", "x", "y")
	inst, err = a.mem.prepare(ctx, rnSpace, "x", "ins_x2")
	if err != nil {
		t.Fatalf("prepare of the reused name x: %v", err)
	}
	if readme, _ := os.ReadFile(filepath.Join(inst, "README.md")); !strings.Contains(string(readme), "# x memory") {
		t.Fatalf("the new x is not fresh: %q", readme)
	}
	stopTimers(a.mem)
}

// A run that starts while the move waits for the memory locks is still seen: the busy check runs with both locks held.
func TestRoleRenameBusyCheckedUnderLocks(t *testing.T) {
	a := rnAgent(t)
	ctx := context.Background()
	rnSeed(t, a, "implementor")
	r := renameRow{ID: rnID, SpaceID: rnSpace, From: "implementor", To: "builder", State: renamePending}
	if err := a.j.insertRoleRename(ctx, r); err != nil {
		t.Fatal(err)
	}
	unlock := a.mem.lock(colKey(rnSpace, "implementor")) // a launch preparing the old name holds this lock
	type res struct{ result, msg string }
	out := make(chan res, 1)
	go func() { x, y := a.moveRoleMemory(ctx, r); out <- res{x, y} }()
	time.Sleep(200 * time.Millisecond)
	run := runRow{RunID: "run_rename00000000000000000003", SpaceID: rnSpace, Generation: 1, Kind: "worker", Role: "implementor", InstanceID: "ins_one",
		TerminalName: "r-x", Desired: "running", State: proto.RunRunning}
	if err := a.j.insertRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	unlock()
	got := <-out
	if got.result != proto.MemoryRenameDeferred || !exists(a.mem.shared(rnSpace, "implementor")) {
		t.Fatalf("move %+v with a run that started while it waited for the locks", got)
	}
	stopTimers(a.mem)
}

// The hello advertises agentMaxMinor even when proto.MaxMinor is higher (a central-side bump this agent does not speak).
func TestHelloAdvertisesAgentMaxMinor(t *testing.T) {
	// Registered before runAgent2 so the restore runs after the agent has stopped (cleanups run last-in first-out).
	prev := helloMaxMinor
	t.Cleanup(func() { helloMaxMinor = prev })
	helloMaxMinor = proto.MaxMinor + 7 // a value proto.MaxMinor can never equal, so the hello's field names its source
	a := rnAgent(t)
	a.o.Runner = runnertest.New()
	fc := newRNCentral(t, proto.MaxMinor)
	runAgent2(t, a, fc.srv.URL)
	var hello proto.Hello
	fc.next(t, proto.TypeHello, &hello)
	if hello.MaxMinor != helloMaxMinor {
		t.Fatalf("hello advertises minor %d, want the agent's own %d (not proto.MaxMinor %d)", hello.MaxMinor, helloMaxMinor, proto.MaxMinor)
	}
}

// Central lifts its launch hold when it records the move, before the ack reaches the node: a launch of a new role reusing
// the old name that arrives first waits for the ack instead of starting without memory.
func TestPrepareWaitsForRenameAck(t *testing.T) {
	a := rnAgent(t)
	ctx := context.Background()
	if err := a.j.insertRoleRename(ctx, renameRow{ID: rnID, SpaceID: rnSpace, From: "old", To: "new", State: renameDone}); err != nil {
		t.Fatal(err)
	}
	if err := a.j.setRoleRenameResult(ctx, rnID, proto.MemoryRenameOK, ""); err != nil {
		t.Fatal(err)
	}
	acked := make(chan struct{})
	go func() {
		defer close(acked)
		time.Sleep(150 * time.Millisecond)
		a.roleRenamedAck(ctx, proto.MemoryRenamedAck{RenameID: rnID, Result: proto.MemoryRenameOK})
	}()
	_, err := a.mem.prepare(ctx, rnSpace, "old", "ins_new")
	<-acked // the ack goroutine is done before the timers stop and the test returns
	stopTimers(a.mem)
	if err != nil {
		t.Fatalf("prepare of the reused name did not wait for the ack: %v", err)
	}
}

// Releasing a space drops its journaled renames too: central closes an open rename when it relocates the space from its
// own copy (source unavailable), so a node that held one must not keep it for the space's return.
func TestForgetSpaceMemoryDropsRenames(t *testing.T) {
	a := rnAgent(t)
	ctx := context.Background()
	other := "spc_other0000000000000000000"
	for _, sp := range []string{rnSpace, other} {
		if err := a.j.insertRoleRename(ctx, renameRow{ID: "rrn_" + sp, SpaceID: sp, From: "a", To: "b", State: renamePending}); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.j.forgetSpaceMemory(ctx, rnSpace); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := a.j.roleRename(ctx, "rrn_"+rnSpace); found {
		t.Fatal("the released space's rename stayed journaled")
	}
	if a.j.renameHeld(ctx, rnSpace, "a") {
		t.Fatal("names still held after release")
	}
	if _, found, _ := a.j.roleRename(ctx, "rrn_"+other); !found {
		t.Fatal("another space's rename was dropped")
	}
}

// Every resume restates the memory folder (Claude Code does not keep the appended system text, Codex drops it on a
// resume), and one after a rename also says the old folder is gone (ADR-0093).
func TestResumeRestatesMemoryNote(t *testing.T) {
	a := rnAgent(t)
	ctx := context.Background()
	dir := "/m/space/builder/instances/ins"
	claude := func(resume bool) proto.LaunchPayload {
		return proto.LaunchPayload{Harness: harness.KindClaude, Role: "builder", Resume: resume, SystemText: "base", Prompt: "go"}
	}
	fresh := claude(false)
	a.addMemoryNote(ctx, rnSpace, dir, &fresh)
	if !strings.Contains(fresh.SystemText, dir) || fresh.Prompt != "go" {
		t.Fatalf("fresh start %+v", fresh)
	}
	res := claude(true)
	a.addMemoryNote(ctx, rnSpace, dir, &res)
	if !strings.HasPrefix(res.SystemText, "base") || !strings.Contains(res.SystemText, dir) || strings.Contains(res.SystemText, "renamed") {
		t.Fatalf("resume, never renamed: %q", res.SystemText)
	}
	cx := proto.LaunchPayload{Harness: harness.KindCodex, Role: "builder", Resume: true, SystemText: "base", Prompt: "go"}
	a.addMemoryNote(ctx, rnSpace, dir, &cx)
	if cx.SystemText != "base" || !strings.Contains(cx.Prompt, dir) || !strings.HasSuffix(cx.Prompt, "go") {
		t.Fatalf("codex resume: the note leads the prompt, the system text is untouched: %+v", cx)
	}
	// An unfinished rename adds no line; a finished one does.
	if err := a.j.insertRoleRename(ctx, renameRow{ID: rnID, SpaceID: rnSpace, From: "implementor", To: "builder", State: renameMoving}); err != nil {
		t.Fatal(err)
	}
	if _, ok := a.j.renamedFrom(ctx, rnSpace, "builder"); ok {
		t.Fatal("an unfinished rename is not a rename yet")
	}
	if err := a.j.setRoleRenameResult(ctx, rnID, proto.MemoryRenameOK, ""); err != nil {
		t.Fatal(err)
	}
	if err := a.j.setRoleRenameState(ctx, rnID, renameDone); err != nil {
		t.Fatal(err)
	}
	renamed := claude(true)
	a.addMemoryNote(ctx, rnSpace, dir, &renamed)
	want := "Your role was renamed from implementor; the old folder /m/space/implementor/instances/ins no longer exists. Write only to " + dir + "."
	if !strings.Contains(renamed.SystemText, dir) || !strings.Contains(renamed.SystemText, want) {
		t.Fatalf("resume after a rename: %q", renamed.SystemText)
	}
	other := proto.LaunchPayload{Harness: harness.KindClaude, Role: "implementor", Resume: true}
	a.addMemoryNote(ctx, rnSpace, "/m/space/implementor/instances/ins", &other)
	if strings.Contains(other.SystemText, "renamed") {
		t.Fatal("the old name was not renamed to")
	}
}

// A name reused after it was renamed away is not "renamed from" anything: only the newest finished rename involving the
// name counts, and only when it is a rename to it (ADR-0093).
func TestRenamedFromNewestRenameOnly(t *testing.T) {
	type step struct{ from, to string }
	cases := []struct {
		name  string
		steps []step
		role  string
		want  string
	}{
		{"a to b alone", []step{{"a", "b"}}, "b", "a"},
		{"a to b, b to c, new b", []step{{"a", "b"}, {"b", "c"}}, "b", ""},
		{"a to b, b to a, new b", []step{{"a", "b"}, {"b", "a"}}, "b", ""},
		{"a to b, b to a, a is the target", []step{{"a", "b"}, {"b", "a"}}, "a", "b"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := rnAgent(t)
			ctx := context.Background()
			for i, st := range c.steps {
				id := fmt.Sprintf("rrn_%d", i)
				if err := a.j.insertRoleRename(ctx, renameRow{ID: id, SpaceID: rnSpace, From: st.from, To: st.to, State: renameMoving}); err != nil {
					t.Fatal(err)
				}
				if err := a.j.setRoleRenameResult(ctx, id, proto.MemoryRenameOK, ""); err != nil {
					t.Fatal(err)
				}
				if err := a.j.setRoleRenameState(ctx, id, renameDone); err != nil {
					t.Fatal(err)
				}
				if err := a.j.s.W().TxNamed(ctx, "test.rename-at", func(tx *store.Tx) error {
					_, err := tx.SQL.ExecContext(ctx, `UPDATE role_renames SET created_at = ? WHERE rename_id = ?`, 1000+i, id)
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			got, ok := a.j.renamedFrom(ctx, rnSpace, c.role)
			if got != c.want || ok != (c.want != "") {
				t.Fatalf("renamedFrom(%q) = %q, %v; want %q", c.role, got, ok, c.want)
			}
		})
	}
}

// A Codex resume without a prompt gets no note: the note alone would start a turn nobody asked for.
func TestCodexResumeWithoutPromptGetsNoNote(t *testing.T) {
	a := rnAgent(t)
	p := proto.LaunchPayload{Harness: harness.KindCodex, Role: "builder", Resume: true, SystemText: "base"}
	a.addMemoryNote(context.Background(), rnSpace, "/m/space/builder/instances/ins", &p)
	if p.Prompt != "" || p.SystemText != "base" {
		t.Fatalf("empty-prompt codex resume was changed: %+v", p)
	}
}
