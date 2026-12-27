package messages

import (
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
)

// SM-INQ-005: nobody can send a message to an inquiry run or to the reserved role, and such a run is never noticed, also
// not for a message that waits for the role.
func TestInquiryRunsTakeNoMessages(t *testing.T) {
	f := newFx(t)
	run := ids.New(ids.Run)
	f.exec(`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, desired, observed, status, launch_json, created_at, created_by, updated_at)
		VALUES ('` + run + `', 'spc_a', 'nod_1', 1, 'inquiry', 'inquiry', 'claude-code', 'ins_i', 'running', 'running', 'idle', '{}', 0, 't', 0)`)
	send := func(to string) error {
		_, _, err := f.svc.Send(f.ctx, audit.System, "spc_a", From{Kind: "system"}, SendInput{To: to, Subject: "s", Body: "b"})
		return err
	}
	code(t, send("run:"+run), apperr.CodeForbidden)
	code(t, send("role:inquiry"), apperr.CodeForbidden)

	f.exec(`INSERT INTO messages (id, space_id, from_kind, from_id, from_label, to_kind, to_id, kind, subject, body, correlation_id, reply_to, dedup_key, state, created_at)
		VALUES ('msg_1', 'spc_a', 'system', '', '', 'run', '` + run + `', 'message', 's', 'b', '', '', '', 'stored', 0)`)
	rows, err := f.s.R().ListNoticeCandidates(f.ctx)
	must(t, err)
	if len(rows) == 0 {
		t.Fatal("no candidate at all: the test proves nothing")
	}
	for _, r := range rows {
		if r.ID == run {
			t.Error("an inquiry run is noticed")
		}
	}
	// A space that had a role of this name before it was reserved keeps using it.
	f.exec(`INSERT INTO role_templates (id, slug, name, kind, created_at, created_by, updated_at) VALUES ('rtp_1', 'w', 'W', 'worker', 0, 't', 0)`,
		`INSERT INTO space_roles (space_id, name, template_id, created_at, created_by, updated_at) VALUES ('spc_a', 'inquiry', 'rtp_1', 0, 't', 0)`)
	must(t, send("role:inquiry"))
}
