package store

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// 0084 keeps the merges still known as facts: merged pull requests only, with the host their URL names, recorded at the
// time of the migration (not of the event, so that a refusal made before the upgrade is asked again).
func TestMergedPullRequestsMigrationKeepsFacts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "data")
	s, err := Open(ctx, Options{DataDir: dir, Migrations: embeddedUpTo(t, "0083")})
	if err != nil {
		t.Fatal(err)
	}
	head := strings.Repeat("Ab", 20)
	fact := func(kind, key, state, sha, url string) string {
		return `INSERT INTO event_facts (space_id, repository, kind, object_key, head_sha, pr_state, html_url, subscription_id, event_id, received_at)
			VALUES ('spc_a', 'Acme/Tool', '` + kind + `', '` + key + `', '` + sha + `', '` + state + `', '` + url + `', 'sub', 'e` + key + `', 7)`
	}
	for _, q := range []string{
		`INSERT INTO nodes (id, name, state, created_at, created_by, updated_at) VALUES ('nod_1', 'n1', 'active', 0, 't', 0)`,
		`INSERT INTO spaces (id, slug, name, node_id, state, workdir, created_at, created_by, updated_at) VALUES ('spc_a', 'aaa', 'A', 'nod_1', 'active', 'a', 0, 't', 0)`,
		fact("pull_request", "1", "merged", head, "https://GitHub.com/acme/tool/pull/1"),
		fact("pull_request", "2", "closed", head, "https://github.com/Acme/Tool/pull/2"),
		fact("pull_request", "3", "merged", "abc", "https://github.com/Acme/Tool/pull/3"),
		fact("pull_request", "4", "merged", head, "https://github.com/Acme/Cool/pull/4"), // another name of the same length
		fact("pull_request", "5", "merged", head, ""),
		fact("pull_request", "6", "merged", head, "https:///Acme/Tool/pull/6"),
		fact("pull_request", "7", "merged", head, "https://github.com/x/Acme/Tool/pull/7"),
		fact("workflow_run", "8", "merged", head, "https://github.com/Acme/Tool/pull/8"),
	} {
		if _, err := s.wdb.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	_ = s.Close()
	before := time.Now().Add(-time.Millisecond).UnixMicro() // SQLite's clock has milliseconds
	if s, err = Open(ctx, Options{DataDir: dir}); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	after := time.Now().Add(time.Millisecond).UnixMicro()
	rows, err := s.rdb.QueryContext(ctx, `SELECT space_id || ' ' || host || ' ' || repository || ' ' || head_sha || ' ' || number, recorded_at FROM merged_pull_requests`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var r string
		var at int64
		if err := rows.Scan(&r, &at); err != nil {
			t.Fatal(err)
		}
		if at < before || at > after {
			t.Errorf("%s: recorded_at %d, want the migration's time (%d to %d)", r, at, before, after)
		}
		got = append(got, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if want := []string{"spc_a github.com acme/tool " + strings.ToLower(head) + " 1"}; !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}
