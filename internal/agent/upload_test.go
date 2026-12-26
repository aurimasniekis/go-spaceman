package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// stagedFake is central as an upload sees it: it collects parts in order, checks offsets and the final SHA-256, and
// records the forwarded tool call.
type stagedFake struct {
	mu     sync.Mutex
	parts  int
	got    []byte
	sum    string
	call   map[string]any
	answer func(st proto.AttachmentStage) *proto.AttachmentStageAck // optional override
}

func (c *stagedFake) part(_ context.Context, st proto.AttachmentStage) proto.AttachmentStageAck {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.parts++
	if c.answer != nil {
		if ack := c.answer(st); ack != nil {
			return *ack
		}
	}
	if err := st.Validate(); err != nil || st.Offset != int64(len(c.got)) {
		return proto.AttachmentStageAck{StageID: st.StageID, Error: "bad part", Code: "invalid"}
	}
	c.got = append(c.got, st.Data...)
	ack := proto.AttachmentStageAck{StageID: st.StageID, Next: int64(len(c.got))}
	if st.Final {
		s := sha256.Sum256(c.got)
		if hex.EncodeToString(s[:]) != st.SHA256 || int64(len(c.got)) != st.Size {
			return proto.AttachmentStageAck{StageID: st.StageID, Error: "mismatch", Code: "invalid"}
		}
		c.sum, ack.Done = st.SHA256, true
	}
	return ack
}

func (c *stagedFake) record(_ context.Context, req bridgeRequest) bridgeResponse {
	c.mu.Lock()
	defer c.mu.Unlock()
	_ = json.Unmarshal(req.Args, &c.call)
	return bridgeResponse{OK: true, Result: json.RawMessage(`{"id":"att_x"}`)}
}

type uploadEnv struct {
	a              *Agent
	r              runRow
	space, work    string // real paths
	inst, otherDir string
	c              *stagedFake
}

// newUploadEnv is an agent whose run works in <space>/work, with a fake central.
func newUploadEnv(t *testing.T) *uploadEnv {
	t.Helper()
	a, spaceID, workdir, inst, other := attachAgent(t)
	a.minor = proto.MaxMinor
	space, err := filepath.EvalSymlinks(a.spaceDir(workdir))
	if err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(space, "work")
	if err := os.MkdirAll(work, 0o700); err != nil {
		t.Fatal(err)
	}
	r := runRow{RunID: ids.New(ids.Run), SpaceID: spaceID, InstanceID: inst}
	if err := a.recordWorkdir(r.RunID, space, work); err != nil {
		t.Fatal(err)
	}
	c := &stagedFake{}
	a.stagePart, a.recordUpload = c.part, c.record
	return &uploadEnv{a: a, r: r, space: space, work: work, inst: filepath.Join(space, "instances", inst),
		otherDir: filepath.Join(space, "instances", other), c: c}
}

func (e *uploadEnv) upload(args map[string]any) bridgeResponse {
	b, _ := json.Marshal(args)
	return e.a.uploadAttachment(context.Background(), e.r, bridgeRequest{Run: e.r.RunID, Token: "tok", Tool: proto.ToolAttachmentUpload, Args: b})
}

func pngBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	_, _ = rand.Read(b)
	copy(b, "\x89PNG\r\n\x1a\n")
	return b
}

func writeUpFile(t *testing.T, p string, b []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// ADR-0109: a file in the run's working folder (relative or absolute) or its own instance folder is streamed to central
// in parts of at most one chunk, checked by SHA-256, and the tool call is forwarded with the stage and the name.
func TestUploadStreamsAFileOfTheRun(t *testing.T) {
	for _, tc := range []struct {
		name, rel string
		size      int
		abs       bool
		inInst    bool
		display   string
	}{
		{name: "relative", rel: "shot.png", size: 2<<20 + 17},
		{name: "relative subfolder", rel: "out/screens/shot.png", size: 1000},
		{name: "absolute in work", rel: "shot.png", size: 3, abs: true},
		{name: "absolute in instance", rel: "attachments/notes.png", size: proto.AttachmentChunkBytes, abs: true, inInst: true},
		{name: "empty", rel: "empty.txt", size: 0},
		{name: "display name", rel: "x.png", size: 10, display: "Screenshot 1.png"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEnv(t)
			base := e.work
			if tc.inInst {
				base = e.inst
			}
			body := pngBytes(t, tc.size)
			p := filepath.Join(base, tc.rel)
			writeUpFile(t, p, body)
			arg := tc.rel
			if tc.abs {
				arg = p
			}
			args := map[string]any{"path": arg}
			if tc.display != "" {
				args["name"] = tc.display
			}
			res := e.upload(args)
			if !res.OK {
				t.Fatalf("upload: %s (%s)", res.Error, res.Code)
			}
			if !bytes.Equal(e.c.got, body) {
				t.Fatalf("central got %d of %d bytes", len(e.c.got), len(body))
			}
			if want := max(1, (tc.size+proto.AttachmentChunkBytes-1)/proto.AttachmentChunkBytes); e.c.parts != want {
				t.Fatalf("%d parts, want %d", e.c.parts, want)
			}
			wantName := filepath.Base(tc.rel)
			if tc.display != "" {
				wantName = tc.display
			}
			if e.c.call["stage"] == "" || e.c.call["name"] != wantName || e.c.call["path"] != arg {
				t.Fatalf("forwarded call %v", e.c.call)
			}
		})
	}
}

// ADR-0109: paths that leave the run's folders, links (to files or folders, outside or inside the space), devices,
// FIFOs, sockets, folders, harness configuration and oversized files are refused before anything is sent.
func TestUploadRefusesPathsOutsideTheRunsFolders(t *testing.T) {
	e := newUploadEnv(t)
	creds := filepath.Join(e.inst, "claude", ".credentials.json")
	writeUpFile(t, creds, []byte("secret"))
	writeUpFile(t, filepath.Join(e.otherDir, "notes.txt"), []byte("other"))
	writeUpFile(t, filepath.Join(e.work, "ok.txt"), []byte("ok"))
	outside := filepath.Join(t.TempDir(), "outside.png")
	writeUpFile(t, outside, pngBytes(t, 10))
	mustLink := func(target, link string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	mustLink(outside, filepath.Join(e.work, "out.png"))
	mustLink("/dev/zero", filepath.Join(e.work, "zero"))
	mustLink(creds, filepath.Join(e.work, "creds.json"))
	mustLink(filepath.Join(e.inst, "claude"), filepath.Join(e.work, "cfg"))
	mustLink(filepath.Dir(outside), filepath.Join(e.work, "dir"))
	mustLink(e.otherDir, filepath.Join(e.inst, "sibling"))
	if err := os.Link(creds, filepath.Join(e.work, "hard.txt")); err != nil { // a second name for the login file
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(e.work, "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	if ln, err := net.Listen("unix", filepath.Join(e.work, "sock")); err == nil {
		defer ln.Close()
	}
	if err := os.MkdirAll(filepath.Join(e.work, "folder"), 0o700); err != nil {
		t.Fatal(err)
	}
	huge, err := os.Create(filepath.Join(e.work, "huge.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if err := huge.Truncate(maxUploadBytes + 1); err != nil {
		t.Fatal(err)
	}
	_ = huge.Close()

	for _, p := range []string{
		"../instances/" + filepath.Base(e.inst) + "/attachments/x", // '..'
		"sub/../ok.txt",
		"..",
		"/etc/passwd",
		outside,
		"/dev/zero",
		filepath.Join(e.otherDir, "notes.txt"), // another instance's folder
		creds,                                  // harness configuration, absolute
		filepath.Join(e.space, "instances"),
		"out.png",               // link to a file outside
		"zero",                  // link to a device
		"creds.json",            // link to the credentials inside the space
		"cfg/.credentials.json", // linked folder inside the space
		"dir/outside.png",       // linked folder outside
		filepath.Join(e.inst, "sibling", "notes.txt"),
		"hard.txt", // hard link to the credentials
		"fifo",
		"sock",
		"folder",
		".",
		"missing.png",
		"huge.bin",
		"bad\x00name",
	} {
		t.Run(p, func(t *testing.T) {
			before := e.c.parts
			done := make(chan bridgeResponse, 1)
			go func() { done <- e.upload(map[string]any{"path": p}) }()
			var res bridgeResponse
			select {
			case res = <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the upload blocked")
			}
			if res.OK || res.Code != string(apperr.CodeInvalid) || !strings.HasPrefix(res.Error, "cannot upload ") {
				t.Fatalf("got ok=%v %q (%s)", res.OK, res.Error, res.Code)
			}
			if e.c.parts != before {
				t.Fatal("a part was sent for a refused path")
			}
		})
	}
	if res := e.upload(map[string]any{"path": "ok.txt"}); !res.OK {
		t.Fatalf("the plain file next to them: %s", res.Error)
	}
}

// ADR-0109: a central from before minor 17 is named; a file that grows while it is read is refused; central's
// refusal (quota, size, rate) reaches the run as it is, with its code.
func TestUploadErrors(t *testing.T) {
	e := newUploadEnv(t)
	writeUpFile(t, filepath.Join(e.work, "a.png"), pngBytes(t, 3<<20))
	e.a.minor = proto.MinorAttachmentUpload - 1
	if res := e.upload(map[string]any{"path": "a.png"}); res.OK || !strings.Contains(res.Error, "upgrade central") || e.c.parts != 0 {
		t.Fatalf("older central: %+v", res)
	}
	e.a.minor = proto.MaxMinor
	if res := e.upload(map[string]any{"path": "a.png", "extra": 1}); res.OK || res.Code != string(apperr.CodeInvalid) {
		t.Fatalf("unknown argument: %+v", res)
	}
	if res := e.upload(map[string]any{}); res.OK || res.Code != string(apperr.CodeInvalid) {
		t.Fatalf("no path: %+v", res)
	}
	e.c.answer = func(st proto.AttachmentStage) *proto.AttachmentStageAck {
		if st.Offset == 0 {
			f, _ := os.OpenFile(filepath.Join(e.work, "a.png"), os.O_APPEND|os.O_WRONLY, 0)
			_, _ = f.Write([]byte("more"))
			_ = f.Close()
		}
		return nil
	}
	if res := e.upload(map[string]any{"path": "a.png"}); res.OK || !strings.Contains(res.Error, "changed while it was read") {
		t.Fatalf("growing file: %+v", res)
	}
	if e.c.call != nil {
		t.Fatal("the tool call was forwarded for a failed upload")
	}
	e.c.answer = func(st proto.AttachmentStage) *proto.AttachmentStageAck {
		return &proto.AttachmentStageAck{StageID: st.StageID, Error: "the space's attachment quota (10 bytes) is full", Code: string(apperr.CodePrecondition)}
	}
	if res := e.upload(map[string]any{"path": "a.png"}); res.OK || res.Code != string(apperr.CodePrecondition) || !strings.Contains(res.Error, "quota") {
		t.Fatalf("central's refusal: %+v", res)
	}
	e.c.answer = func(st proto.AttachmentStage) *proto.AttachmentStageAck {
		return &proto.AttachmentStageAck{StageID: st.StageID, Next: st.Offset} // never advances
	}
	if res := e.upload(map[string]any{"path": "a.png"}); res.OK || !strings.Contains(res.Error, "wrong offset") {
		t.Fatalf("wrong ack: %+v", res)
	}
}

// The real part sender: central's acknowledgement reaches the upload waiting for it, by stage ID.
func TestSendStagePartWaitsForItsAck(t *testing.T) {
	e := newUploadEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if ack := e.a.sendStagePart(ctx, proto.AttachmentStage{StageID: "stage_one"}); ack.Code != string(apperr.CodeUnavailable) {
		t.Fatalf("not connected: %+v", ack)
	}
	ch := make(chan proto.AttachmentStageAck, 1)
	e.a.mu.Lock()
	e.a.stageAcks = map[string]chan proto.AttachmentStageAck{"stage_one": ch}
	e.a.mu.Unlock()
	e.a.attachmentStageAck(proto.AttachmentStageAck{StageID: "stage_two", Next: 1})
	e.a.attachmentStageAck(proto.AttachmentStageAck{StageID: "stage_one", Next: 5})
	if got := <-ch; got.Next != 5 {
		t.Fatalf("got %+v", got)
	}
}

// ADR-0109: a final component replaced between the check and the open is refused: a link to another file inside the
// folders and a different regular file. On go1.27 linux os.Root.OpenFile follows a link that stays inside the root even
// with O_NOFOLLOW, so the os.SameFile check is the only guard for both (remove it and each subtest fails).
func TestUploadRefusesAFileSwappedInBeforeOpen(t *testing.T) {
	for _, tc := range []string{"link", "other regular file"} {
		t.Run(tc, func(t *testing.T) {
			e := newUploadEnv(t)
			writeUpFile(t, filepath.Join(e.work, "shot.png"), pngBytes(t, 100))
			other := filepath.Join(e.work, "other.png") // a regular file with one name, inside the folders
			writeUpFile(t, other, pngBytes(t, 50))
			uploadBeforeOpen = func() {
				p := filepath.Join(e.work, "shot.png")
				_ = os.Remove(p)
				if tc == "link" {
					_ = os.Symlink("other.png", p) // relative and inside the root: nothing but SameFile refuses it
				} else {
					_ = os.Rename(other, p)
				}
			}
			defer func() { uploadBeforeOpen = nil }()
			res := e.upload(map[string]any{"path": "shot.png"})
			if res.OK || res.Code != string(apperr.CodeInvalid) || e.c.parts != 0 || e.c.call != nil {
				t.Fatalf("swapped %s: %+v (%d parts)", tc, res, e.c.parts)
			}
			if !strings.Contains(res.Error, "changed while it was opened") {
				t.Fatalf("swapped %s: %q", tc, res.Error)
			}
		})
	}
}

// ADR-0109: the claude and codex folders are never uploaded, in any letter case (case-insensitive file systems).
func TestUploadRefusesHarnessConfigNames(t *testing.T) {
	e := newUploadEnv(t)
	for _, d := range []string{"claude", "codex", "Claude", "CODEX", "Codex"} {
		writeUpFile(t, filepath.Join(e.inst, d, "auth.json"), []byte("secret"))
		p := filepath.Join(e.inst, d, "auth.json")
		res := e.upload(map[string]any{"path": p})
		if res.OK || !strings.Contains(res.Error, "harness configuration") || e.c.parts != 0 {
			t.Fatalf("%s: %+v", p, res)
		}
	}
}

// ADR-0109: a file that gets shorter during the read is refused at once, not waited on.
func TestUploadShrinkingFileFailsFast(t *testing.T) {
	e := newUploadEnv(t)
	p := filepath.Join(e.work, "big.bin")
	writeUpFile(t, p, pngBytes(t, 3*proto.AttachmentChunkBytes))
	e.c.answer = func(st proto.AttachmentStage) *proto.AttachmentStageAck {
		if st.Offset == 0 {
			_ = os.Truncate(p, 10)
		}
		return nil
	}
	done := make(chan bridgeResponse, 1)
	go func() { done <- e.upload(map[string]any{"path": "big.bin"}) }()
	select {
	case res := <-done:
		if res.OK || !strings.Contains(res.Error, "got shorter") || e.c.parts != 1 || e.c.call != nil {
			t.Fatalf("%+v (%d parts)", res, e.c.parts)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the upload of a shrinking file did not fail fast")
	}
}
