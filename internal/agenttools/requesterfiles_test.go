package agenttools

import (
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/human"
	"github.com/aurimasniekis/go-spaceman/internal/inbox"
	"github.com/aurimasniekis/go-spaceman/internal/queue"
	"github.com/aurimasniekis/go-spaceman/internal/requesterfiles"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

const (
	shareTool    = "spaceman_requester_file_share"
	takeBackTool = "spaceman_requester_file_take_back"
)

func (f *fx) sqlExec(q string, args ...any) {
	f.t.Helper()
	must(f.t, f.s.W().TxNamed(f.ctx, "test.exec", func(tx *store.Tx) error {
		_, err := tx.SQL.ExecContext(f.ctx, q, args...)
		return err
	}))
}

func (f *fx) count(q string, args ...any) int {
	f.t.Helper()
	var n int
	must(f.t, f.s.ReadDB().QueryRowContext(f.ctx, q, args...).Scan(&n))
	return n
}

func (f *fx) file(space, name string) string {
	f.t.Helper()
	a, err := f.d.Attachments.Upload(f.ctx, audit.System, space, name, strings.NewReader("content of "+name))
	must(f.t, err)
	return a.ID
}

// task creates a task assigned to run ("" for none).
func (f *fx) task(space, parent, run string) string {
	f.t.Helper()
	t, _, err := f.d.Queue.Create(f.ctx, audit.System, space, queue.CreateInput{Title: "T", ParentID: parent, Status: queue.Ready})
	must(f.t, err)
	f.sqlExec("UPDATE tasks SET assignee_run = ? WHERE id = ?", run, t.ID)
	return t.ID
}

// ADR-0132: a worker hands files over for its own unfinished task and the unfinished tasks above it, control for any task
// of its space; other kinds of runs have no such tool.
func TestRequesterFileShareWhoMay(t *testing.T) {
	f := newFx(t)
	grand := f.task("spc_a", "", "")
	parent := f.task("spc_a", grand, "")
	own := f.task("spc_a", parent, f.wrk.RunID)
	child, sibling := f.task("spc_a", own, "run_x"), f.task("spc_a", parent, "run_x")
	foreign := f.task("spc_b", "", f.wrk.RunID)
	a := f.file("spc_a", "shot.png")
	share := func(p *fleet.RunPrincipal, task, att string) error {
		return f.call(p, shareTool, map[string]any{"task_id": task, "attachment": att}, nil)
	}
	for _, id := range []string{own, parent, grand} {
		must(t, share(f.wrk, id, "spaceman://attachment/"+a))
	}
	for _, id := range []string{child, sibling} {
		code(t, share(f.wrk, id, a), apperr.CodeForbidden)
		must(t, share(f.ctrl, id, a))
	}
	for _, p := range []*fleet.RunPrincipal{f.wrk, f.ctrl} {
		code(t, share(p, foreign, a), apperr.CodeNotFound)
		code(t, share(p, "tsk_missing", a), apperr.CodeNotFound)
		other, missing := share(p, own, f.file("spc_b", "theirs.png")), share(p, own, "att_missing")
		code(t, other, apperr.CodeInvalid)
		code(t, missing, apperr.CodeInvalid)
	}
	code(t, share(f.diag, own, a), apperr.CodeForbidden)
	code(t, f.call(f.wrk, takeBackTool, map[string]any{"task_id": own, "attachment": a}, nil), apperr.CodeForbidden)

	// In review the worker still may; a finished task above it, or its own finished task, needs control.
	f.sqlExec("UPDATE tasks SET status = 'review' WHERE id = ?", own)
	must(t, share(f.wrk, own, f.file("spc_a", "late.png")))
	f.sqlExec("UPDATE tasks SET status = 'done' WHERE id = ?", grand)
	code(t, share(f.wrk, grand, f.file("spc_a", "g.png")), apperr.CodePrecondition)
	f.sqlExec("UPDATE tasks SET status = 'done' WHERE id = ?", own)
	code(t, share(f.wrk, own, f.file("spc_a", "o.png")), apperr.CodeForbidden)
	code(t, share(f.wrk, parent, f.file("spc_a", "p.png")), apperr.CodeForbidden)
	must(t, share(f.ctrl, own, f.file("spc_a", "c.png")))
}

// A repeat changes nothing, a file taken back comes back only through control, and every change is audited.
func TestRequesterFileRepeatTakeBackAndAudit(t *testing.T) {
	f := newFx(t)
	own := f.task("spc_a", "", f.wrk.RunID)
	a := f.file("spc_a", "shot.png")
	args := map[string]any{"task_id": own, "attachment": a, "caption": " The new\npage "}
	var first, again RequesterFileShared
	must(t, f.call(f.wrk, shareTool, args, &first))
	if !first.Created || first.Caption != "The new page" || first.Name != "shot.png" || first.AttachmentID != a || first.LinkedItems != 0 || !strings.Contains(first.Note, "no inbox item") {
		t.Fatalf("first %+v %+v", first, first.File)
	}
	args["caption"] = "other"
	must(t, f.call(f.wrk, shareTool, args, &again))
	if again.Created || again.Caption != "The new page" || f.count("SELECT count(*) FROM requester_files") != 1 {
		t.Fatalf("again %+v %+v", again, again.File)
	}
	audited := func(action string) int { return f.count("SELECT count(*) FROM audit_events WHERE action = ?", action) }
	if audited("attachment.handed_over") != 1 {
		t.Fatalf("%d hand-overs audited", audited("attachment.handed_over"))
	}

	// The item linked to the task shows the file apart from its own attachments, in the version it had.
	mine := f.file("spc_a", "request.txt")
	it, _, err := f.d.Inbox.Create(f.ctx, audit.System, "spc_a", inbox.CreateInput{SourceKind: "operator", SourceID: "op", Body: "please", AttachmentIDs: []string{mine}})
	must(t, err)
	_, err = f.d.Inbox.SetStatus(f.ctx, audit.System, "spc_a", it.ID, it.Version, inbox.StatusInput{Status: "in_progress", LinkedKind: "task", LinkedID: own})
	must(t, err)
	var got inbox.Item
	must(t, f.call(f.ctrl, "spaceman_inbox_get", map[string]any{"item_id": it.ID}, &got))
	if len(got.RequesterFiles) != 1 || got.RequesterFiles[0].AttachmentID != a || got.RequesterFiles[0].TaskID != own || len(got.Attachments) != 1 || got.Attachments[0].ID != mine {
		t.Fatalf("item files %+v, attachments %+v", got.RequesterFiles, got.Attachments)
	}

	back := map[string]any{"task_id": own, "attachment": a}
	must(t, f.call(f.ctrl, takeBackTool, back, nil))
	code(t, f.call(f.ctrl, takeBackTool, back, nil), apperr.CodeNotFound)
	var tk queue.Task
	must(t, f.call(f.ctrl, "spaceman_task_get", map[string]any{"task_id": own}, &tk))
	if len(tk.RequesterFiles) != 0 || audited("attachment.taken_back") != 1 {
		t.Fatalf("after take-back %+v, audited %d", tk.RequesterFiles, audited("attachment.taken_back"))
	}
	code(t, f.call(f.wrk, shareTool, args, nil), apperr.CodeForbidden)
	// The same bytes under a new ID and name are the same file; for another task, or by control, they are not refused.
	same, err := f.d.Attachments.Upload(f.ctx, audit.System, "spc_a", "renamed.png", strings.NewReader("content of shot.png"))
	must(t, err)
	copied := map[string]any{"task_id": own, "attachment": same.ID}
	code(t, f.call(f.wrk, shareTool, copied, nil), apperr.CodeForbidden)
	must(t, f.call(f.wrk, shareTool, map[string]any{"task_id": f.task("spc_a", "", f.wrk.RunID), "attachment": same.ID}, nil))
	must(t, f.call(f.ctrl, shareTool, copied, nil))
	must(t, f.call(f.ctrl, takeBackTool, copied, nil))
	must(t, f.call(f.ctrl, shareTool, args, &again))
	if !again.Created || again.Caption != "other" || again.LinkedItems != 1 || audited("attachment.handed_over") != 4 {
		t.Fatalf("handed over again %+v", again)
	}
}

func TestRequesterFileLimits(t *testing.T) {
	f := newFx(t)
	own := f.task("spc_a", "", f.wrk.RunID)
	var ids []string
	for i := range 21 {
		ids = append(ids, f.file("spc_a", "f"+strconv.Itoa(i)))
	}
	share := func(att, caption string) error {
		return f.call(f.wrk, shareTool, map[string]any{"task_id": own, "attachment": att, "caption": caption}, nil)
	}
	code(t, share(ids[0], strings.Repeat("ž", 501)), apperr.CodeInvalid)
	for _, id := range ids[:20] {
		must(t, share(id, strings.Repeat("ž", 500)))
	}
	code(t, share(ids[20], ""), apperr.CodePrecondition)
	must(t, share(ids[3], "")) // a repeat is no 21st file
	must(t, f.call(f.ctrl, takeBackTool, map[string]any{"task_id": own, "attachment": ids[3]}, nil))
	must(t, share(ids[20], ""))
	var tk queue.Task
	must(t, f.call(f.wrk, "spaceman_task_get", map[string]any{"task_id": own}, &tk))
	if len(tk.RequesterFiles) != 20 || slices.ContainsFunc(tk.RequesterFiles, func(x *requesterfiles.File) bool { return x.AttachmentID == ids[3] }) {
		t.Fatalf("%d files", len(tk.RequesterFiles))
	}
}

// A file that only a response the run may not read refers to can't be handed over, like an unknown one (SM-HUM-009).
func TestRequesterFileHiddenResponseFile(t *testing.T) {
	f := newFx(t)
	own := f.task("spc_a", "", f.wrk.RunID)
	secret := f.file("spc_a", "answer.txt")
	var ask struct {
		ActionID string `json:"action_id"`
	}
	must(t, f.call(f.diag, "spaceman_human_ask", map[string]any{"type": "question", "title": "Which?"}, &ask))
	_, err := f.d.Human.Respond(f.ctx, audit.System, "spc_a", ask.ActionID, 0, human.RespondInput{Outcome: "answered", Response: human.Response{Answer: "this"}, AttachmentIDs: []string{secret}})
	must(t, err)
	code(t, f.call(f.wrk, shareTool, map[string]any{"task_id": own, "attachment": secret}, nil), apperr.CodeInvalid)
	if n := f.count("SELECT count(*) FROM requester_files"); n != 0 {
		t.Fatalf("%d hand-overs", n)
	}
}
