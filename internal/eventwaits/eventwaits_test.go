package eventwaits

import (
	"context"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/events/template"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
	"github.com/aurimasniekis/go-spaceman/internal/store/storetest"
)

func TestParseIgnoresWhatHasNoFact(t *testing.T) {
	t.Parallel()
	const run = `{"repository":{"full_name":"o/r"},"payload":{"workflow_run":{"id":5,"run_attempt":2,"head_sha":"abc","conclusion":"success"}}}`
	for name, tc := range map[string]struct {
		subject, data string
		ok            bool
	}{
		"workflow run":          {"evt.github.acct.webhook.workflow_run.completed", run, true},
		"unknown action":        {"evt.github.acct.webhook.workflow_run.weird", run, false},
		"other kind":            {"evt.github.acct.webhook.issues.opened", run, false},
		"not a github subject":  {"evt.other.acct.webhook.workflow_run.completed", run, false},
		"no repository":         {"evt.github.acct.webhook.workflow_run.completed", `{"payload":{"workflow_run":{"id":5}}}`, false},
		"bad object id":         {"evt.github.acct.webhook.workflow_run.completed", `{"repository":{"full_name":"o/r"},"payload":{"workflow_run":{"id":"x1"}}}`, false},
		"not json":              {"evt.github.acct.webhook.workflow_run.completed", "nope", false},
		"pull request no state": {"evt.github.acct.webhook.pull_request.opened", `{"repository":{"full_name":"o/r"},"payload":{}}`, false},
	} {
		f, repo, ok := parse(template.Event{Subject: tc.subject, Data: []byte(tc.data)}, "")
		if ok != tc.ok || (ok && (repo != "o/r" || f.key != "5" || f.attempt != 2 || f.status != "completed" || f.conclusion != "success")) {
			t.Errorf("%s: ok=%v repo=%q fact=%+v", name, ok, repo, f)
		}
	}
}

func TestTextIsBounded(t *testing.T) {
	t.Parallel()
	long := ""
	for i := 0; i < 300; i++ {
		long += "é"
	}
	if got := trunc(long); len(got) > maxText || got == "" {
		t.Fatalf("trunc kept %d bytes", len(got))
	}
}

// Retention: facts go after 72 hours, coverage after 30 days and merged pull requests after a year; the rest stays.
func TestPrune(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	clk := clock.NewFake(time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC))
	s := storetest.Open(t, storetest.WithClock(clk))
	svc := New(s, Options{Clock: clk})
	now := clk.Now()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.W().TxNamed(ctx, "seed", func(tx *store.Tx) error {
		for _, q := range []string{
			`INSERT INTO nodes (id, name, state, created_at, created_by, updated_at) VALUES ('nod_1', 'n1', 'active', 0, 't', 0)`,
			`INSERT INTO spaces (id, slug, name, node_id, state, workdir, created_at, created_by, updated_at) VALUES ('spc_a', 'aaa', 'A', 'nod_1', 'active', 'a', 0, 't', 0)`,
		} {
			if _, err := tx.SQL.ExecContext(ctx, q); err != nil {
				return err
			}
		}
		for key, age := range map[string]time.Duration{"old": FactRetention + time.Minute, "new": FactRetention - time.Minute} {
			if err := tx.Q.UpsertEventFact(ctx, db.UpsertEventFactParams{SpaceID: "spc_a", Repository: "o/r", Kind: KindWorkflowRun, ObjectKey: key,
				PullRequests: "[]", SubscriptionID: "sub", EventID: key, ReceivedAt: now.Add(-age).UnixMicro()}); err != nil {
				return err
			}
		}
		for number, age := range map[int64]time.Duration{1: MergedRetention + time.Minute, 2: MergedRetention - time.Minute} {
			if err := tx.Q.InsertMergedPullRequest(ctx, db.InsertMergedPullRequestParams{SpaceID: "spc_a", Host: "h", Repository: "o/r", HeadSha: "a", Number: number,
				RecordedAt: now.Add(-age).UnixMicro()}); err != nil {
				return err
			}
		}
		for repo, age := range map[string]time.Duration{"o/old": CoverageRetention + time.Minute, "o/new": CoverageRetention - time.Minute} {
			if err := tx.Q.TouchEventWaitCoverage(ctx, db.TouchEventWaitCoverageParams{SpaceID: "spc_a", SubscriptionID: "sub", Repository: repo, SeenAt: now.Add(-age).UnixMicro()}); err != nil {
				return err
			}
		}
		return nil
	}))
	facts, coverage, err := svc.Prune(ctx)
	must(err)
	if facts != 2 || coverage != 1 { // a fact and a merged pull request
		t.Fatalf("pruned %d facts and %d coverage rows, want 2 and 1", facts, coverage)
	}
	var left int
	must(s.ReadDB().QueryRowContext(ctx, `SELECT count(*) FROM merged_pull_requests WHERE number = 2`).Scan(&left))
	if left != 1 {
		t.Fatalf("the recent merged pull request is gone")
	}
	must(s.ReadDB().QueryRowContext(ctx, `SELECT count(*) FROM event_facts WHERE object_key = 'new'`).Scan(&left))
	if left != 1 {
		t.Fatalf("the recent fact is gone")
	}
	// A space purge takes its facts and coverage with it.
	must(s.W().TxNamed(ctx, "purge", func(tx *store.Tx) error {
		_, err := tx.SQL.ExecContext(ctx, `DELETE FROM spaces WHERE id = 'spc_a'`)
		return err
	}))
	must(s.ReadDB().QueryRowContext(ctx, `SELECT (SELECT count(*) FROM event_facts) + (SELECT count(*) FROM event_wait_coverage) + (SELECT count(*) FROM merged_pull_requests)`).Scan(&left))
	if left != 0 {
		t.Fatalf("%d rows survived the space", left)
	}
}

func TestNewerOrdering(t *testing.T) {
	t.Parallel()
	// A later status in the same attempt replaces the stored fact whatever the receive times say.
	running := db.EventFact{Attempt: 2, Status: "in_progress", EventID: "a", ReceivedAt: 100}
	if !newer(fact{attempt: 2, status: "completed"}, "b", 0, running) {
		t.Error("completed did not replace in_progress at the same attempt")
	}
	cur := db.EventFact{Attempt: 2, Status: "completed", EventID: "a", ReceivedAt: 100}
	for name, tc := range map[string]struct {
		f     fact
		id    string
		first int64
		want  bool
	}{
		"higher attempt":          {fact{attempt: 3, status: "requested"}, "b", 1, true},
		"lower attempt":           {fact{attempt: 1, status: "completed"}, "b", 999, false},
		"same event":              {fact{attempt: 2, status: "completed"}, "a", 999, false},
		"other event, later":      {fact{attempt: 2, status: "completed"}, "b", 101, true},
		"other event, earlier":    {fact{attempt: 2, status: "completed"}, "b", 99, false},
		"earlier status in place": {fact{attempt: 2, status: "in_progress"}, "b", 999, false},
	} {
		if got := newer(tc.f, tc.id, tc.first, cur); got != tc.want {
			t.Errorf("%s: newer = %v, want %v", name, got, tc.want)
		}
	}
}
