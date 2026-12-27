package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

const (
	discardSpace = "spc_0000000000000000000000dsc"
	discardReloc = "rlc_00000000000000000000000001"
	otherReloc   = "rlc_00000000000000000000000002"
	discardDir   = "dsc"
)

type discardEnv struct {
	a                   *Agent
	space, mem, autoMem string
}

func newDiscardEnv(t *testing.T) *discardEnv {
	t.Helper()
	a := rnAgent(t)
	return &discardEnv{a: a, space: a.spaceDir(discardDir), mem: filepath.Join(a.mem.root, discardSpace),
		autoMem: filepath.Join(a.o.DataDir, "automemory", discardSpace)}
}

func (e *discardEnv) older(t *testing.T) {
	t.Helper()
	for _, d := range []string{e.space, e.mem, e.autoMem} {
		writeFile(t, filepath.Join(d, "old", "work.txt"), "only copy\n")
	}
}

func (e *discardEnv) prepare(t *testing.T, id string) *proto.PrepareResult {
	t.Helper()
	res, err := e.a.relocPrepare(context.Background(), nil, discardSpace, proto.RelocatePreparePayload{RelocationID: id, Workdir: discardDir})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func (e *discardEnv) release(t *testing.T, id, action string) *proto.ReleaseResult {
	t.Helper()
	res, err := e.a.relocRelease(context.Background(), discardSpace, proto.RelocateReleasePayload{RelocationID: id, Workdir: discardDir, Action: action})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func has(path string) bool { _, err := os.Lstat(path); return err == nil }

// A discard removes only what the prepare of its own relocation put on the node, and nothing when that can't be told.
// Central before v0.1.34 sends the older action, which means the same.
func TestDiscardRemovesOnlyWhatItsRelocationPrepared(t *testing.T) {
	for _, action := range []string{proto.ReleaseDiscardPrepared, proto.ReleaseDiscard} {
		for name, tc := range map[string]struct {
			setup func(t *testing.T, e *discardEnv)
			gone  bool // the space's folder and memory are removed
			kept  int
		}{
			"the prepare never arrived, an older folder is there": {setup: func(t *testing.T, e *discardEnv) { e.older(t) }, kept: 2},
			"nothing is there":    {setup: func(*testing.T, *discardEnv) {}, gone: true},
			"prepared":            {setup: func(t *testing.T, e *discardEnv) { e.prepare(t, discardReloc) }, gone: true},
			"prepared by another": {setup: func(t *testing.T, e *discardEnv) { e.prepare(t, otherReloc) }, kept: 2},
			"prepared, then leased": {setup: func(t *testing.T, e *discardEnv) {
				e.prepare(t, discardReloc)
				e.a.forgetPrepared(discardSpace, discardDir)
			}, kept: 2},
			"prepared twice": {setup: func(t *testing.T, e *discardEnv) {
				e.prepare(t, discardReloc)
				writeFile(t, filepath.Join(e.space, "left.txt"), "first attempt\n")
				if res := e.prepare(t, discardReloc); len(res.MovedAside) != 0 || has(filepath.Join(e.space, "left.txt")) {
					t.Fatalf("the second attempt did not start over: %+v", res)
				}
			}, gone: true},
		} {
			t.Run(action+"/"+name, func(t *testing.T) {
				e := newDiscardEnv(t)
				tc.setup(t, e)
				res := e.release(t, discardReloc, action)
				if has(e.space) == tc.gone || has(e.mem) == tc.gone || len(res.Kept) != tc.kept {
					t.Fatalf("space %v memory %v kept %v", has(e.space), has(e.mem), res.Kept)
				}
			})
		}
	}
}

// An older folder that the prepare moved aside, and the auto memory, which no prepare writes, outlast the discard.
func TestDiscardKeepsOlderFolders(t *testing.T) {
	e := newDiscardEnv(t)
	e.older(t)
	moved := e.prepare(t, discardReloc).MovedAside
	e.release(t, discardReloc, proto.ReleaseDiscardPrepared)
	if len(moved) != 2 || has(e.space) || has(e.mem) {
		t.Fatalf("moved aside %v, space %v memory %v", moved, has(e.space), has(e.mem))
	}
	for _, m := range moved {
		if !has(filepath.Join(e.a.o.DataDir, "retained", m, "old", "work.txt")) {
			t.Fatalf("%s lost its work", m)
		}
	}
	if !has(filepath.Join(e.autoMem, "old", "work.txt")) {
		t.Fatal("the discard deleted auto memory")
	}
}

// A discard waits for the steps of the space that arrived before it and stops the prepare it undoes; a later step waits
// for the discard.
func TestDiscardStopsItsPrepare(t *testing.T) {
	a := rnAgent(t)
	cmd := func(id, kind string, payload any) proto.Command {
		b, _ := json.Marshal(payload)
		return proto.Command{CommandID: id, Kind: kind, SpaceID: discardSpace, Payload: b}
	}
	turn := func(c proto.Command) (context.Context, func(), func()) {
		a.reloc.mu.Lock()
		defer a.reloc.mu.Unlock()
		return a.relocTurn(context.Background(), c)
	}
	pctx, pwait, pdone := turn(cmd("cmd_1", proto.CmdRelocatePrepare, proto.RelocatePreparePayload{RelocationID: discardReloc}))
	pwait()
	_, dwait, ddone := turn(cmd("cmd_2", proto.CmdRelocateRelease, proto.RelocateReleasePayload{RelocationID: discardReloc, Action: proto.ReleaseDiscardPrepared}))
	nctx, nwait, ndone := turn(cmd("cmd_3", proto.CmdRelocatePrepare, proto.RelocatePreparePayload{RelocationID: otherReloc}))
	if pctx.Err() == nil || nctx.Err() != nil {
		t.Fatalf("prepare %v, the next relocation's %v", pctx.Err(), nctx.Err())
	}
	var order []string
	ended := make(chan struct{})
	go func() { nwait(); order = append(order, "next"); ndone(); close(ended) }()
	discarded := make(chan struct{})
	go func() { dwait(); close(discarded) }()
	select {
	case <-discarded:
		t.Fatal("the discard ran beside its prepare")
	case <-time.After(50 * time.Millisecond):
	}
	pdone()
	<-discarded
	order = append(order, "discard")
	ddone()
	<-ended
	if !slices.Equal(order, []string{"discard", "next"}) {
		t.Fatalf("order %v", order)
	}
	if len(a.reloc.last) != 0 || len(a.reloc.prepare) != 0 {
		t.Fatalf("left over: %v %v", a.reloc.last, a.reloc.prepare)
	}
}

// A step that is delivered again without an outcome here ran when the agent stopped: it runs again. With an outcome it does
// not.
func TestInterruptedRelocationStepRunsAgain(t *testing.T) {
	e := newDiscardEnv(t)
	ctx := context.Background()
	body, _ := json.Marshal(proto.RelocatePreparePayload{RelocationID: discardReloc, Workdir: discardDir})
	c := proto.Command{CommandID: "cmd_1", Kind: proto.CmdRelocatePrepare, SpaceID: discardSpace, Payload: body}
	left := filepath.Join(e.space, "left.txt")
	for i := range 2 {
		e.a.handleRelocation(ctx, c, false)
		e.a.bg.Wait()
		if rep, ok := e.a.j.relocationResult(ctx, "cmd_1"); !ok || !rep.OK {
			t.Fatalf("round %d: %v %+v", i, ok, rep)
		}
		if i == 1 && !has(left) {
			t.Fatal("a finished step ran again")
		}
		writeFile(t, left, "x\n")
	}
}

// Deleting a retained copy touches nothing else: the space may be back on this node by then. A copy that was never
// (completely) moved aside is deleted where it is, except what another relocation is preparing there.
func TestReleaseDeleteOfRetainedCopy(t *testing.T) {
	e := newDiscardEnv(t)
	e.older(t)
	res := e.release(t, discardReloc, proto.ReleaseRetain)
	copied := filepath.Join(e.a.o.DataDir, "retained", res.RetainedAs)
	if !has(filepath.Join(copied, "space", "old", "work.txt")) || has(e.space) {
		t.Fatal("setup: not retained")
	}
	e.older(t) // the space came back
	e.a.mu.Lock()
	e.a.leases[discardSpace] = leaseRow{SpaceID: discardSpace, Workdir: discardDir}
	e.a.mu.Unlock()
	e.release(t, discardReloc, proto.ReleaseDelete)
	if has(copied) {
		t.Fatal("the retained copy is still there")
	}
	for _, d := range []string{e.space, e.mem, e.autoMem} {
		if !has(filepath.Join(d, "old", "work.txt")) {
			t.Fatalf("%s was deleted with the retained copy", d)
		}
	}

	e = newDiscardEnv(t)
	e.older(t)
	e.release(t, discardReloc, proto.ReleaseDelete)
	if has(e.space) || has(e.mem) || has(e.autoMem) {
		t.Fatal("the source folder was not deleted")
	}
	e.prepare(t, otherReloc)
	e.release(t, discardReloc, proto.ReleaseDelete)
	if !has(e.space) || !has(e.mem) {
		t.Fatal("deleted what another relocation prepared")
	}
}
