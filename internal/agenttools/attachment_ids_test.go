package agenttools

import (
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/attachments"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/human"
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
