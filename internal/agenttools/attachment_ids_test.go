package agenttools

import (
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/attachments"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/human"
	"github.com/aurimasniekis/go-spaceman/internal/inbox"
	"github.com/aurimasniekis/go-spaceman/internal/queue"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

func TestAttachmentIDsOnHumanAskAndTaskCreate(t *testing.T) {
	f := newFx(t)
	up := func(space, name string) *attachments.Attachment {
		a, err := f.d.Attachments.Upload(f.ctx, audit.System, space, name, strings.NewReader("content of "+name))
		must(t, err)
		return a
	}
	mine, mine2, other := up("spc_a", "a.txt"), up("spc_a", "b.txt"), up("spc_b", "c.txt")

	// human_ask: a bare ID and the spaceman:// form both land on the action, visible through human_get.
	var ask struct {
		ActionID string `json:"action_id"`
	}
	must(t, f.call(f.wrk, "spaceman_human_ask", map[string]any{"type": "question", "title": "Which one?",
		"attachment_ids": []string{mine.ID, attachments.URIScheme + mine2.ID}}, &ask))
	var act human.Action
	must(t, f.call(f.wrk, "spaceman_human_get", map[string]any{"action_id": ask.ActionID}, &act))
	if len(act.Attachments) != 2 || act.Attachments[0].Name == "" || act.Attachments[0].Size == 0 {
		t.Fatalf("action attachments %+v", act.Attachments)
	}

	// task_create (control only).
	var task queue.Task
	must(t, f.call(f.ctrl, "spaceman_task_create", map[string]any{"view": "full", "title": "With files", "attachment_ids": []string{attachments.URIScheme + mine.ID}}, &task))
	var got queue.Task
	must(t, f.call(f.ctrl, "spaceman_task_get", map[string]any{"task_id": task.ID}, &got))
	if len(got.Attachments) != 1 || got.Attachments[0].ID != mine.ID {
		t.Fatalf("task attachments %+v", got.Attachments)
	}

	// Another space's attachment, an unknown one and more than 20 are refused.
	code(t, f.call(f.wrk, "spaceman_human_ask", map[string]any{"type": "question", "title": "x", "attachment_ids": []string{other.ID}}, nil), apperr.CodeInvalid)
	code(t, f.call(f.ctrl, "spaceman_task_create", map[string]any{"title": "x", "attachment_ids": []string{other.ID}}, nil), apperr.CodeInvalid)
	code(t, f.call(f.ctrl, "spaceman_task_create", map[string]any{"title": "x", "attachment_ids": []string{"att_missing"}}, nil), apperr.CodeInvalid)
	many := make([]string, 21)
	for i := range many {
		many[i] = mine.ID
	}
	code(t, f.call(f.wrk, "spaceman_human_ask", map[string]any{"type": "question", "title": "y", "attachment_ids": many}, nil), apperr.CodeInvalid)
	code(t, f.call(f.ctrl, "spaceman_task_create", map[string]any{"title": "y", "attachment_ids": many}, nil), apperr.CodeInvalid)
}

// A response's attachments are part of the response: only the requesting run (and control) sees them (SM-HUM-009).
func TestResponseAttachmentsHiddenFromUnrelatedRuns(t *testing.T) {
	f := newFx(t)
	a, err := f.d.Attachments.Upload(f.ctx, audit.System, "spc_a", "answer.png", strings.NewReader("content"))
	must(t, err)
	var ask struct {
		ActionID string `json:"action_id"`
	}
	must(t, f.call(f.wrk, "spaceman_human_ask", map[string]any{"type": "question", "title": "Which?"}, &ask))
	_, err = f.d.Human.Respond(f.ctx, audit.System, "spc_a", ask.ActionID, 0, human.RespondInput{Outcome: "answered", Response: human.Response{Answer: "this"}, AttachmentIDs: []string{a.ID}})
	must(t, err)

	var mine, theirs human.Action
	must(t, f.call(f.wrk, "spaceman_human_get", map[string]any{"action_id": ask.ActionID}, &mine))
	must(t, f.call(f.diag, "spaceman_human_get", map[string]any{"action_id": ask.ActionID}, &theirs))
	if mine.ResponseHidden || len(mine.ResponseAttachments) != 1 || mine.ResponseAttachments[0].ID != a.ID {
		t.Fatalf("requester %+v", mine)
	}
	if !theirs.ResponseHidden || len(theirs.ResponseAttachments) != 0 {
		t.Fatalf("unrelated run sees response attachments: %+v", theirs)
	}
	var list struct {
		Actions []human.Action `json:"actions"`
	}
	must(t, f.call(f.diag, "spaceman_human_list", map[string]any{"all": true, "view": "full"}, &list))
	for _, x := range list.Actions {
		if x.ID == ask.ActionID && (!x.ResponseHidden || len(x.ResponseAttachments) != 0) {
			t.Fatalf("human_list leaks response attachments: %+v", x)
		}
	}
}

// from_inbox_item copies the item's attachments, merged with attachment_ids, de-duplicated and capped at 20 (as the REST API does).
func TestTaskCreateFromInboxItemCopiesAttachments(t *testing.T) {
	f := newFx(t)
	var ids []string
	for i := range 3 {
		a, err := f.d.Attachments.Upload(f.ctx, audit.System, "spc_a", "f"+string(rune('a'+i))+".txt", strings.NewReader("x"+string(rune('a'+i))))
		must(t, err)
		ids = append(ids, a.ID)
	}
	it, _, err := f.d.Inbox.Create(f.ctx, audit.System, "spc_a", inbox.CreateInput{SourceKind: "operator", SourceID: "op", Body: "see files", AttachmentIDs: ids[:2]})
	must(t, err)
	var task queue.Task
	must(t, f.call(f.ctrl, "spaceman_task_create", map[string]any{"view": "full", "title": "From item", "from_inbox_item": it.ID, "attachment_ids": []string{ids[1], ids[2]}}, &task))
	var got queue.Task
	must(t, f.call(f.ctrl, "spaceman_task_get", map[string]any{"task_id": task.ID}, &got))
	var have []string
	for _, a := range got.Attachments {
		have = append(have, a.ID)
	}
	slices.Sort(have)
	want := slices.Clone(ids)
	slices.Sort(want)
	if !slices.Equal(have, want) {
		t.Fatalf("task attachments %v, want %v", have, want)
	}
}

// A repeated dedup_key returns the existing action and ignores the new attachment_ids.
func TestDedupKeyIgnoresNewAttachments(t *testing.T) {
	f := newFx(t)
	a, err := f.d.Attachments.Upload(f.ctx, audit.System, "spc_a", "late.txt", strings.NewReader("late"))
	must(t, err)
	var first, second struct {
		ActionID string `json:"action_id"`
		Created  bool   `json:"created"`
	}
	args := map[string]any{"type": "question", "title": "Dedup", "dedup_key": "dk-att"}
	must(t, f.call(f.wrk, "spaceman_human_ask", args, &first))
	args["attachment_ids"] = []string{a.ID}
	must(t, f.call(f.wrk, "spaceman_human_ask", args, &second))
	var act human.Action
	must(t, f.call(f.wrk, "spaceman_human_get", map[string]any{"action_id": first.ActionID}, &act))
	if second.Created || second.ActionID != first.ActionID || len(act.Attachments) != 0 {
		t.Fatalf("second %+v, attachments %+v", second, act.Attachments)
	}
}

// More than 20 attachments after merging an inbox item's with the given ones are refused, never cut silently.
func TestTaskCreateFromInboxItemRefusesOverTheCap(t *testing.T) {
	f := newFx(t)
	var ids []string
	for i := range 21 {
		a, err := f.d.Attachments.Upload(f.ctx, audit.System, "spc_a", "n"+strconv.Itoa(i)+".txt", strings.NewReader("x"+strconv.Itoa(i)))
		must(t, err)
		ids = append(ids, a.ID)
	}
	it, _, err := f.d.Inbox.Create(f.ctx, audit.System, "spc_a", inbox.CreateInput{SourceKind: "operator", SourceID: "op", Body: "many", AttachmentIDs: ids[:20]})
	must(t, err)
	code(t, f.call(f.ctrl, "spaceman_task_create", map[string]any{"title": "Over", "from_inbox_item": it.ID, "attachment_ids": []string{ids[20]}}, nil), apperr.CodeInvalid)
	// Exactly 20 in all (a duplicate adds nothing) is fine.
	var task queue.Task
	must(t, f.call(f.ctrl, "spaceman_task_create", map[string]any{"view": "full", "title": "Exact", "from_inbox_item": it.ID, "attachment_ids": []string{ids[0]}}, &task))
	var got queue.Task
	must(t, f.call(f.ctrl, "spaceman_task_get", map[string]any{"task_id": task.ID}, &got))
	if len(got.Attachments) != 20 {
		t.Fatalf("task attachments %d, want 20", len(got.Attachments))
	}
}

// spaceman_attachment_get hides a file that only a response (or comment) the run may not read refers to; any visible
// reference, or none, keeps it readable.
func TestAttachmentGetHiddenResponseAttachments(t *testing.T) {
	f := newFx(t)
	up := func(name string) *attachments.Attachment {
		a, err := f.d.Attachments.Upload(f.ctx, audit.System, "spc_a", name, strings.NewReader("secret "+name))
		must(t, err)
		return a
	}
	resp, shared, comment, loose := up("resp.txt"), up("shared.txt"), up("comment.txt"), up("loose.txt")
	var ask struct {
		ActionID string `json:"action_id"`
	}
	must(t, f.call(f.wrk, "spaceman_human_ask", map[string]any{"type": "question", "title": "Which?", "attachment_ids": []string{shared.ID}}, &ask))
	_, err := f.d.Human.Respond(f.ctx, audit.System, "spc_a", ask.ActionID, 0, human.RespondInput{Outcome: "answered", Response: human.Response{Answer: "this"},
		AttachmentIDs: []string{resp.ID, shared.ID}})
	must(t, err)
	_, err = f.d.Human.Comment(f.ctx, audit.System, "spc_a", ask.ActionID, human.CommentInput{Body: "note", AttachmentIDs: []string{comment.ID}})
	must(t, err)

	get := func(r *fleet.RunPrincipal, id string) error {
		return f.call(r, "spaceman_attachment_get", map[string]any{"attachment": attachments.URIScheme + id}, nil)
	}
	for _, id := range []string{resp.ID, comment.ID} {
		must(t, get(f.wrk, id))  // the requester
		must(t, get(f.ctrl, id)) // control
		code(t, get(f.diag, id), apperr.CodeNotFound)
	}
	must(t, get(f.diag, shared.ID)) // also on the visible request
	must(t, get(f.diag, loose.ID))  // unreferenced
}

// hiddenResponseFile answers an action f.wrk asked with an attachment, so only f.wrk (and control) may read the file.
func hiddenResponseFile(t *testing.T, f *fx) (actionID string, att *attachments.Attachment) {
	t.Helper()
	att, err := f.d.Attachments.Upload(f.ctx, audit.System, "spc_a", "secret.txt", strings.NewReader("secret"))
	must(t, err)
	var ask struct {
		ActionID string `json:"action_id"`
	}
	must(t, f.call(f.wrk, "spaceman_human_ask", map[string]any{"type": "question", "title": "Which?"}, &ask))
	_, err = f.d.Human.Respond(f.ctx, audit.System, "spc_a", ask.ActionID, 0, human.RespondInput{Outcome: "answered", Response: human.Response{Answer: "this"}, AttachmentIDs: []string{att.ID}})
	must(t, err)
	return ask.ActionID, att
}

// A run cannot unhide a file by attaching it to something of its own: every tool taking attachment_ids refuses a hidden
// ID with the error of a foreign or unknown attachment, and the file stays not found.
func TestHiddenAttachmentCannotBeUnhiddenByAttaching(t *testing.T) {
	f := newFx(t)
	_, att := hiddenResponseFile(t, f)
	other, err := f.d.Attachments.Upload(f.ctx, audit.System, "spc_b", "other.txt", strings.NewReader("o"))
	must(t, err)
	get := func() error {
		return f.call(f.diag, "spaceman_attachment_get", map[string]any{"attachment": att.ID}, nil)
	}
	code(t, get(), apperr.CodeNotFound)

	refuse := func(tool string, args map[string]any) {
		t.Helper()
		hidden := f.call(f.diag, tool, args, nil)
		code(t, hidden, apperr.CodeInvalid)
		args["attachment_ids"] = []string{other.ID}
		foreign := f.call(f.diag, tool, args, nil)
		code(t, foreign, apperr.CodeInvalid)
		// Same wording, so the refusal does not confirm the file exists.
		if strings.ReplaceAll(hidden.Error(), att.ID, "X") != strings.ReplaceAll(foreign.Error(), other.ID, "X") {
			t.Fatalf("%s: hidden %q differs from foreign %q", tool, hidden, foreign)
		}
	}
	refuse("spaceman_human_ask", map[string]any{"type": "question", "title": "x", "attachment_ids": []string{att.ID}})
	refuse("spaceman_human_ask", map[string]any{"type": "question", "title": "x", "attachment_ids": []string{attachments.URIScheme + att.ID}})
	code(t, get(), apperr.CodeNotFound)

	// The requester itself and control still read it.
	must(t, f.call(f.wrk, "spaceman_attachment_get", map[string]any{"attachment": att.ID}, nil))
	must(t, f.call(f.ctrl, "spaceman_attachment_get", map[string]any{"attachment": att.ID}, nil))
}

// A reference whose action or comment is gone shows nothing, so a file left only with orphaned references stays hidden.
func TestOrphanedReferenceStaysHidden(t *testing.T) {
	f := newFx(t)
	actionID, att := hiddenResponseFile(t, f)
	must(t, f.s.W().TxNamed(f.ctx, "orphan", func(tx *store.Tx) error {
		_, err := tx.SQL.ExecContext(f.ctx, `DELETE FROM human_actions WHERE id = ?`, actionID)
		return err
	}))
	hidden, err := f.d.Human.AttachmentHidden(f.ctx, "spc_a", human.Viewer{RunID: "run_d", InstanceID: "ins_run_d"}, att.ID)
	must(t, err)
	if !hidden {
		t.Fatal("a file with only an orphaned reference became readable")
	}
	code(t, f.call(f.diag, "spaceman_attachment_get", map[string]any{"attachment": att.ID}, nil), apperr.CodeNotFound)
}
