package events

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/obs/metrics"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/storetest"
)

// projects lists the source's recorded projects, the newest first.
func (f *fx) projects(src *WebhookSource) string {
	f.t.Helper()
	var out []string
	f.scan(fmt.Sprintf("SELECT project_path FROM webhook_project_events WHERE connection_id = '%s' ORDER BY last_event_at DESC", src.ID),
		func(v any) { out = append(out, fmt.Sprint(v)) })
	return strings.Join(out, " ")
}

// pushes accepts one push of each project, a millisecond apart.
func (f *fx) pushes(clk *clock.Fake, src *WebhookSource, projects ...string) {
	f.t.Helper()
	for _, p := range projects {
		clk.Advance(time.Millisecond)
		f.accept(src, headerID(strconv.FormatInt(clk.Now().UnixMicro(), 10)), gitlabEvent(f.t, src, p, 1, p))
	}
}

// SM-EVT-022: a source that names ever new projects keeps the newest only.
func TestWebhookProjectLimit(t *testing.T) {
	t.Parallel()
	clk := clock.NewFake(time.Now())
	f := newWebhookFx(t, storetest.WithClock(clk))
	f.svc.webhookLimits.projects = 3
	src, other := f.source("own-a", "spc_a"), f.source("own-b", "spc_b")
	f.pushes(clk, other, "x/one", "x/two")
	f.pushes(clk, src, "g/1", "g/2", "g/3")
	// A known project again, in another case, is no new one and becomes the newest.
	f.pushes(clk, src, "G/1")
	if got := f.projects(src); got != "g/1 g/3 g/2" {
		t.Fatalf("within the limit: %s", got)
	}
	// Another source's newer projects do not count towards this one's limit.
	f.pushes(clk, other, "x/three")
	f.pushes(clk, src, "g/4", "g/5")
	if got := f.projects(src); got != "g/5 g/4 g/1" {
		t.Fatalf("over the limit: %s", got)
	}
	if got := f.projects(other); got != "x/three x/two x/one" {
		t.Fatalf("another source: %s", got)
	}
}

// SM-EVT-022: only a space's own source records when its projects sent; an installation source is told to no space.
func TestWebhookInstallationSourceRecordsNoProject(t *testing.T) {
	t.Parallel()
	f := newWebhookFx(t)
	src := f.source("shared", "")
	f.grant(src, "spc_a", "team/")
	f.accept(src, headerID("m1"), gitlabEvent(t, src, "team/app", 1, "x"))
	if got := f.projects(src); got != "" {
		t.Fatalf("recorded: %s", got)
	}
}

// SM-EVT-022, HP-DB-004: expired project times are deleted a batch to a transaction.
func TestWebhookCleanProjectsInBatches(t *testing.T) {
	t.Parallel()
	mt := metrics.New()
	f := newWebhookFx(t, func(o *store.Options) { o.Metrics = mt })
	a, b := f.source("own-a", "spc_a"), f.source("own-b", "spc_b")
	add := func(src *WebhookSource, prefix string, n int, at time.Time) {
		f.exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?3)
			INSERT INTO webhook_project_events (connection_id, project_path, last_event_at) SELECT ?1, ?2 || i, ?4 FROM n`, src.ID, prefix, n, at.UnixMicro())
	}
	old := time.Now().Add(-31 * 24 * time.Hour)
	add(a, "old/", 2*webhookRowBatch+1, old)
	add(a, "new/", 2, time.Now())
	add(b, "old/", 1, old)
	f.clean()
	if n := f.count("SELECT count(*) FROM webhook_project_events WHERE connection_id = ?", a.ID); n != 2 {
		t.Fatalf("rows of a left: %d", n)
	}
	if got := f.projects(b); got != "" {
		t.Fatalf("rows of b left: %s", got)
	}
	// Three batches for a, one for b.
	if got := txCount(t, mt, "events.webhook_clean_projects"); got != 4 {
		t.Fatalf("transactions: %v", got)
	}
}

func txCount(t *testing.T, mt *metrics.Metrics, name string) (n float64) {
	t.Helper()
	families, err := mt.Registry().Gather()
	must(t, err)
	for _, fam := range families {
		if fam.GetName() != "spaceman_store_tx_total" {
			continue
		}
		for _, m := range fam.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "name" && l.GetValue() == name {
					n += m.GetCounter().GetValue()
				}
			}
		}
	}
	return n
}

// The last event of a group is read over its own range of the primary key, that of a whole source from its newest project.
func TestWebhookLastEventQueriesUseNewestIndex(t *testing.T) {
	t.Parallel()
	var queries []string
	f := newWebhookFx(t, storetest.WithReadObserver(func(q string) {
		if strings.Contains(q, "FROM webhook_project_events") {
			queries = append(queries, q)
		}
	}))
	for name, allowed := range map[string][]string{"group": {"g/"}, "all": nil} {
		in := sourceInput(name, "spc_a")
		in.AllowedProjects = allowed
		src, _, err := f.svc.CreateWebhookSource(f.ctx, admin, in)
		must(t, err)
		queries = nil
		_, err = f.svc.WebhookSourceForSpace(f.ctx, "spc_a", src.ID)
		must(t, err)
		if len(queries) != 1 {
			t.Fatalf("%s: queries %q", name, queries)
		}
		args := []any{src.ID, "g/", "g0"}
		if name == "all" {
			args = args[:1]
		}
		rows, err := f.s.ReadDB().QueryContext(context.Background(), "EXPLAIN QUERY PLAN "+queries[0], args...)
		must(t, err)
		defer func() { must(t, rows.Close()) }()
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			must(t, rows.Scan(&id, &parent, &unused, &detail))
			plan = append(plan, detail)
		}
		must(t, rows.Err())
		got := strings.Join(plan, "; ")
		want := "ix_webhook_project_events_newest"
		if name == "group" {
			want = "PRIMARY KEY (connection_id=? AND project_path>? AND project_path<?)"
		}
		if !strings.Contains(got, want) || strings.Contains(got, "TEMP B-TREE") {
			t.Fatalf("%s: plan %s", name, got)
		}
	}
}
