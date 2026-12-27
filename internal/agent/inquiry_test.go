package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// SM-INQ-019: a dream that reads every role's transcripts reads none of an inquiry run, decided by the run's kind on this
// node: not under another role name, and not when the instance's folder lies where other instances have theirs.
func TestDreamReadsNoInquiryTranscript(t *testing.T) {
	e := newFFEnv(t)
	space := t.TempDir()
	transcript := func(instance string) {
		t.Helper()
		dir := filepath.Join(space, "instances", instance, "claude", "projects", "p")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "s.jsonl"), []byte("said by "+instance+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	insert := func(id, kind, role, instance string) {
		t.Helper()
		if err := e.a.j.insertRun(e.ctx, runRow{RunID: id, SpaceID: ffSpace, Generation: 1, Kind: kind, Role: role, Harness: "claude-code", InstanceID: instance,
			TerminalName: RunName(id), Desired: "running", State: proto.RunExited}); err != nil {
			t.Fatal(err)
		}
	}
	insert("run_w", "worker", "dev", "ins_worker")
	insert("run_i", proto.KindInquiry, proto.RoleInquiry, "ins_inquiry")
	insert("run_j", proto.KindInquiry, "dev", "ins_named")
	insert("run_k", "worker", "dev", "ins_mixed")
	insert("run_l", proto.KindInquiry, "dev", "ins_mixed")
	for _, i := range []string{"ins_worker", "ins_inquiry", "ins_named", "ins_mixed"} {
		transcript(i)
	}
	for _, roles := range [][]string{{"*"}, {proto.RoleInquiry, "dev"}} {
		spec := proto.DreamSpec{ConfigID: "dcfg-1", TranscriptRoles: roles, MaxFiles: 20, MaxBytes: 1 << 20}
		files, err := e.a.dreamEvidence(e.ctx, ffSpace, space, spec)
		if err != nil {
			t.Fatal(err)
		}
		if len(files) != 1 || !strings.Contains(files[0].abs, "ins_worker") {
			t.Errorf("roles %v: evidence %+v, want the worker's transcript only", roles, files)
		}
	}
}

// SM-INQ-004: the node passes on only the calls an inquiry run may make, and serves it none of its own tools.
func TestBridgeRefusesInquiryRuns(t *testing.T) {
	ctx := context.Background()
	a := restartableAgent(t, t.TempDir())
	a.welcomed, a.bridgeSince = true, time.Now().Add(-bridgeRestartWait)
	call := func(kind, tool string) bridgeResponse {
		t.Helper()
		id := ids.New(ids.Run)
		if err := a.j.insertRun(ctx, runRow{RunID: id, SpaceID: ids.New(ids.Space), Generation: 1, Kind: kind, TerminalName: RunName(id),
			InstanceID: ids.New(ids.Instance), Desired: "running", State: proto.RunRunning}); err != nil {
			t.Fatal(err)
		}
		if err := a.rememberRunToken(ctx, id, bridgeToken); err != nil {
			t.Fatal(err)
		}
		return a.bridgeCall(ctx, bridgeRequest{Run: id, Token: bridgeToken, Tool: tool})
	}
	for _, tool := range []string{"whoami", "ping", proto.ToolAttachmentSave, proto.ToolAttachmentUpload, "spaceman_inbox_add", "up__echo", "new_tool", ""} {
		if res := call(proto.KindInquiry, tool); res.OK || res.Code != "forbidden" {
			t.Errorf("%q: %+v, want forbidden", tool, res)
		}
	}
	for _, tool := range append(proto.InquiryTools(), proto.ToolCatalog) {
		if res := call(proto.KindInquiry, tool); res.Code != "unavailable" { // passed on; there is no central here
			t.Errorf("%s: %+v, want it passed on", tool, res)
		}
	}
	if res := call("worker", "whoami"); !res.OK {
		t.Errorf("a worker's whoami: %+v", res)
	}
}
