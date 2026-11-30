package agenttools

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/attachments"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/changefeed"
	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/human"
	"github.com/aurimasniekis/go-spaceman/internal/inbox"
	"github.com/aurimasniekis/go-spaceman/internal/keyring/keyringtest"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/queue"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/storetest"
)

// newUploadFx is newFx with the given per-upload limit and space quota.
func newUploadFx(t *testing.T, maxBytes, quota int64) *fx {
	t.Helper()
	clk := clock.NewFake(time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC))
	s := storetest.Open(t, storetest.WithClock(clk))
	kr := keyringtest.Load(t, s)
	aw, ch := audit.NewWriter(kr), changefeed.New(nil)
	att := attachments.New(s, attachments.NewLocal(t.TempDir()), aw, attachments.Options{MaxBytes: maxBytes, QuotaBytes: quota, Clock: clk})
	d := Deps{Inbox: inbox.New(s, aw, ch, att), Queue: queue.New(s, aw, ch), Attachments: att, Human: human.New(s, aw, ch, clk)}
	if err := s.W().TxNamed(context.Background(), "seed", func(tx *store.Tx) error {
		for _, q := range []string{
			`INSERT INTO nodes (id, name, state, created_at, created_by, updated_at) VALUES ('nod_1', 'n1', 'active', 0, 't', 0)`,
			`INSERT INTO spaces (id, slug, name, node_id, state, workdir, created_at, created_by, updated_at) VALUES ('spc_a', 'aaa', 'A', 'nod_1', 'active', 'a', 0, 't', 0)`,
		} {
			if _, err := tx.SQL.ExecContext(context.Background(), q); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	p := func(id, kind, role string) *fleet.RunPrincipal {
		return &fleet.RunPrincipal{RunID: id, SpaceID: "spc_a", Kind: kind, Role: role, InstanceID: "ins_" + id}
	}
	return &fx{t: t, ctx: context.Background(), r: New(d), d: d, ctrl: p("run_c", KindControl, "control"), wrk: p("run_w", KindWorker, "implementor"),
		diag: p("run_d", KindDiagnostic, "diagnostic")}
}

// stage sends body as the node would, in parts of at most chunk bytes, and returns the last acknowledgement.
func (f *fx) stage(p *fleet.RunPrincipal, id string, body []byte, chunk int) proto.AttachmentStageAck {
	f.t.Helper()
	sum := sha256.Sum256(body)
	var off int
	for {
		n := min(chunk, len(body)-off)
		st := proto.AttachmentStage{StageID: id, RunID: p.RunID, RunToken: "tok", Offset: int64(off), Size: int64(len(body)), Data: body[off : off+n]}
		off += n
		if off == len(body) {
			st.Final, st.SHA256 = true, hex.EncodeToString(sum[:])
		}
		ack := f.r.Stage(f.ctx, p, st)
		if ack.Error != "" || st.Final {
			return ack
		}
		if ack.Next != int64(off) {
			f.t.Fatalf("ack next %d after %d bytes", ack.Next, off)
		}
	}
}

func randomPNG(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	copy(b, "\x89PNG\r\n\x1a\n")
	return b
}

// ADR-0109: staged bytes become an attachment of the run's space only through the tool call, attributed to the run,
// with a sniffed type; the stage is used once and only by its run.
func TestUploadRecordsAStagedFile(t *testing.T) {
	f := newUploadFx(t, 4<<20, 64<<20)
	png := randomPNG(3<<20 + 5)
	if ack := f.stage(f.wrk, "stage_png1", png, 1<<20); !ack.Done || ack.Next != int64(len(png)) {
		t.Fatalf("final ack %+v", ack)
	}
	// Another run can't record this run's stage.
	code(t, f.call(f.ctrl, proto.ToolAttachmentUpload, map[string]any{"path": "shot.png", "stage": "stage_png1"}, nil), apperr.CodeNotFound)
	var out UploadedAttachment
	must(t, f.call(f.wrk, proto.ToolAttachmentUpload, map[string]any{"path": "out/shot.png", "content_type": "text/plain", "stage": "stage_png1"}, &out))
	if out.MIME != "image/png" || !out.Inline || out.Name != "shot.png" || out.Size != int64(len(png)) || out.SpaceID != "spc_a" ||
		out.UploadedBy != "run_w" || out.Reference != attachments.URIScheme+out.ID || !strings.Contains(out.Note, "24 hours") {
		t.Fatalf("uploaded %+v", out)
	}
	a, rc, err := f.d.Attachments.Open(f.ctx, "spc_a", out.ID)
	must(t, err)
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(got, png) || a.UploadedBy != "run_w" {
		t.Fatalf("stored %d of %d bytes, by %s", len(got), len(png), a.UploadedBy)
	}
	// Used once.
	code(t, f.call(f.wrk, proto.ToolAttachmentUpload, map[string]any{"path": "shot.png", "stage": "stage_png1"}, nil), apperr.CodeNotFound)

	// A display name and a hint where sniffing can't tell.
	if ack := f.stage(f.wrk, "stage_text1", []byte("# Report\n\nAll good.\n"), 1<<20); !ack.Done {
		t.Fatalf("text: %+v", ack)
	}
	must(t, f.call(f.wrk, proto.ToolAttachmentUpload, map[string]any{"path": "r.md", "name": "Weekly report.md", "content_type": "text/markdown", "stage": "stage_text1"}, &out))
	if out.Name != "Weekly report.md" || out.MIME != "text/markdown; charset=utf-8" || out.Inline {
		t.Fatalf("text upload %+v", out)
	}
}

type argsGate struct {
	mu   sync.Mutex
	seen []string
}

func (g *argsGate) Gate(_ context.Context, _ *fleet.RunPrincipal, op, _ string, args json.RawMessage) (func(error), error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if op == "spaceman.attachment_upload" {
		g.seen = append(g.seen, string(args))
	}
	return func(error) {}, nil
}

// ADR-0109 (review): an approval is bound to the run's own arguments, not the node's per-attempt stage, so a retry
// after an approval matches it; a stage is recorded at most once even by concurrent calls; a received but unrecorded
// stage does not hold one of the run's in-progress slots.
func TestUploadGateAndStageReuse(t *testing.T) {
	f := newUploadFx(t, 4<<20, 64<<20)
	g := &argsGate{}
	d := f.d
	d.Gate = g
	f.r = New(d)
	for _, id := range []string{"stage_gate1", "stage_gate2"} {
		if ack := f.stage(f.wrk, id, randomPNG(100), 1<<20); !ack.Done {
			t.Fatalf("%s: %+v", id, ack)
		}
		must(t, f.call(f.wrk, proto.ToolAttachmentUpload, map[string]any{"path": "a.png", "name": "a.png", "stage": id}, nil))
	}
	if len(g.seen) != 2 || g.seen[0] != g.seen[1] || strings.Contains(g.seen[0], "stage") || !strings.Contains(g.seen[0], "a.png") {
		t.Fatalf("gated arguments %q", g.seen)
	}

	// Received, never recorded: no slot held.
	for _, id := range []string{"stage_left1", "stage_left2"} {
		if ack := f.stage(f.wrk, id, randomPNG(100), 1<<20); !ack.Done {
			t.Fatalf("%s: %+v", id, ack)
		}
	}
	if ack := f.stage(f.wrk, "stage_next1", randomPNG(100), 1<<20); !ack.Done {
		t.Fatalf("after two unrecorded stages: %+v", ack)
	}
	// Concurrent records of one stage: exactly one attachment.
	var wg sync.WaitGroup
	var ok atomic.Int32
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if f.call(f.wrk, proto.ToolAttachmentUpload, map[string]any{"path": "a.png", "stage": "stage_next1"}, nil) == nil {
				ok.Add(1)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != 1 {
		t.Fatalf("%d records of one stage", ok.Load())
	}
}

// ADR-0109: a node agent from before minor 17 forwards the run's call without a stage; central says to upgrade it.
// The model-facing schema has no stage argument.
func TestUploadFromAnOlderNode(t *testing.T) {
	f := newUploadFx(t, 4<<20, 64<<20)
	err := f.call(f.wrk, proto.ToolAttachmentUpload, map[string]any{"path": "shot.png"}, nil)
	code(t, err, apperr.CodeUnavailable)
	if !strings.Contains(err.Error(), "upgrade the node agent") {
		t.Fatalf("got %v", err)
	}
	for _, tl := range f.r.Catalog(KindWorker) {
		if tl.Name == proto.ToolAttachmentUpload {
			if !strings.Contains(string(tl.InputSchema), "path") || strings.Contains(string(tl.InputSchema), "stage") {
				t.Fatalf("schema %s", tl.InputSchema)
			}
			return
		}
	}
	t.Fatal("workers do not have the upload tool")
}

// ADR-0109: the size limit and the quota refuse an upload at its first part; the quota is checked again when it is
// recorded; diagnostic runs may not upload; a wrong digest, a gap or a stalled stage ends the upload.
func TestUploadLimits(t *testing.T) {
	f := newUploadFx(t, 2<<20, 3<<20-1)
	ack := f.stage(f.wrk, "stage_big01", randomPNG(2<<20+1), 1<<20)
	if ack.Code != string(apperr.CodeInvalid) || !strings.Contains(ack.Error, "limited to") {
		t.Fatalf("oversize: %+v", ack)
	}
	if ack := f.stage(f.diag, "stage_diag1", randomPNG(10), 1<<20); ack.Code != string(apperr.CodeForbidden) {
		t.Fatalf("diagnostic run: %+v", ack)
	}
	code(t, f.call(f.diag, proto.ToolAttachmentUpload, map[string]any{"path": "x", "stage": "stage_diag1"}, nil), apperr.CodeForbidden)

	// Quota: two staged 1.5 MiB files fit the check at their first part, but only one can be recorded.
	a, b := randomPNG(3<<19), randomPNG(3<<19)
	if ack := f.stage(f.wrk, "stage_qa001", a, 1<<20); !ack.Done {
		t.Fatalf("a: %+v", ack)
	}
	if ack := f.stage(f.wrk, "stage_qb001", b, 1<<20); !ack.Done {
		t.Fatalf("b: %+v", ack)
	}
	must(t, f.call(f.wrk, proto.ToolAttachmentUpload, map[string]any{"path": "a.png", "stage": "stage_qa001"}, nil))
	err := f.call(f.wrk, proto.ToolAttachmentUpload, map[string]any{"path": "b.png", "stage": "stage_qb001"}, nil)
	code(t, err, apperr.CodePrecondition)
	if !strings.Contains(err.Error(), "quota") {
		t.Fatalf("got %v", err)
	}
	// Now the quota refuses at the first part, before the bytes are sent.
	if ack := f.r.Stage(f.ctx, f.wrk, proto.AttachmentStage{StageID: "stage_qc001", RunID: "run_w", RunToken: "tok", Size: 3 << 19, Data: []byte("x")}); ack.Code != string(apperr.CodePrecondition) {
		t.Fatalf("quota at the first part: %+v", ack)
	}

	// A wrong digest.
	body := randomPNG(1000)
	st := proto.AttachmentStage{StageID: "stage_sum01", RunID: "run_w", RunToken: "tok", Size: 1000, Data: body, Final: true, SHA256: strings.Repeat("0", 64)}
	if ack := f.r.Stage(f.ctx, f.wrk, st); ack.Code != string(apperr.CodeInvalid) || !strings.Contains(ack.Error, "do not match") {
		t.Fatalf("wrong digest: %+v", ack)
	}
	code(t, f.call(f.wrk, proto.ToolAttachmentUpload, map[string]any{"path": "x", "stage": "stage_sum01"}, nil), apperr.CodeNotFound)
	// A gap.
	st = proto.AttachmentStage{StageID: "stage_gap01", RunID: "run_w", RunToken: "tok", Size: 1000, Data: body[:10]}
	if ack := f.r.Stage(f.ctx, f.wrk, st); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	st.Offset, st.Data = 20, body[20:30]
	if ack := f.r.Stage(f.ctx, f.wrk, st); ack.Code != string(apperr.CodeInvalid) {
		t.Fatalf("gap: %+v", ack)
	}
	// Not received completely: the tool refuses.
	st = proto.AttachmentStage{StageID: "stage_half1", RunID: "run_w", RunToken: "tok", Size: 1000, Data: body[:10]}
	if ack := f.r.Stage(f.ctx, f.wrk, st); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	code(t, f.call(f.wrk, proto.ToolAttachmentUpload, map[string]any{"path": "x", "stage": "stage_half1"}, nil), apperr.CodePrecondition)
	// Malformed parts.
	for _, bad := range []proto.AttachmentStage{
		{StageID: "x", RunID: "run_w", RunToken: "tok", Size: 1},
		{StageID: "stage_bad01", RunID: "run_w", RunToken: "tok", Size: 1, Data: []byte("xy")},
		{StageID: "stage_bad02", RunID: "run_w", RunToken: "tok", Size: 1, Data: []byte("x"), Final: true},
	} {
		if ack := f.r.Stage(f.ctx, f.wrk, bad); ack.Code != string(apperr.CodeInvalid) {
			t.Fatalf("malformed %+v: %+v", bad, ack)
		}
	}
}

// ADR-0109: the per-run rate limit (files and bytes per window, stages in flight), and a stalled stage expires.
func TestUploadRateLimit(t *testing.T) {
	defer func(n int, b int64, w, idle time.Duration) {
		uploadMaxPerWindow, uploadMaxBytesPerWindow, uploadWindow, uploadIdle = n, b, w, idle
	}(uploadMaxPerWindow, uploadMaxBytesPerWindow, uploadWindow, uploadIdle)
	uploadMaxPerWindow, uploadMaxBytesPerWindow, uploadWindow = 3, 1<<20, time.Hour
	f := newUploadFx(t, 4<<20, 64<<20)
	for i := range 3 {
		id := "stage_rate" + string(rune('a'+i))
		if ack := f.stage(f.wrk, id, randomPNG(100), 1<<20); !ack.Done {
			t.Fatalf("upload %d: %+v", i, ack)
		}
		must(t, f.call(f.wrk, proto.ToolAttachmentUpload, map[string]any{"path": "x.png", "stage": id}, nil))
	}
	ack := f.stage(f.wrk, "stage_rated", randomPNG(100), 1<<20)
	if ack.Code != string(apperr.CodeRateLimited) || !strings.Contains(ack.Error, "wait before uploading more") {
		t.Fatalf("fourth upload: %+v", ack)
	}
	// Another run has its own budget, and bytes count too.
	if ack := f.stage(f.ctrl, "stage_ctrl1", randomPNG(1<<20+1), 1<<20); ack.Code != string(apperr.CodeRateLimited) {
		t.Fatalf("bytes over the window: %+v", ack)
	}
	if ack := f.stage(f.ctrl, "stage_ctrl2", randomPNG(1000), 1<<20); !ack.Done {
		t.Fatalf("control's own budget: %+v", ack)
	}

	// In flight: two open stages, a third waits.
	uploadMaxPerWindow, uploadMaxBytesPerWindow = 100, 1<<30
	g := newUploadFx(t, 4<<20, 64<<20)
	open := func(id string) proto.AttachmentStageAck {
		return g.r.Stage(g.ctx, g.wrk, proto.AttachmentStage{StageID: id, RunID: "run_w", RunToken: "tok", Size: 100, Data: []byte("x")})
	}
	if open("stage_open1").Error != "" || open("stage_open2").Error != "" {
		t.Fatal("open stages refused")
	}
	if ack := open("stage_open3"); ack.Code != string(apperr.CodeRateLimited) {
		t.Fatalf("third in flight: %+v", ack)
	}

	// A stalled stage expires and frees its slot.
	uploadIdle = 50 * time.Millisecond
	h := newUploadFx(t, 4<<20, 64<<20)
	st := proto.AttachmentStage{StageID: "stage_slow1", RunID: "run_w", RunToken: "tok", Size: 100, Data: []byte("x")}
	if ack := h.r.Stage(h.ctx, h.wrk, st); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		h.r.up.mu.Lock()
		n := len(h.r.up.stages)
		h.r.up.mu.Unlock()
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the stalled stage was not dropped")
		}
		time.Sleep(10 * time.Millisecond)
	}
	st.Offset, st.Data = 1, []byte("y")
	if ack := h.r.Stage(h.ctx, h.wrk, st); ack.Code != string(apperr.CodeNotFound) || !strings.Contains(ack.Error, "expired") {
		t.Fatalf("part after expiry: %+v", ack)
	}
}

// ADR-0109: the rate window slides: uploads older than the window stop counting, for files and for bytes.
func TestUploadRateWindowExpires(t *testing.T) {
	defer func(n int, b int64, w time.Duration) {
		uploadMaxPerWindow, uploadMaxBytesPerWindow, uploadWindow = n, b, w
	}(
		uploadMaxPerWindow, uploadMaxBytesPerWindow, uploadWindow)
	uploadMaxPerWindow, uploadMaxBytesPerWindow, uploadWindow = 2, 100, time.Minute
	u := &uploads{stages: map[string]*uploadStage{}, recent: map[string][]uploadEvent{}}
	t0 := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)
	must(t, u.admit("run_w", 40, t0))
	must(t, u.admit("run_w", 40, t0.Add(10*time.Second)))
	code(t, u.admit("run_w", 1, t0.Add(30*time.Second)), apperr.CodeRateLimited) // two files in the window
	code(t, u.admit("run_w", 1, t0.Add(59*time.Second)), apperr.CodeRateLimited)
	must(t, u.admit("run_w", 40, t0.Add(time.Minute))) // the first has left the window
	code(t, u.admit("run_w", 1, t0.Add(65*time.Second)), apperr.CodeRateLimited)
	// Bytes: 40 (t0+10s, still counted) + 40 leaves 20; 21 more is over.
	u = &uploads{stages: map[string]*uploadStage{}, recent: map[string][]uploadEvent{}}
	uploadMaxPerWindow = 10
	must(t, u.admit("run_w", 80, t0))
	code(t, u.admit("run_w", 21, t0.Add(time.Second)), apperr.CodeRateLimited)
	must(t, u.admit("run_w", 100, t0.Add(time.Minute)))
	if len(u.recent["run_w"]) != 1 {
		t.Fatalf("old events kept: %+v", u.recent["run_w"])
	}
}

// ADR-0109: recording the same stage twice at once records it once; the other call finds it gone.
func TestUploadStageIsTakenOnceConcurrently(t *testing.T) {
	f := newUploadFx(t, 4<<20, 64<<20)
	if ack := f.stage(f.wrk, "stage_once1", randomPNG(1000), 1<<20); !ack.Done {
		t.Fatalf("stage: %+v", ack)
	}
	const n = 8
	// Hold every take after it found the stage and before it checks it, so all of them hold the stage at once and only
	// the taken flag lets exactly one through (deterministic, not a race to be lucky in).
	var arrived sync.WaitGroup
	arrived.Add(n)
	uploadTakeLooked = func() {
		arrived.Done()
		arrived.Wait()
	}
	defer func() { uploadTakeLooked = nil }()
	errs := make(chan error, n)
	start := make(chan struct{})
	for range n {
		go func() {
			<-start
			b, _ := json.Marshal(map[string]any{"path": "x.png", "stage": "stage_once1"})
			_, err := f.r.Dispatch(f.ctx, f.wrk, proto.ToolAttachmentUpload, b)
			errs <- err
		}()
	}
	close(start)
	ok := 0
	for range n {
		if err := <-errs; err == nil {
			ok++
		} else if apperr.CodeOf(err) != apperr.CodeNotFound {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if ok != 1 {
		t.Fatalf("%d calls recorded the stage, want exactly 1", ok)
	}
}
