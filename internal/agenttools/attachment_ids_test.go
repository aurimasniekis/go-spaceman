package agenttools

import (
	"slices"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/attachments"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/human"
	"github.com/aurimasniekis/go-spaceman/internal/inbox"
	"github.com/aurimasniekis/go-spaceman/internal/queue"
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
	must(t, f.call(f.ctrl, "spaceman_task_create", map[string]any{"title": "With files", "attachment_ids": []string{attachments.URIScheme + mine.ID}}, &task))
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
	var list []human.Action
	must(t, f.call(f.diag, "spaceman_human_list", map[string]any{"all": true}, &list))
	for _, x := range list {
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
	must(t, f.call(f.ctrl, "spaceman_task_create", map[string]any{"title": "From item", "from_inbox_item": it.ID, "attachment_ids": []string{ids[1], ids[2]}}, &task))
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
