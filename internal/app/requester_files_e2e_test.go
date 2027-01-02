package app_test

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/api"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/auth"
	"github.com/aurimasniekis/go-spaceman/internal/authz"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/queue"
	"github.com/aurimasniekis/go-spaceman/internal/requesterfiles"
)

// ADR-0132 over HTTP: with only own-scoped permissions a token lists and downloads a file handed over for its item. Every
// other ID gets the same 404: another attachment of the space, its own upload, a file for somebody else's item, a file of
// another space, an unknown ID, one that was taken back, and one of a task its item is no longer linked to. A second token
// of the same user sees nothing of it.
func TestRequesterFilesOverHTTP(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	actor := audit.Actor{Type: audit.ActorUser, ID: "usr_test"}
	en, err := h.c.Fleet.CreateNode(ctx, actor, fleet.CreateNodeInput{Name: "node-a"})
	if err != nil {
		t.Fatal(err)
	}
	space := func(slug string) string {
		sp, err := h.c.Fleet.CreateSpace(ctx, actor, fleet.CreateSpaceInput{Slug: slug, Name: slug, NodeID: en.Node.ID})
		if err != nil {
			t.Fatal(err)
		}
		return sp.ID
	}
	alpha, beta := space("alpha"), space("beta")
	base := "/spaces/" + alpha

	full := h.client()
	full.bearer = userToken(t, h.c.Auth, "olga@example.com", []auth.GrantInput{{Role: authz.RoleOperator, Domain: authz.Global}})
	issue := func(name string, perms ...string) *client {
		t.Helper()
		r := full.do("POST", "/tokens", map[string]any{"name": name, "expires_in_days": 30,
			"grants": []map[string]any{{"role": "operator", "domain": "*", "permissions": perms}}})
		expect(t, r, 201)
		var out struct {
			Secret string `json:"secret"`
		}
		r.json(t, &out)
		c := h.client()
		c.bearer = out.Secret
		return c
	}
	intake := []string{"inbox:write", "inbox:read_own", "queue:read_own", "attachment:write", "attachment:read_own"}
	a, b := issue("intake-a", intake...), issue("intake-b", intake...)
	noFiles := issue("no-files", "inbox:write", "inbox:read_own", "queue:read_own")

	type file = requesterfiles.File
	type doc struct {
		ID             string `json:"id"`
		Version        int64  `json:"version"`
		RequesterFiles []file `json:"requester_files"`
		Attachments    []struct {
			ID string `json:"id"`
		} `json:"attachments"`
	}
	post := func(c *client, path string, body map[string]any) doc {
		t.Helper()
		r := c.do("POST", path, body)
		expect(t, r, 201)
		var d doc
		r.json(t, &d)
		return d
	}
	upload := func(c *client, space, name string) string {
		t.Helper()
		r := c.upload("/spaces/"+space+"/attachments", name, []byte("content of "+name))
		expect(t, r, 201)
		var out api.AttachmentOut
		r.json(t, &out)
		return out.ID
	}
	share := func(task, att string) {
		t.Helper()
		if _, err := h.c.RequesterFiles.Share(ctx, actor, alpha, requesterfiles.ShareInput{TaskID: task, AttachmentID: att, Caption: "see"}); err != nil {
			t.Fatal(err)
		}
	}
	get := func(c *client, path string) doc {
		t.Helper()
		r := c.do("GET", path, nil)
		expect(t, r, 200)
		var d doc
		r.json(t, &d)
		return d
	}

	own := upload(a, alpha, "request.txt")
	itemA := post(a, base+"/inbox", map[string]any{"body": "from a", "attachment_ids": []string{own}})
	itemB := post(b, base+"/inbox", map[string]any{"body": "from b"})
	shot, late, forB := upload(full, alpha, "shot.txt"), upload(full, alpha, "late.txt"), upload(full, alpha, "b.txt")
	internal, foreign := upload(full, alpha, "internal.txt"), upload(full, beta, "beta.txt")
	taskB := post(full, base+"/tasks", map[string]any{"title": "b", "from_inbox_item": itemB.ID})
	share(taskB.ID, forB)

	// The hand-over comes before the link: the item shows it once it is linked.
	taskA := post(full, base+"/tasks", map[string]any{"title": "a"})
	share(taskA.ID, shot)
	if d := get(a, base+"/inbox/"+itemA.ID); len(d.RequesterFiles) != 0 {
		t.Fatalf("not linked yet: %+v", d.RequesterFiles)
	}
	link := func(task string) {
		t.Helper()
		expect(t, full.do("POST", base+"/inbox/"+itemA.ID+"/status", map[string]any{"status": "in_progress", "linked_kind": "task", "linked_id": task},
			"If-Match", api.ETag(get(full, base+"/inbox/"+itemA.ID).Version)), 200)
	}

	// refused compares everything a caller sees with the answer for an unknown ID.
	refused := func(c *client, why, space, id string) {
		t.Helper()
		for _, tail := range []string{"", "/content"} {
			got, unknown := c.raw("GET", "/spaces/"+space+"/attachments/"+id+tail, nil), c.raw("GET", "/spaces/"+space+"/attachments/att_unknown"+tail, nil)
			for _, r := range []*resp{&got, &unknown} {
				r.header = maps.Clone(r.header)
				for _, k := range []string{"Date", "X-Request-Id"} {
					r.header.Del(k)
				}
				if p := r.problem(t); r.status != 404 || p.Code != "not_found" {
					t.Fatalf("%s%s: %d %s", why, tail, r.status, r.body)
				}
			}
			if string(got.body) != string(unknown.body) || !maps.EqualFunc(got.header, unknown.header, slices.Equal[[]string]) {
				t.Fatalf("%s%s differs from an unknown ID:\n%v %s\n%v %s", why, tail, got.header, got.body, unknown.header, unknown.body)
			}
		}
	}
	refused(a, "not linked yet", alpha, shot)
	link(taskA.ID)

	d := get(a, base+"/inbox/"+itemA.ID)
	if len(d.RequesterFiles) != 1 || len(d.Attachments) != 1 || d.Attachments[0].ID != own {
		t.Fatalf("item %+v", d)
	}
	f := d.RequesterFiles[0]
	if f.AttachmentID != shot || f.TaskID != taskA.ID || f.Name != "shot.txt" || f.Size != 19 || f.MIME == "" || len(f.SHA256) != 64 || f.Caption != "see" || f.HandedOverAt.IsZero() {
		t.Fatalf("file %+v", f)
	}
	if td := get(a, base+"/tasks/"+taskA.ID); len(td.RequesterFiles) != 1 || td.RequesterFiles[0] != f || len(td.Attachments) != 0 {
		t.Fatalf("task %+v", td)
	}
	// Who handed it over is the space's business: left out for the requester, there for a full read, in every view.
	if f.HandedOverBy != "" {
		t.Fatalf("the requester sees who handed it over: %+v", f)
	}
	// The list reads the files of all its tasks at once, so it needs a space with two or more.
	listed := func(c *client) []file {
		t.Helper()
		r := c.do("GET", base+"/tasks", nil)
		expect(t, r, 200)
		var out struct {
			Tasks []doc `json:"tasks"`
		}
		r.json(t, &out)
		for _, d := range out.Tasks {
			if d.ID == taskA.ID {
				return d.RequesterFiles
			}
		}
		t.Fatalf("task list without the task: %s", r.body)
		return nil
	}
	if all := get(full, base+"/tasks"+"/"+taskB.ID); len(all.RequesterFiles) != 1 {
		t.Fatalf("second task with a file: %+v", all)
	}
	if l := listed(a); len(l) != 1 || l[0] != f {
		t.Fatalf("task list of the requester: %+v", l)
	}
	if l := listed(full); len(l) != 1 || l[0].AttachmentID != shot || l[0].HandedOverBy != actor.ID {
		t.Fatalf("task list with full read: %+v", l)
	}
	if l := a.do("GET", base+"/inbox", nil); l.status != 200 || strings.Contains(string(l.body), "handed_over_by") {
		t.Fatalf("inbox list of the requester: %d %s", l.status, l.body)
	}
	// A status change answers with the item: a token that may link its item (queue:read) but still reads only its own
	// inbox items gets no run ID there either.
	linker := issue("linker", "inbox:write", "inbox:read_own", "queue:read")
	mine := post(linker, base+"/inbox", map[string]any{"body": "from the linker"})
	r := linker.do("POST", base+"/inbox/"+mine.ID+"/status", map[string]any{"status": "in_progress", "linked_kind": "task", "linked_id": taskA.ID},
		"If-Match", api.ETag(mine.Version))
	expect(t, r, 200)
	if body := string(r.body); !strings.Contains(body, shot) || strings.Contains(body, "handed_over_by") {
		t.Fatalf("status change of an own-scoped token: %s", body)
	}
	for _, path := range []string{base + "/inbox/" + itemA.ID, base + "/tasks/" + taskA.ID} {
		if d := get(full, path); len(d.RequesterFiles) != 1 || d.RequesterFiles[0].HandedOverBy != actor.ID {
			t.Fatalf("%s: %+v", path, d.RequesterFiles)
		}
	}
	// Task writes answer with the whole task: a token that may write the queue but not read it gets no run ID from any.
	writer := issue("writer", "queue:write", "queue:read_own")
	policy := map[string]any{"max_active": 2, "incident_insertion": "top", "incident_preempts": true, "escalation_reorders": false,
		"incident_workers": "pause", "incident_resume": "manual", "version": 0}
	expect(t, full.do("PUT", base+"/queue/policy", policy), 200)
	work := post(full, base+"/tasks", map[string]any{"title": "work", "status": "ready"})
	share(work.ID, shot)
	task := base + "/tasks/" + work.ID
	write := func(c *client, method, path string, body map[string]any, hidden bool) {
		t.Helper()
		var header []string
		if body["status"] != nil || body["title"] != nil || body["decision"] != nil {
			header = []string{"If-Match", api.ETag(get(full, task).Version)}
		}
		r := c.do(method, path, body, header...)
		expect(t, r, 200)
		if got := string(r.body); !strings.Contains(got, shot) || strings.Contains(got, "handed_over_by") == hidden {
			t.Fatalf("%s %s: %s", method, path, got)
		}
	}
	write(writer, "POST", task+"/status", map[string]any{"status": "running"}, true)
	write(writer, "POST", task+"/escalate", map[string]any{"reason": "soon"}, true)
	write(writer, "POST", task+"/move", map[string]any{"to": "top"}, true)
	write(writer, "PUT", task+"/dependencies", map[string]any{"depends_on": []string{}}, true)
	write(writer, "PUT", task, map[string]any{"title": "work", "objective": "", "acceptance": "", "priority": "high", "exclusions": []string{}}, true)
	write(full, "POST", task+"/move", map[string]any{"to": "top"}, false)
	post(full, base+"/tasks", map[string]any{"title": "outage", "kind": "incident", "status": "ready"}) // preempts work
	write(writer, "POST", task+"/resume", nil, true)
	// An untrusted source's incident is a proposal the writer decides.
	prop, _, err := h.c.Queue.Create(ctx, actor, alpha, queue.CreateInput{Title: "proposal", Kind: "incident", Status: queue.Ready,
		Triggers: []string{"subscription:sub_00000000000000000000000000"}})
	if err != nil {
		t.Fatal(err)
	}
	task = base + "/tasks/" + prop.ID
	share(prop.ID, shot)
	write(writer, "POST", task+"/incident", map[string]any{"decision": "dismiss"}, true)

	expect(t, a.do("GET", base+"/attachments/"+shot, nil), 200)
	content := a.raw("GET", base+"/attachments/"+shot+"/content", nil)
	expect(t, content, 200)
	if string(content.body) != "content of shot.txt" || content.header.Get("Cache-Control") != "private, no-cache" {
		t.Fatalf("content %q %v", content.body, content.header)
	}

	refused(a, "another attachment of the space", alpha, internal)
	refused(a, "its own upload", alpha, own)
	refused(a, "a file for another token's item", alpha, forB)
	refused(a, "a file of another space", alpha, foreign)
	refused(a, "a file of another space, asked there", beta, foreign)
	refused(a, "a handed-over file asked in another space", beta, shot)
	refused(b, "another token of the same user", alpha, shot)
	expect(t, b.do("GET", base+"/inbox/"+itemA.ID, nil), 404)
	expect(t, b.do("GET", base+"/tasks/"+taskA.ID, nil), 404)
	expect(t, noFiles.do("GET", base+"/attachments/"+shot, nil), 404)
	if r := noFiles.raw("GET", base+"/attachments/"+shot+"/content", nil); r.status != 404 {
		t.Fatalf("without attachment:read_own: %d", r.status)
	}
	// attachment:read still reads everything, cached as before.
	if r := full.raw("GET", base+"/attachments/"+internal+"/content", nil); r.status != 200 || r.header.Get("Cache-Control") != "private, max-age=3600" {
		t.Fatalf("full read %d %v", r.status, r.header)
	}

	// Taking back needs queue:write, and is not found when nothing is handed over.
	share(taskA.ID, late)
	back := func(c *client, task, att string) int {
		t.Helper()
		return c.do("DELETE", base+"/tasks/"+task+"/requester-files/"+att, nil).status
	}
	if s := back(a, taskA.ID, shot); s != 403 && s != 404 {
		t.Fatalf("the requester took a file back: %d", s)
	}
	if s := back(full, taskB.ID, shot); s != 404 {
		t.Fatalf("a file of another task: %d", s)
	}
	expect(t, a.do("GET", base+"/attachments/"+shot, nil), 200)
	if s := back(full, taskA.ID, shot); s != 204 {
		t.Fatalf("take back: %d", s)
	}
	if s := back(full, taskA.ID, shot); s != 404 {
		t.Fatalf("take back twice: %d", s)
	}
	refused(a, "a file that was taken back", alpha, shot)
	if d := get(a, base+"/inbox/"+itemA.ID); len(d.RequesterFiles) != 1 || d.RequesterFiles[0].AttachmentID != late {
		t.Fatalf("after the take-back %+v", d.RequesterFiles)
	}
	expect(t, full.do("GET", base+"/attachments/"+shot, nil), 200)

	// Linked to b's task instead, the item shows that task's files, and no longer those of the first.
	link(taskB.ID)
	refused(a, "a file of the task it was linked to before", alpha, late)
	expect(t, a.do("GET", base+"/attachments/"+forB, nil), 200)
	expect(t, b.do("GET", base+"/attachments/"+forB, nil), 200)
}

// ADR-0132 over HTTP, for a token with only the own permissions: both lists of its item are there when empty, a file taken
// back moves from the first to the second and back again, and a status change keeps the link unless it says otherwise.
func TestRequesterFilesTakenBackAndLinkOverHTTP(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	actor := audit.Actor{Type: audit.ActorUser, ID: "usr_test"}
	en, err := h.c.Fleet.CreateNode(ctx, actor, fleet.CreateNodeInput{Name: "node-a"})
	if err != nil {
		t.Fatal(err)
	}
	sp, err := h.c.Fleet.CreateSpace(ctx, actor, fleet.CreateSpaceInput{Slug: "alpha", Name: "alpha", NodeID: en.Node.ID})
	if err != nil {
		t.Fatal(err)
	}
	base := "/spaces/" + sp.ID
	full := h.client()
	full.bearer = userToken(t, h.c.Auth, "olga@example.com", []auth.GrantInput{{Role: authz.RoleOperator, Domain: authz.Global}})
	issue := func(name string, perms ...string) *client {
		t.Helper()
		r := full.do("POST", "/tokens", map[string]any{"name": name, "expires_in_days": 30,
			"grants": []map[string]any{{"role": "operator", "domain": "*", "permissions": perms}}})
		expect(t, r, 201)
		var out struct {
			Secret string `json:"secret"`
		}
		r.json(t, &out)
		c := h.client()
		c.bearer = out.Secret
		return c
	}
	own := issue("intake", "inbox:write", "inbox:read_own", "queue:read_own", "attachment:read_own")

	type doc struct {
		ID         string                   `json:"id"`
		Version    int64                    `json:"version"`
		Status     string                   `json:"status"`
		LinkedKind string                   `json:"linked_kind"`
		LinkedID   string                   `json:"linked_id"`
		Files      []requesterfiles.File    `json:"requester_files"`
		TakenBack  []map[string]interface{} `json:"requester_files_taken_back"`
	}
	create := func(c *client, path string, body map[string]any) doc {
		t.Helper()
		r := c.do("POST", path, body)
		expect(t, r, 201)
		var d doc
		r.json(t, &d)
		return d
	}
	item := create(own, base+"/inbox", map[string]any{"body": "please"})
	path := base + "/inbox/" + item.ID
	get := func(c *client) doc {
		t.Helper()
		r := c.do("GET", path, nil)
		expect(t, r, 200)
		var d doc
		r.json(t, &d)
		// Present also when empty: a missing field would decode to nil.
		if d.Files == nil || d.TakenBack == nil {
			t.Fatalf("lists missing: %s", r.body)
		}
		return d
	}
	setStatus := func(c *client, body map[string]any) resp {
		t.Helper()
		return c.do("POST", path+"/status", body, "If-Match", api.ETag(get(full).Version))
	}
	// files checks which of the two lists of the requester's item the file is in.
	files := func(why string, handed, takenBack []string, task string) {
		t.Helper()
		d := get(own)
		var got, back []string
		for _, f := range d.Files {
			got = append(got, f.AttachmentID)
		}
		for _, f := range d.TakenBack {
			if len(f) != 3 || f["task_id"] != task || f["taken_back_at"] == "" {
				t.Fatalf("%s: taken back entry %v", why, f)
			}
			back = append(back, f["attachment_id"].(string))
		}
		if !slices.Equal(got, handed) || !slices.Equal(back, takenBack) {
			t.Fatalf("%s: files %v, taken back %v; want %v, %v", why, got, back, handed, takenBack)
		}
	}
	files("fresh item", nil, nil, "")
	if l := own.do("GET", base+"/inbox", nil); l.status != 200 || strings.Contains(string(l.body), "requester_files") {
		t.Fatalf("list: %d %s", l.status, l.body)
	}

	first := create(full, base+"/tasks", map[string]any{"title": "first"})
	second := create(full, base+"/tasks", map[string]any{"title": "second"})
	r := full.upload(base+"/attachments", "shot.txt", []byte("shot"))
	expect(t, r, 201)
	var att api.AttachmentOut
	r.json(t, &att)
	share := func() {
		t.Helper()
		if _, err := h.c.RequesterFiles.Share(ctx, actor, sp.ID, requesterfiles.ShareInput{TaskID: first.ID, AttachmentID: att.ID, Caption: "secret words"}); err != nil {
			t.Fatal(err)
		}
	}
	share()
	expect(t, setStatus(full, map[string]any{"status": "in_progress", "linked_kind": "task", "linked_id": first.ID}), 200)
	files("handed over", []string{att.ID}, nil, first.ID)

	expect(t, full.do("DELETE", base+"/tasks/"+first.ID+"/requester-files/"+att.ID, nil), 204)
	files("taken back", nil, []string{att.ID}, first.ID)
	expect(t, own.do("GET", base+"/attachments/"+att.ID, nil), 404)
	expect(t, own.do("GET", base+"/attachments/"+att.ID+"/content", nil), 404)
	share()
	files("handed over again", []string{att.ID}, nil, first.ID)

	// Done without naming the task, by someone who may not link: the link and the files stay.
	kept := func(c *client, status string) {
		t.Helper()
		r := setStatus(c, map[string]any{"status": status})
		expect(t, r, 200)
		var d doc
		r.json(t, &d)
		if d.Status != status || d.LinkedKind != "task" || d.LinkedID != first.ID || len(d.Files) != 1 || d.TakenBack == nil {
			t.Fatalf("%s without a link: %s", status, r.body)
		}
	}
	kept(full, "done")
	kept(own, "new")
	kept(own, "done")
	files("done", []string{att.ID}, nil, first.ID)
	expect(t, own.do("GET", base+"/attachments/"+att.ID, nil), 200)
	expect(t, own.do("GET", base+"/tasks/"+first.ID, nil), 200)
	// Setting a link still needs queue:read, the same link too.
	expect(t, setStatus(own, map[string]any{"status": "done", "linked_kind": "task", "linked_id": first.ID}), 403)

	expect(t, setStatus(full, map[string]any{"status": "done", "unlink": true, "linked_kind": "task", "linked_id": second.ID}), 422)
	expect(t, setStatus(full, map[string]any{"status": "done", "linked_kind": "task", "linked_id": second.ID}), 200)
	if d := get(own); d.LinkedID != second.ID {
		t.Fatalf("replaced: %+v", d)
	}
	files("linked to another task", nil, nil, second.ID)
	expect(t, own.do("GET", base+"/attachments/"+att.ID, nil), 404)

	expect(t, setStatus(full, map[string]any{"status": "done", "unlink": true}), 200)
	if d := get(own); d.LinkedKind != "" || d.LinkedID != "" {
		t.Fatalf("unlinked: %+v", d)
	}
	files("unlinked", nil, nil, "")
	expect(t, own.do("GET", base+"/tasks/"+second.ID, nil), 404)
}
