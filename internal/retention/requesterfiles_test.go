package retention

import (
	"fmt"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/limits"
)

// ADR-0132: a handed-over file outlives the space's shorter retention for 30 days after the hand-over, also when the task
// is long finished, and then expires; one taken back, or never handed over, expires as before.
func TestHandedOverFilesStayThirtyDays(t *testing.T) {
	f := newFx(t, 0)
	_, err := f.lim.Set(f.ctx, admin, "spc_a", 0, limits.Input{Values: map[string]int64{limits.RetainAttachments: 1}})
	must(t, err)
	day := 24 * time.Hour
	start := f.clk.Now()
	old := start.Add(-10 * day).UnixMicro()
	att := func(id string, item bool) {
		f.exec(fmt.Sprintf(`INSERT INTO attachments (id, space_id, sha256, size, mime, name, uploaded_by, created_at) VALUES ('%s', 'spc_a', '%s', 10, 'text/plain', 'a.txt', 't', %d)`, id, id, old))
		if item {
			f.exec(fmt.Sprintf(`INSERT INTO attachment_refs (attachment_id, owner_kind, owner_id, created_at) VALUES ('%s', 'inbox_item', 'inb_done', %d)`, id, old))
		}
	}
	task := func(id, status string) {
		f.exec(fmt.Sprintf(`INSERT INTO tasks (id, space_id, title, rank, status, created_at, created_by, updated_at) VALUES ('%s', 'spc_a', 'T', 1, '%s', %d, 't', %d)`, id, status, old, old))
	}
	item := func(id, status, task string) {
		f.exec(fmt.Sprintf(`INSERT INTO inbox_items (id, space_id, source_kind, title, content_type, status, linked_kind, linked_id, received_at, created_by, updated_at)
			VALUES ('%s', 'spc_a', 'operator', 'I', 'text/markdown', '%s', 'task', '%s', %d, 't', %d)`, id, status, task, old, old))
	}
	hand := func(task, att, back string) {
		f.exec(fmt.Sprintf(`INSERT INTO requester_files (task_id, attachment_id, handed_over_by, handed_over_at, taken_back_at) VALUES ('%s', '%s', 'run_1', %d, %s)`,
			task, att, start.UnixMicro(), back))
	}
	task("tsk_done", "done")
	task("tsk_open", "running")
	task("tsk_waited", "done")
	item("inb_done", "done", "tsk_done")
	item("inb_open", "in_progress", "tsk_waited")
	att("att_plain", true)   // never handed over
	att("att_back", true)    // taken back
	att("att_shared", true)  // handed over, also attached to a finished item
	att("att_upload", false) // handed over, nothing else uses it
	att("att_task", false)   // its task is still open
	att("att_waited", false) // an open item still waits for it
	hand("tsk_done", "att_back", fmt.Sprint(start.UnixMicro()))
	hand("tsk_done", "att_shared", "NULL")
	hand("tsk_done", "att_upload", "NULL")
	hand("tsk_open", "att_task", "NULL")
	hand("tsk_waited", "att_waited", "NULL")

	left := func(when string, want ...string) {
		t.Helper()
		_, err := f.svc.Run(f.ctx, admin)
		must(t, err)
		if n := f.count("SELECT count(*) FROM attachments"); n != len(want) {
			t.Fatalf("%s: %d attachments left, want %v", when, n, want)
		}
		for _, id := range want {
			if f.count("SELECT count(*) FROM attachments WHERE id = ?", id) != 1 {
				t.Fatalf("%s: %s is gone", when, id)
			}
		}
	}
	left("at once", "att_shared", "att_upload", "att_task", "att_waited")
	f.clk.Set(start.Add(30*day - time.Minute))
	left("just before 30 days", "att_shared", "att_upload", "att_task", "att_waited")
	f.clk.Set(start.Add(30*day + time.Minute))
	left("after 30 days", "att_task", "att_waited")
	if n := f.count("SELECT count(*) FROM requester_files"); n != 2 {
		t.Fatalf("%d hand-overs left, want those of the kept files", n)
	}

	// A longer retention of the space counts from the hand-over too.
	f.exec("UPDATE tasks SET status = 'done' WHERE id = 'tsk_open'", "UPDATE inbox_items SET status = 'done' WHERE id = 'inb_open'")
	_, err = f.lim.Set(f.ctx, admin, "spc_a", 1, limits.Input{Values: map[string]int64{limits.RetainAttachments: 60}})
	must(t, err)
	left("with 60 days", "att_task", "att_waited")
	f.clk.Set(start.Add(61 * day))
	left("after 60 days")
}
