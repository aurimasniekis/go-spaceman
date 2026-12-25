package agenttools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/attachments"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// Agent attachment uploads (ADR-0109). The node agent reads the file a run names and streams it to central in
// attachment.stage parts (Stage, called by the hub after it authenticated the run for every part). Central writes the
// bytes straight into its blob store and keeps the stage's result in memory; the node then forwards the run's
// spaceman_attachment_upload call with the stage's ID, and the tool records the staged content as an attachment of the
// run's space, attributed to the run. Staged content nothing records is removed by attachment garbage collection.

// Upload limits, variables so tests can shorten them.
var (
	// uploadWindow, uploadMaxPerWindow and uploadMaxBytesPerWindow are the per-run rate limit: uploads started (staged)
	// within any uploadWindow, counted whether or not they are recorded afterwards.
	uploadWindow            = 10 * time.Minute
	uploadMaxPerWindow      = 30
	uploadMaxBytesPerWindow = int64(256 << 20)
	// uploadMaxInFlight bounds a run's stages that are still receiving or waiting to be recorded.
	uploadMaxInFlight = 2
	// uploadIdle ends a stage that received no part for this long (the node or its connection went away).
	uploadIdle = 2 * time.Minute
	// uploadUnclaimed drops a received stage whose tool call never came. It is well below the blob store's one-hour
	// garbage-collection margin, so recorded content is never removed under a stage.
	uploadUnclaimed = 10 * time.Minute
)

// MaxUploadPath bounds the path argument of spaceman_attachment_upload.
const MaxUploadPath = 4096

// uploadIn is spaceman_attachment_upload's input as the model sees it.
type uploadIn struct {
	Path        string `json:"path" jsonschema:"the file to upload: relative to your working folder, or absolute; it must be inside your working folder (your worktree) or your own instance folder"`
	Name        string `json:"name,omitempty" jsonschema:"the attachment's display name (default: the file's name)"`
	ContentType string `json:"content_type,omitempty" jsonschema:"a media type hint such as text/markdown; the server sniffs the content and uses the hint only where sniffing cannot tell"`
}

// uploadCall is the tool's input as central receives it: the node adds the stage that holds the file's bytes.
type uploadCall struct {
	uploadIn
	Stage string `json:"stage,omitempty"`
}

// UploadedAttachment is spaceman_attachment_upload's result.
type UploadedAttachment struct {
	*attachments.Attachment
	Reference string `json:"reference"`
	Note      string `json:"note"`
}

type stageResult struct {
	c   attachments.Content
	err error
}

// uploadStage is one file being received from a node.
type uploadStage struct {
	key, runID, spaceID string
	size                int64

	mu       sync.Mutex // serializes parts
	next     int64
	pw       *io.PipeWriter
	res      chan stageResult // the blob write's outcome (buffered)
	received *attachments.Content
	taken    bool
	done     atomic.Bool // received != nil, readable without mu
	timer    *time.Timer
}

type uploadEvent struct {
	at   time.Time
	size int64
}

// uploads is the registry's staging state.
type uploads struct {
	mu     sync.Mutex
	stages map[string]*uploadStage // runID + "/" + stage ID
	recent map[string][]uploadEvent
}

func (r *Registry) registerUpload() {
	r.up = &uploads{stages: map[string]*uploadStage{}, recent: map[string][]uploadEvent{}}
	Add(r, proto.ToolAttachmentUpload, "Upload a file you produced (a screenshot, an image, a log, a report) as an attachment of your space, and get its "+
		"ID and spaceman://attachment/<id> reference. The file must be in your working folder (your worktree) or your own instance folder; "+
		"copy it there first if it is elsewhere. Pass the ID in attachment_ids (spaceman_human_ask, spaceman_message_send, "+
		"spaceman_message_reply, spaceman_task_create) or the reference in a Markdown body: an upload nothing references within 24 hours is removed. Limits: the space's upload size limit and attachment quota, "+
		"and a per-run rate limit.",
		producers, false, r.uploadAttachment)
	// The model sees the tool's own arguments; the node adds the stage when it forwards the call.
	sch, err := jsonschema.For[uploadIn](nil)
	if err != nil {
		panic(fmt.Sprintf("agent tool %s: schema: %v", proto.ToolAttachmentUpload, err))
	}
	raw, err := json.Marshal(sch)
	if err != nil {
		panic(fmt.Sprintf("agent tool %s: schema: %v", proto.ToolAttachmentUpload, err))
	}
	t := r.tools[proto.ToolAttachmentUpload]
	t.info.InputSchema = raw
	// An approval is for the run's arguments: the node stages every attempt under a new ID, so a retry after an approval
	// must match without it.
	t.gateArgs = withoutStage
	r.tools[proto.ToolAttachmentUpload] = t
}

// withoutStage removes the node's stage from an upload's arguments (malformed arguments are left as they are: the
// tool refuses them after the gate).
func withoutStage(args json.RawMessage) json.RawMessage {
	var m map[string]json.RawMessage
	if json.Unmarshal(args, &m) != nil {
		return args
	}
	delete(m, "stage")
	b, err := json.Marshal(m)
	if err != nil {
		return args
	}
	return b
}

// uploadAttachment records a staged file as an attachment of the run's space.
func (r *Registry) uploadAttachment(ctx context.Context, p *fleet.RunPrincipal, in uploadCall) (any, error) {
	if in.Stage == "" {
		// Only a node agent from before ADR-0109 forwards the run's call as it is: it cannot read the file.
		return nil, apperr.New(apperr.CodeUnavailable, "the SpaceMan node agent on this node is too old to upload files (it needs protocol minor %d); "+
			"ask an operator to upgrade the node agent", proto.MinorAttachmentUpload)
	}
	if len(in.Path) > MaxUploadPath || len(in.Name) > 1024 || len(in.ContentType) > 200 {
		return nil, apperr.New(apperr.CodeInvalid, "path, name or content_type is too long")
	}
	c, err := r.up.take(p.RunID, in.Stage)
	if err != nil {
		return nil, err
	}
	name := in.Name
	if strings.TrimSpace(name) == "" {
		name = in.Path
	}
	a, err := r.d.Attachments.Register(ctx, actor(p), p.SpaceID, name, c, in.ContentType)
	if err != nil {
		return nil, err
	}
	return UploadedAttachment{Attachment: a, Reference: attachments.URIScheme + a.ID,
		Note: "Uploaded to your space. Reference it within 24 hours or it is removed: pass the ID in attachment_ids (spaceman_human_ask, " +
			"spaceman_message_send, spaceman_message_reply, spaceman_task_create), or put the reference in a Markdown body. The media type was sniffed from the content."}, nil
}

// uploadTakeLooked is a test hook: it runs in take after the stage is found and before its lock is taken, so a test can
// hold two concurrent takes there until both hold the stage.
var uploadTakeLooked func()

// take hands a fully received stage of the run to the tool call that records it (once).
func (u *uploads) take(runID, stageID string) (attachments.Content, error) {
	u.mu.Lock()
	s := u.stages[runID+"/"+stageID]
	u.mu.Unlock()
	if s == nil {
		return attachments.Content{}, apperr.New(apperr.CodeNotFound, "no upload %q of this run is waiting (it expired or was already recorded); upload the file again", stageID)
	}
	if uploadTakeLooked != nil {
		uploadTakeLooked()
	}
	s.mu.Lock()
	c, taken := s.received, s.taken
	if c != nil {
		s.taken = true // once: a concurrent take of the same stage finds it gone
	}
	s.mu.Unlock()
	if taken {
		return attachments.Content{}, apperr.New(apperr.CodeNotFound, "no upload %q of this run is waiting (it expired or was already recorded); upload the file again", stageID)
	}
	if c == nil {
		return attachments.Content{}, apperr.New(apperr.CodePrecondition, "the upload has not been received completely; upload the file again")
	}
	u.drop(s, nil)
	return *c, nil
}

// isReceived reports whether the whole file arrived. It takes no lock: admit calls it under uploads.mu, and Stage holds
// s.mu while it may call drop, which takes uploads.mu.
func (s *uploadStage) isReceived() bool { return s.done.Load() }

// drop forgets a stage; err (when the bytes are still arriving) ends its blob write, which then removes its spool file.
func (u *uploads) drop(s *uploadStage, err error) {
	u.mu.Lock()
	if u.stages[s.key] == s {
		delete(u.stages, s.key)
	}
	u.mu.Unlock()
	if s.timer != nil {
		s.timer.Stop()
	}
	if err != nil {
		_ = s.pw.CloseWithError(err)
	}
}

// admit checks the run's rate limit and in-flight stages and, when they allow it, counts a new upload of size bytes.
func (u *uploads) admit(runID string, size int64, now time.Time) error {
	inFlight := 0
	for _, s := range u.stages {
		// Only stages still receiving count: one received but not recorded (its tool call failed or never came) holds
		// no transfer, is bounded by the window below, and is dropped after uploadUnclaimed.
		if s.runID == runID && !s.isReceived() {
			inFlight++
		}
	}
	if inFlight >= uploadMaxInFlight {
		return apperr.New(apperr.CodeRateLimited, "this run already has %d uploads in progress; wait for them to finish", inFlight)
	}
	// Forget old events (every run's, so runs that ended don't stay in memory).
	for id, ev := range u.recent {
		ev = slices.DeleteFunc(ev, func(e uploadEvent) bool { return now.Sub(e.at) >= uploadWindow })
		if len(ev) == 0 {
			delete(u.recent, id)
		} else {
			u.recent[id] = ev
		}
	}
	ev := u.recent[runID]
	var bytes int64
	for _, e := range ev {
		bytes += e.size
	}
	if len(ev) >= uploadMaxPerWindow || bytes+size > uploadMaxBytesPerWindow {
		return apperr.New(apperr.CodeRateLimited, "this run has uploaded %d files (%d bytes) in the last %s; the limit is %d files and %d bytes; "+
			"wait before uploading more", len(ev), bytes, uploadWindow, uploadMaxPerWindow, uploadMaxBytesPerWindow)
	}
	u.recent[runID] = append(ev, uploadEvent{at: now, size: size})
	return nil
}

// Stage receives one part of a file a run uploads (fleet.Hub.Stage). The hub has authenticated the run's credential and
// checked that the run is the node's; nodeID is not used beyond that. Errors end the upload.
func (r *Registry) Stage(ctx context.Context, p *fleet.RunPrincipal, st proto.AttachmentStage) proto.AttachmentStageAck {
	ack := proto.AttachmentStageAck{StageID: st.StageID}
	fail := func(err error) proto.AttachmentStageAck {
		code := apperr.CodeOf(err)
		msg := err.Error()
		if code == "" {
			code, msg = apperr.CodeUnavailable, "central could not store the file"
		}
		ack.Error, ack.Code = msg, string(code)
		return ack
	}
	if err := st.Validate(); err != nil {
		return fail(apperr.New(apperr.CodeInvalid, "invalid upload part: %s", err.Error()))
	}
	t, ok := r.tools[proto.ToolAttachmentUpload]
	if !ok || r.d.Attachments == nil {
		return fail(apperr.New(apperr.CodeUnavailable, "uploads are not available"))
	}
	if !slices.Contains(t.kinds, p.Kind) {
		return fail(apperr.New(apperr.CodeForbidden, "%s runs may not use %s", p.Kind, proto.ToolAttachmentUpload))
	}
	key := p.RunID + "/" + st.StageID
	r.up.mu.Lock()
	s := r.up.stages[key]
	if s == nil {
		if st.Offset != 0 {
			r.up.mu.Unlock()
			return fail(apperr.New(apperr.CodeNotFound, "the upload expired; upload the file again"))
		}
		if err := r.up.admit(p.RunID, st.Size, time.Now()); err != nil {
			r.up.mu.Unlock()
			return fail(err)
		}
		pr, pw := io.Pipe()
		ns := &uploadStage{key: key, runID: p.RunID, spaceID: p.SpaceID, size: st.Size, pw: pw, res: make(chan stageResult, 1)}
		ns.timer = time.AfterFunc(uploadIdle, func() { r.up.drop(ns, errors.New("the upload stalled")) })
		s = ns
		r.up.stages[key] = s
		r.up.mu.Unlock()
		if err := r.d.Attachments.CheckRoom(ctx, p.SpaceID, st.Size); err != nil {
			r.up.drop(s, err)
			return fail(err)
		}
		go func() {
			// Not the part's context: the write outlives this part and ends with the stage (drop closes the pipe).
			c, err := r.d.Attachments.WriteContent(context.WithoutCancel(ctx), pr)
			_ = pr.CloseWithError(err)
			s.res <- stageResult{c: c, err: err}
		}()
	} else {
		r.up.mu.Unlock()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.runID != p.RunID || s.spaceID != p.SpaceID {
		return fail(apperr.New(apperr.CodeForbidden, "the upload belongs to another run"))
	}
	if s.received != nil {
		ack.Next, ack.Done = s.next, true // a repeated final part
		return ack
	}
	if st.Offset != s.next || st.Size != s.size {
		r.up.drop(s, errors.New("out of order"))
		return fail(apperr.New(apperr.CodeInvalid, "the upload's parts arrived out of order (expected offset %d of %d bytes); upload the file again", s.next, s.size))
	}
	if len(st.Data) > 0 {
		if _, err := s.pw.Write(st.Data); err != nil {
			r.up.drop(s, err)
			return fail(r.stageFailure(s, err))
		}
		s.next += int64(len(st.Data))
	}
	ack.Next = s.next
	s.timer.Reset(uploadIdle)
	if !st.Final {
		return ack
	}
	if s.next != s.size {
		r.up.drop(s, errors.New("short"))
		return fail(apperr.New(apperr.CodeInvalid, "the upload ended after %d of %d bytes; upload the file again", s.next, s.size))
	}
	_ = s.pw.Close()
	var res stageResult
	select {
	case res = <-s.res:
	case <-ctx.Done():
		r.up.drop(s, ctx.Err())
		return fail(apperr.New(apperr.CodeUnavailable, "central did not finish storing the file in time; upload it again"))
	}
	if res.err != nil {
		r.up.drop(s, nil)
		return fail(res.err)
	}
	if res.c.Size != s.size || res.c.SHA256 != st.SHA256 {
		r.up.drop(s, nil)
		return fail(apperr.New(apperr.CodeInvalid, "the received bytes do not match the file's size and SHA-256; upload it again"))
	}
	s.received = &res.c
	s.done.Store(true)
	s.timer.Reset(uploadUnclaimed)
	ack.Done = true
	return ack
}

// stageFailure explains a failed write into a stage: the blob write's own error when it has ended (over the size
// limit, say), else a generic one.
func (r *Registry) stageFailure(s *uploadStage, err error) error {
	select {
	case res := <-s.res:
		if res.err != nil && apperr.CodeOf(res.err) != "" {
			return res.err
		}
	case <-time.After(time.Second):
	}
	if apperr.CodeOf(err) != "" {
		return err
	}
	return apperr.New(apperr.CodeUnavailable, "central could not store the file; upload it again")
}
