package events

import (
	"slices"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/store"
)

func (w *waitFx) mergedPulls() []string {
	w.t.Helper()
	rows, err := w.s.ReadDB().QueryContext(w.ctx, "SELECT space_id || ' ' || host || '/' || repository || '#' || number || ' ' || head_sha FROM merged_pull_requests ORDER BY 1")
	must(w.t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var r string
		must(w.t, rows.Scan(&r))
		out = append(out, r)
	}
	must(w.t, rows.Err())
	return out
}

// ADR-0107 decision 10: only a merge leaves the pull request's head, once, whatever order the events arrive in; a closed
// pull request, one outside the subscription's repository and one whose URL names another repository leave nothing.
func TestMergedPullRequestsAreRecorded(t *testing.T) {
	t.Parallel()
	const head = "6dcb09b5b57875f334f61aebed695e2e4193db5e"
	w := newWaitFx(t)
	s := w.subscribeSlug("spc_a", "prs", "github-pull-request", map[string]string{"account_key": "example-org", "repository": testRepository})
	pr := func(action string, merged bool, edit func(m map[string]any)) []byte {
		return ghPayload(t, "pulse-github-pull_request-opened.json", func(m map[string]any) {
			p := sub(m, "payload", "pull_request")
			sub(m, "payload")["action"], p["merged"], p["state"] = action, merged, "closed"
			sub(p, "head")["sha"] = head
			if edit != nil {
				edit(m)
			}
		})
	}
	must(t, w.process(s, "closed", prSubjectBase+"closed", pr("closed", false, nil), Origin{}))
	must(t, w.process(s, "other", prSubjectBase+"closed", pr("closed", true, func(m map[string]any) {
		sub(m, "repository")["full_name"] = "example-org/other"
		sub(m, "payload", "pull_request")["html_url"] = "https://github.com/example-org/other/pull/7"
	}), Origin{}))
	must(t, w.process(s, "url", prSubjectBase+"closed", pr("closed", true, func(m map[string]any) {
		sub(m, "payload", "pull_request")["html_url"] = "https://github.com/example-org/other/pull/7"
	}), Origin{}))
	must(t, w.process(s, "short", prSubjectBase+"closed", pr("closed", true, func(m map[string]any) {
		sub(m, "payload", "pull_request", "head")["sha"] = "6dcb09b"
	}), Origin{}))
	if got := w.mergedPulls(); len(got) != 0 {
		t.Fatalf("recorded %q", got)
	}
	want := []string{"spc_a github.com/example-org/tool#7 " + head}
	for range 2 { // the second is a redelivery
		must(t, w.process(s, "merged", prSubjectBase+"closed", pr("closed", true, nil), Origin{}))
		if got := w.mergedPulls(); !slices.Equal(got, want) {
			t.Fatalf("recorded %q, want %q", got, want)
		}
	}
	// A replay fills in a merge that was never recorded, although the newer fact stays and no new item is made.
	must(t, w.process(s, "labeled", prSubjectBase+"labeled", pr("labeled", true, nil), Origin{}))
	must(t, w.s.W().TxNamed(w.ctx, "forget", func(tx *store.Tx) error {
		_, err := tx.SQL.ExecContext(w.ctx, "DELETE FROM merged_pull_requests")
		return err
	}))
	items := len(w.items("spc_a"))
	must(t, w.process(s, "merged", prSubjectBase+"closed", pr("closed", true, nil), Origin{Kind: OriginReplay, ReplayID: "rpl_1"}))
	if got := w.mergedPulls(); !slices.Equal(got, want) || len(w.items("spc_a")) != items {
		t.Fatalf("after a replay: %q, %d items (before %d)", got, len(w.items("spc_a")), items)
	}
}
