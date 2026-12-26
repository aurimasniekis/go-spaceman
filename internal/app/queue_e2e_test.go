package app_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/api"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/inbox"
	"github.com/aurimasniekis/go-spaceman/internal/queue"
)

// SM-QUEUE-*, SM-INBOX-003 over HTTP: an inbox item becomes a task (the item is linked and done), operator moves,
// the next eligible task with skip reasons, If-Match on state changes, and read-only viewers.
func TestQueueOverHTTP(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	rootSecret, _, _ := h.c.Auth.IssueRootToken(ctx)
	root := h.client()
	root.bearer = rootSecret
	actor := audit.Actor{Type: audit.ActorUser, ID: "usr_test"}
	en, _ := h.c.Fleet.CreateNode(ctx, actor, fleet.CreateNodeInput{Name: "node-a"})
	sp, err := h.c.Fleet.CreateSpace(ctx, actor, fleet.CreateSpaceInput{Slug: "alpha", Name: "Alpha", NodeID: en.Node.ID})
	if err != nil {
		t.Fatal(err)
	}
	base := "/spaces/" + sp.ID

	var item inbox.Item
	root.do("POST", base+"/inbox", map[string]any{"body": "Add rate limiting to the refunds API"}).json(t, &item)
	r := root.do("POST", base+"/tasks", map[string]any{"title": "Rate-limit refunds", "status": "ready", "from_inbox_item": item.ID,
		"acceptance": "- [ ] 429 after 100 requests/min"})
	expect(t, r, 201)
	var task queue.Task
	r.json(t, &task)
	if task.OriginKind != "inbox_item" || task.OriginID != item.ID || r.header.Get("ETag") != `"1"` {
		t.Fatalf("task %+v", task)
	}
	var linked inbox.Item
	root.do("GET", base+"/inbox/"+item.ID, nil).json(t, &linked)
	if linked.Status != "done" || linked.LinkedKind != "task" || linked.LinkedID != task.ID {
		t.Fatalf("inbox item not linked: %+v", linked)
	}

	var b queue.Task
	root.do("POST", base+"/tasks", map[string]any{"title": "Upgrade Go", "status": "ready", "priority": "high"}).json(t, &b)
	var q api.QueueOut
	root.do("GET", base+"/tasks", nil).json(t, &q)
	if len(q.Tasks) != 2 || q.Tasks[0].ID != b.ID || q.Policy.MaxActive != 1 {
		t.Fatalf("queue %+v", q)
	}
	expect(t, root.do("POST", base+"/tasks/"+b.ID+"/move", map[string]any{"to": "bottom"}), 200)
	root.do("GET", base+"/tasks", nil).json(t, &q)
	if q.Tasks[0].ID != task.ID || !q.Tasks[1].Manual {
		t.Fatalf("after move %+v", q.Tasks)
	}
	// If-Match on move is optional: the move above sent none and went through (version 1 → 2). A stale version is a
	// 409 precondition_failed and moves nothing; the current one is honoured; a malformed one is refused.
	expect(t, root.do("POST", base+"/tasks/"+b.ID+"/move", map[string]any{"to": "top"}, "If-Match", `"1"`), 409)
	root.do("GET", base+"/tasks", nil).json(t, &q)
	if q.Tasks[0].ID != task.ID {
		t.Fatalf("a refused move changed the queue: %+v", q.Tasks)
	}
	expect(t, root.do("POST", base+"/tasks/"+b.ID+"/move", map[string]any{"to": "top"}, "If-Match", "abc"), 422)
	expect(t, root.do("POST", base+"/tasks/"+b.ID+"/move", map[string]any{"to": "top"}, "If-Match", `"2"`), 200)
	root.do("GET", base+"/tasks", nil).json(t, &q)
	if q.Tasks[0].ID != b.ID {
		t.Fatalf("a matching move did not place the task: %+v", q.Tasks)
	}
	expect(t, root.do("POST", base+"/tasks/"+b.ID+"/move", map[string]any{"to": "bottom"}), 200)
	expect(t, root.do("POST", base+"/tasks/"+task.ID+"/blockers", map[string]any{"kind": "external", "note": "waiting for the API gateway upgrade"}), 200)
	var sel queue.Selection
	root.do("GET", base+"/queue/next?record=true", nil).json(t, &sel)
	if sel.Selected == nil || sel.Selected.ID != b.ID || len(sel.Skipped) != 1 || sel.Skipped[0].TaskID != task.ID {
		t.Fatalf("next %+v", sel)
	}
	expect(t, root.do("POST", base+"/tasks/"+b.ID+"/status", map[string]any{"status": "running"}), 428)
	expect(t, root.do("POST", base+"/tasks/"+b.ID+"/status", map[string]any{"status": "running"}, "If-Match", `"4"`), 200)

	expect(t, root.do("POST", "/users", map[string]any{"email": "vic@example.com", "display_name": "Vic", "password": "correct horse battery staple",
		"grants": []map[string]string{{"role": "viewer", "domain": sp.ID}}}), 201)
	viewer := h.client()
	viewer.bearer = loginAndIssueToken(t, h, "vic@example.com", []map[string]string{{"role": "viewer", "domain": sp.ID}})
	expect(t, viewer.do("GET", base+"/tasks", nil), 200)
	expect(t, viewer.do("POST", base+"/tasks/"+task.ID+"/move", map[string]any{"to": "top"}), 403)
}

// A task made from an inbox item that would carry more than 20 attachments in all is refused, not cut to 20.
func TestCreateTaskFromInboxItemOverAttachmentCapHTTP(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	rootSecret, _, _ := h.c.Auth.IssueRootToken(ctx)
	root := h.client()
	root.bearer = rootSecret
	actor := audit.Actor{Type: audit.ActorUser, ID: "usr_test"}
	en, _ := h.c.Fleet.CreateNode(ctx, actor, fleet.CreateNodeInput{Name: "node-a"})
	sp, err := h.c.Fleet.CreateSpace(ctx, actor, fleet.CreateSpaceInput{Slug: "alpha", Name: "Alpha", NodeID: en.Node.ID})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for i := range 21 {
		a, err := h.c.Attachments.Upload(ctx, actor, sp.ID, fmt.Sprintf("f%d.txt", i), strings.NewReader(fmt.Sprintf("content %d", i)))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, a.ID)
	}
	base := "/spaces/" + sp.ID
	var item inbox.Item
	root.do("POST", base+"/inbox", map[string]any{"body": "many files", "attachment_ids": ids[:20]}).json(t, &item)
	expect(t, root.do("POST", base+"/tasks", map[string]any{"title": "Too many", "from_inbox_item": item.ID, "attachment_ids": ids[20:]}), 422)
	var t2 queue.Task
	r := root.do("POST", base+"/tasks", map[string]any{"title": "Exactly 20", "from_inbox_item": item.ID, "attachment_ids": ids[:1]})
	expect(t, r, 201)
	r.json(t, &t2)
	if len(t2.Attachments) != 20 {
		t.Fatalf("task attachments %d, want 20", len(t2.Attachments))
	}
}
