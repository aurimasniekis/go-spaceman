package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// Uploading a file a run produced (ADR-0109): the reverse of saving an attachment (ADR-0073). The run names a file in
// its working folder (its worktree, or work/) or its own instance folder. The node opens it without following any link
// and without leaving those folders, streams it to central in attachment.stage parts, each acknowledged before the
// next, and then forwards the run's spaceman_attachment_upload call with the stage's ID, so central records the
// attachment through its ordinary tool-call path.
//
// The run can rename folders and plant links anywhere in its space folder (its file tools may write there, ADR-0068,
// and its shell runs as the node's user), so the path is never resolved by the operating system: the walk starts at
// the node's spaces folder, opens each folder relative to the one above and refuses a link at any level (openDir), and
// the file itself must be a regular file that is not a link, opened without following one and without blocking (a
// FIFO swapped in is refused, not waited on). The harness configuration folders (instances/*/claude and
// instances/*/codex), which hold the instances' logins and settings, are never uploaded, whatever the path.

// uploadBeforeOpen is a test hook that runs between the check of the file and its opening.
var uploadBeforeOpen func()

// maxUploadBytes bounds one file the node reads for an upload (central's own upload limit, 25 MiB by default, is
// checked before any byte is sent).
const maxUploadBytes = maxSaveBytes

// stageAckTimeout bounds the wait for central's answer to one part (central gives up on a part after two minutes).
const stageAckTimeout = 3 * time.Minute

type attachmentUploadIn struct {
	Path        string `json:"path"`
	Name        string `json:"name,omitempty"`
	ContentType string `json:"content_type,omitempty"`
}

// uploadRefused is a refusal of the run's path, said to the run as it is.
func uploadRefused(format string, args ...any) error {
	return apperr.New(apperr.CodeInvalid, format, args...)
}

// uploadAttachment serves the bridge's ToolAttachmentUpload.
func (a *Agent) uploadAttachment(ctx context.Context, r runRow, req bridgeRequest) bridgeResponse {
	var in attachmentUploadIn
	dec := json.NewDecoder(bytes.NewReader(req.Args))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil || strings.TrimSpace(in.Path) == "" {
		return bridgeResponse{Error: "invalid arguments: give path (a file in your working folder or your instance folder), and optionally name " +
			"and content_type", Code: string(apperr.CodeInvalid)}
	}
	a.mu.Lock()
	minor := a.minor
	a.mu.Unlock()
	if minor < proto.MinorAttachmentUpload {
		return bridgeResponse{Error: "SpaceMan central does not support uploads from agents yet (upgrade central)", Code: string(apperr.CodeUnavailable)}
	}
	f, size, base, err := a.openUpload(ctx, r, in.Path)
	if err != nil {
		code := apperr.CodeOf(err)
		if code == "" {
			code = apperr.CodeUnavailable
		}
		return bridgeResponse{Error: "cannot upload " + in.Path + ": " + err.Error(), Code: string(code)}
	}
	defer f.Close()
	ctx, cancel := context.WithTimeout(ctx, saveTimeout)
	defer cancel()
	stage := rand.Text()
	fail := func(msg string) bridgeResponse {
		return bridgeResponse{Error: "could not upload the file: " + msg, Code: string(apperr.CodeUnavailable)}
	}
	part := a.stagePart
	if part == nil {
		part = a.sendStagePart
	}
	h := sha256.New()
	buf := make([]byte, min(int64(proto.AttachmentChunkBytes), max(size, 1)))
	var off int64
	for {
		n, err := io.ReadFull(f, buf[:min(int64(len(buf)), size-off)])
		if err != nil && (n != 0 || off != size) {
			return fail("the file changed while it was read (it got shorter)")
		}
		h.Write(buf[:n])
		st := proto.AttachmentStage{StageID: stage, RunID: req.Run, RunToken: req.Token, Offset: off, Size: size, Data: buf[:n]}
		off += int64(n)
		if off == size {
			var one [1]byte
			if m, _ := f.Read(one[:]); m > 0 {
				return fail("the file changed while it was read (it grew)")
			}
			st.Final, st.SHA256 = true, hex.EncodeToString(h.Sum(nil))
		}
		ack := part(ctx, st)
		if ack.Error != "" {
			return bridgeResponse{Error: ack.Error, Code: ack.Code}
		}
		if ack.StageID != stage || ack.Next != off {
			return fail("central answered with the wrong offset")
		}
		if st.Final {
			if !ack.Done {
				return fail("central did not confirm the whole file")
			}
			break
		}
	}
	name := in.Name
	if strings.TrimSpace(name) == "" {
		name = base
	}
	args, _ := json.Marshal(map[string]any{"path": in.Path, "name": name, "content_type": in.ContentType, "stage": stage})
	record := a.forwardTool
	if a.recordUpload != nil {
		record = a.recordUpload
	}
	return record(ctx, bridgeRequest{Run: req.Run, Token: req.Token, Tool: proto.ToolAttachmentUpload, Args: args})
}

// sendStagePart sends one part to central and waits for its answer.
func (a *Agent) sendStagePart(ctx context.Context, st proto.AttachmentStage) proto.AttachmentStageAck {
	unavailable := func(msg string) proto.AttachmentStageAck {
		return proto.AttachmentStageAck{StageID: st.StageID, Error: msg, Code: string(apperr.CodeUnavailable)}
	}
	ch := make(chan proto.AttachmentStageAck, 1)
	a.mu.Lock()
	if a.stageAcks == nil {
		a.stageAcks = map[string]chan proto.AttachmentStageAck{}
	}
	a.stageAcks[st.StageID] = ch
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		delete(a.stageAcks, st.StageID)
		a.mu.Unlock()
	}()
	if err := a.send(ctx, proto.TypeAttachmentStage, st); err != nil {
		return unavailable("SpaceMan central is not reachable from this node right now; retry later")
	}
	t := time.NewTimer(stageAckTimeout)
	defer t.Stop()
	select {
	case ack := <-ch:
		return ack
	case <-t.C:
		return unavailable("SpaceMan did not answer in time; upload the file again")
	case <-ctx.Done():
		return unavailable("the upload did not finish in time")
	}
}

// attachmentStageAck hands central's answer to the upload waiting for it.
func (a *Agent) attachmentStageAck(ack proto.AttachmentStageAck) {
	a.mu.Lock()
	ch := a.stageAcks[ack.StageID]
	a.mu.Unlock()
	if ch != nil {
		select {
		case ch <- ack:
		default:
		}
	}
}

// openUpload opens the file at p (relative to the run's working folder, or absolute) for an upload, confined to the
// run's working folder and its own instance folder. It returns the open file, its size and its base name.
func (a *Agent) openUpload(ctx context.Context, r runRow, p string) (*os.File, int64, string, error) {
	if len(p) > 4096 || strings.ContainsRune(p, 0) {
		return nil, 0, "", uploadRefused("the path is not valid")
	}
	for _, e := range strings.Split(filepath.ToSlash(p), "/") {
		if e == ".." {
			return nil, 0, "", uploadRefused("the path must not contain '..'")
		}
	}
	workdir := a.workdirOf(ctx, r.SpaceID)
	if !ids.Valid(ids.Run, r.RunID) || !validWorkdir(workdir) || !ids.Valid(ids.Instance, r.InstanceID) {
		return nil, 0, "", errors.New("this run has no folder on the node")
	}
	space := a.spaceDir(workdir)
	spaceReal := space
	if real, err := filepath.EvalSymlinks(space); err == nil {
		spaceReal = real
	}
	instRel := filepath.Join("instances", r.InstanceID)
	workRel := ""
	if b, err := os.ReadFile(filepath.Join(a.runDir(r.RunID), workdirFile)); err == nil { //nolint:gosec // a fixed name in the run's own directory
		if rel, err := filepath.Rel(spaceReal, filepath.Clean(strings.TrimSpace(string(b)))); err == nil && filepath.IsLocal(rel) {
			workRel = rel
		}
	}
	var rel string
	if filepath.IsAbs(p) {
		for _, prefix := range []string{spaceReal, space} {
			if x, err := filepath.Rel(prefix, filepath.Clean(p)); err == nil && filepath.IsLocal(x) {
				rel = x
				break
			}
		}
		if rel == "" {
			return nil, 0, "", uploadRefused("it is outside your working folder and your instance folder")
		}
	} else {
		base := workRel
		if base == "" {
			base = instRel
		}
		rel = filepath.Join(base, p)
	}
	if !inside(rel, workRel) && !inside(rel, instRel) {
		return nil, 0, "", uploadRefused("it is outside your working folder and your instance folder")
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) >= 3 && parts[0] == "instances" && (strings.EqualFold(parts[2], "claude") || strings.EqualFold(parts[2], "codex")) {
		return nil, 0, "", uploadRefused("harness configuration folders (which hold logins and settings) are never uploaded")
	}
	cur, err := os.OpenRoot(filepath.Join(a.o.DataDir, "spaces"))
	if err != nil {
		return nil, 0, "", err
	}
	for _, name := range append([]string{workdir}, parts[:len(parts)-1]...) {
		next, err := openDir(cur, name, false)
		_ = cur.Close()
		if errors.Is(err, fs.ErrNotExist) {
			return nil, 0, "", uploadRefused("no such file")
		} else if err != nil {
			return nil, 0, "", uploadRefused("a folder on its path is a link or not a folder")
		}
		cur = next
	}
	defer cur.Close()
	final := parts[len(parts)-1]
	li, err := cur.Lstat(final)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, "", uploadRefused("no such file")
	} else if err != nil {
		return nil, 0, "", err
	}
	if !li.Mode().IsRegular() {
		return nil, 0, "", uploadRefused("it is not a regular file (a link, folder, device, FIFO or socket is never uploaded)")
	}
	// O_NONBLOCK keeps a FIFO swapped in after the check from being waited on. O_NOFOLLOW is requested too, but
	// os.Root.OpenFile is not relied on to refuse every swap (a link may be followed where the platform doesn't honour it),
	// so the protection that always holds is the comparison below: the opened file must be the very file that was
	// checked (os.SameFile), which a link to or a replacement by another file never is.
	if uploadBeforeOpen != nil {
		uploadBeforeOpen()
	}
	f, err := cur.OpenFile(final, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, 0, "", uploadRefused("it could not be opened (it may have been replaced by a link)")
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || !os.SameFile(li, fi) {
		_ = f.Close()
		return nil, 0, "", uploadRefused("it changed while it was opened")
	}
	// A hard link is a second name for a file that may live anywhere on the file system, a login under an instance's
	// claude/ folder included: only a file with one name is uploaded.
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || st.Nlink != 1 {
		_ = f.Close()
		return nil, 0, "", uploadRefused("it has more than one name (a hard link); copy it to a new file first")
	}
	if fi.Size() > maxUploadBytes {
		_ = f.Close()
		return nil, 0, "", uploadRefused("it is %d bytes; the node uploads at most %d bytes per file", fi.Size(), maxUploadBytes)
	}
	return f, fi.Size(), final, nil
}

// inside reports whether rel (relative to the space folder) is root itself or below it; an empty root is unknown.
func inside(rel, root string) bool {
	if root == "" {
		return false
	}
	return root == "." || rel == root || strings.HasPrefix(rel, root+string(filepath.Separator))
}
