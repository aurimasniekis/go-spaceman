package store

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// ListSpaceMessages breaks ties on created_at by id, so rows that share a timestamp keep a stable order at the row cut.
func TestListSpaceMessagesTieBreaksOnID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := Open(ctx, Options{DataDir: filepath.Join(t.TempDir(), "data")})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.wdb.ExecContext(ctx, `INSERT INTO nodes (id, name, state, created_at, created_by, updated_at) VALUES ('nod_1', 'n1', 'active', 0, 't', 0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.wdb.ExecContext(ctx, `INSERT INTO spaces (id, slug, name, node_id, state, workdir, created_at, created_by, updated_at) VALUES ('spc_a', 'aaa', 'A', 'nod_1', 'active', 'a', 0, 't', 0)`); err != nil {
		t.Fatal(err)
	}
	const insert = `INSERT INTO messages (id, space_id, from_kind, from_id, from_label, to_kind, to_id, kind, subject, body, correlation_id, reply_to, dedup_key, created_at)
		VALUES (?, 'spc_a', 'system', '', '', 'run', 'run_1', 'message', '', '', '', '', '', 1000)`
	for _, id := range []string{"msg_a", "msg_c", "msg_b"} {
		if _, err := s.wdb.ExecContext(ctx, insert, id); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := s.R().ListSpaceMessages(ctx, db.ListSpaceMessagesParams{SpaceID: "spc_a", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range rows {
		got = append(got, r.ID)
	}
	want := "[msg_c msg_b msg_a]"
	if fmt.Sprint(got) != want {
		t.Fatalf("order %v, want %s (id DESC within one created_at)", got, want)
	}
}
