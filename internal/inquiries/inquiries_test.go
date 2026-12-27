package inquiries_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/inquiries"
	"github.com/aurimasniekis/go-spaceman/internal/keyring"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/storetest"
)

var (
	admin = audit.Actor{Type: audit.ActorUser, ID: "usr_admin"}
	alice = inquiries.Asker{UserID: "usr_alice", TokenID: "atk_1"}
)

const (
	space = "spc_a"
	acc   = "acc_1"
)

type launcher struct {
	mu       sync.Mutex
	launched []inquiries.Launch
	stopped  []string
	err      error
	during   func(inquiries.Launch)
	notReady error
}

func (l *launcher) Ready(context.Context, *store.Tx, string, string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.notReady
}

func (l *launcher) Launch(_ context.Context, in inquiries.Launch) error {
	l.mu.Lock()
	l.launched = append(l.launched, in)
	during, err := l.during, l.err
	l.mu.Unlock()
	if during != nil {
		during(in)
	}
	return err
}

func (l *launcher) Stop(_ context.Context, runID string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.stopped = append(l.stopped, runID)
	return nil
}

func (l *launcher) last() inquiries.Launch {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.launched[len(l.launched)-1]
}

func (l *launcher) wasStopped(runID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Contains(l.stopped, runID)
}

type fx struct {
	t    *testing.T
	ctx  context.Context
	dir  string
	clk  *clock.Fake
	s    *store.Store
	aw   *audit.Writer
	kek  keyring.KeyWrapper
	svc  *inquiries.Service
	run  launcher
	hold bool
	scan func(context.Context) (bool, string, error)
	// confirmed uses the real gate.
	confirmed bool
	// scanWith is the whole scan, when set.
	scanWith func(ctx context.Context, spaceID, answer string, evidence []inquiries.Evidence) (bool, string, error)
	closed   []string
	gate     error
	// refuses is an account the gate refuses.
	refuses string
	// scanTimeout is the scan's, from the next open on.
	scanTimeout time.Duration
}

func newFx(t *testing.T) *fx {
	t.Helper()
	raw, err := keyring.GenerateKEK()
	must(t, err)
	kek, err := keyring.NewLocalKEK(raw)
	must(t, err)
	f := &fx{t: t, ctx: context.Background(), dir: filepath.Join(t.TempDir(), "data"), kek: kek,
		clk:         clock.NewFake(time.Date(2026, 11, 3, 9, 0, 0, 0, time.UTC)),
		scanTimeout: 50 * time.Millisecond}
	f.open()
	f.exec(`INSERT INTO nodes (id, name, state, created_at, created_by, updated_at) VALUES ('nod_1', 'n1', 'active', 0, 't', 0)`)
	f.addSpace(space)
	f.exec(`INSERT INTO accounts (id, name, kind, secret_enc, secret_rotated_at, created_at, created_by, updated_at)
		VALUES ('acc_1', 'one', 'claude_oauth_token', x'00', 0, 0, 't', 0)`)
	return f
}

// open builds the service on the data directory, as a start of central would.
func (f *fx) open() {
	f.t.Helper()
	f.s = storetest.Open(f.t, storetest.WithDir(f.dir), storetest.WithClock(f.clk))
	kr, err := keyring.Load(f.ctx, f.s, f.kek)
	must(f.t, err)
	f.aw = audit.NewWriter(kr)
	f.svc = inquiries.New(f.s, f.aw, f.clk, inquiries.Options{
		Launcher: &f.run,
		Gate: func(ctx context.Context, tx *store.Tx, spaceID, account string) error {
			if f.confirmed {
				return inquiries.ConfirmedAccount(ctx, tx, spaceID, account)
			}
			if f.refuses != "" && account == f.refuses {
				return apperr.New(apperr.CodePrecondition, "not the confirmed account")
			}
			return f.gate
		},
		Scan: func(ctx context.Context, spaceID, answer string, evidence []inquiries.Evidence) (bool, string, error) {
			if f.scanWith != nil {
				return f.scanWith(ctx, spaceID, answer, evidence)
			}
			if f.scan != nil {
				return f.scan(ctx)
			}
			return f.hold, "finding", nil
		},
		OpenReview: func(_ context.Context, _ *store.Tx, _, id string, _ time.Time) (string, error) {
			return "hum_" + id, nil
		},
		CloseReview: func(_ context.Context, _ *store.Tx, _, action string) error {
			f.closed = append(f.closed, action)
			return nil
		},
		ScanTimeout: f.scanTimeout,
	})
}

func (f *fx) exec(q string, args ...any) {
	f.t.Helper()
	must(f.t, f.s.W().TxNamed(f.ctx, "test.seed", func(tx *store.Tx) error {
		_, err := tx.SQL.ExecContext(f.ctx, q, args...)
		return err
	}))
}

func (f *fx) addSpace(id string) {
	f.t.Helper()
	f.exec(`INSERT INTO spaces (id, slug, name, node_id, workdir, state, created_at, created_by, updated_at) VALUES (?, ?, ?, 'nod_1', ?, 'active', 0, 't', 0)`,
		id, id, id, id)
}

// configure turns a space's inquiries on, after change.
func (f *fx) configure(spaceID string, change func(*inquiries.Settings)) {
	f.t.Helper()
	set, err := f.svc.GetSettings(f.ctx, spaceID)
	must(f.t, err)
	set.Enabled, set.MaxLevel, set.Limits.DailyTokens = true, inquiries.TechnicalReadOnly, 1000
	set.Model = "claude-sonnet-5-6"
	if change != nil {
		change(&set)
	}
	_, err = f.svc.SetSettings(f.ctx, admin, set)
	must(f.t, err)
}

func request(q string) inquiries.Request {
	return inquiries.Request{Question: q, Context: "ctx-text", CorrelationID: "corr-text", Level: inquiries.Documentation}
}

func (f *fx) ask(a inquiries.Asker, key string) *inquiries.Inquiry {
	f.t.Helper()
	in, _, err := f.svc.Create(f.ctx, a, space, key, request("what does it do?"))
	must(f.t, err)
	return in
}

func (f *fx) get(id string) *inquiries.Inquiry {
	f.t.Helper()
	in, err := f.svc.Get(f.ctx, alice, space, id)
	must(f.t, err)
	return in
}

// start runs a queued inquiry and returns its run, which has fetched its question.
func (f *fx) start(id string) inquiries.Ref {
	f.t.Helper()
	ref := f.startUnfetched(id)
	must(f.t, f.svc.RecordFetch(f.ctx, ref))
	return ref
}

func (f *fx) startUnfetched(id string) inquiries.Ref {
	f.t.Helper()
	must(f.t, f.svc.Start(f.ctx, id, acc))
	return inquiries.Ref{InquiryID: id, RunID: f.run.last().RunID}
}

// repository adds one to the space's repositories.
func (f *fx) repository(id string) {
	f.t.Helper()
	f.exec(`INSERT INTO space_repositories (id, space_id, name, path, url, created_at, created_by, updated_at, updated_by, clone_policy)
		VALUES (?, ?, ?, ?, '', 0, 't', 0, 't', 'manual')`, id, space, id, id)
}

// pin records the commit of a repository an inquiry is pinned to, as the read tools will.
func (f *fx) pin(inquiryID, repositoryID string) {
	f.t.Helper()
	f.exec(`INSERT INTO inquiry_revisions (inquiry_id, repository_id, commit_id) VALUES (?, ?, 'abc')`, inquiryID, repositoryID)
}

func (f *fx) count(table string) (n int) {
	f.t.Helper()
	must(f.t, f.s.ReadDB().QueryRowContext(f.ctx, `SELECT count(*) FROM `+table).Scan(&n))
	return n
}

var answer = inquiries.Result{Answer: "the answer", Evidence: []inquiries.Evidence{{Kind: "file", Reference: "app:README.md#L1-L2", Revision: "abc"}}}

// answerIt runs an inquiry to its end with an answer.
func (f *fx) answerIt(id string) {
	f.t.Helper()
	ref := f.start(id)
	must(f.t, f.svc.Record(f.ctx, ref, answer))
	must(f.t, f.svc.Finish(f.ctx, ref, inquiries.RunCompleted))
}

func (f *fx) release(id string, approve bool) (inquiries.State, error) {
	f.t.Helper()
	var st inquiries.State
	err := f.s.W().TxNamed(f.ctx, "test.release", func(tx *store.Tx) error {
		var err error
		st, err = f.svc.ReleaseTx(f.ctx, tx, admin, space, id, approve)
		return err
	})
	return st, err
}

func (f *fx) expire() {
	f.t.Helper()
	_, err := f.svc.Expire(f.ctx)
	must(f.t, err)
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func wantCode(t *testing.T, err error, code apperr.Code) {
	t.Helper()
	if apperr.CodeOf(err) != code {
		t.Fatalf("error %v, want %s", err, code)
	}
}

func wantState(t *testing.T, in *inquiries.Inquiry, state inquiries.State, code string) {
	t.Helper()
	if in.State != state || in.FailureCode != code {
		t.Fatalf("state %s/%q, want %s/%q", in.State, in.FailureCode, state, code)
	}
}

func fields(t *testing.T, in *inquiries.Inquiry) []string {
	t.Helper()
	b, err := json.Marshal(in)
	must(t, err)
	m := map[string]any{}
	must(t, json.Unmarshal(b, &m))
	return slices.Sorted(maps.Keys(m))
}

func TestOffByDefault(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	_, _, err := f.svc.Create(f.ctx, alice, space, "k", request("q"))
	wantCode(t, err, apperr.CodeInquiriesDisabled)
	if !errors.Is(err, inquiries.ErrDisabled) {
		t.Fatalf("error %v", err)
	}
	set, err := f.svc.GetSettings(f.ctx, space)
	must(t, err)
	if set.Enabled || set.ReviewMode != inquiries.ReviewHeld || set.Limits != inquiries.DefaultLimits() {
		t.Fatalf("default settings %+v", set)
	}
	set.Enabled = true
	_, err = f.svc.SetSettings(f.ctx, admin, set)
	wantCode(t, err, apperr.CodePrecondition) // no daily token allowance
	set.Limits.DailyTokens = 1
	_, err = f.svc.SetSettings(f.ctx, admin, set)
	wantCode(t, err, apperr.CodePrecondition) // no model
	set.Model = "--model"
	_, err = f.svc.SetSettings(f.ctx, admin, set)
	wantCode(t, err, apperr.CodeInvalid)
	set.Model = "claude-sonnet-5-6"
	closed := inquiries.New(f.s, f.aw, f.clk, inquiries.Options{})
	_, err = closed.SetSettings(f.ctx, admin, set)
	wantCode(t, err, apperr.CodePrecondition) // nothing confirms the account
	_, err = f.svc.SetSettings(f.ctx, admin, set)
	must(t, err)
	_, err = f.svc.SetSettings(f.ctx, admin, set)
	wantCode(t, err, apperr.CodeConflict) // stale version
}

func TestSameKeyOneInquiry(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	f.configure(space, nil)
	const n = 8
	var wg sync.WaitGroup
	got := make([]string, n)
	created := make([]bool, n)
	for i := range n {
		wg.Go(func() {
			in, c, err := f.svc.Create(f.ctx, alice, space, "key", request("q"))
			if err != nil {
				t.Error(err)
				return
			}
			got[i], created[i] = in.ID, c
		})
	}
	wg.Wait()
	news := 0
	for i := range n {
		if got[i] != got[0] {
			t.Fatalf("two inquiries: %v", got)
		}
		if created[i] {
			news++
		}
	}
	if news != 1 {
		t.Fatalf("created %d times", news)
	}
	_, _, err := f.svc.Create(f.ctx, alice, space, "key", request("another"))
	wantCode(t, err, apperr.CodeConflict)

	// After a restart, and after inquiries were turned off, the key still names it.
	must(t, f.s.Close())
	f.open()
	f.configure(space, func(s *inquiries.Settings) { s.Enabled = false })
	in, c, err := f.svc.Create(f.ctx, alice, space, "key", request("q"))
	must(t, err)
	if c || in.ID != got[0] {
		t.Fatalf("after restart: %s created %v", in.ID, c)
	}
	_, _, err = f.svc.Create(f.ctx, alice, space, "key", request("another"))
	wantCode(t, err, apperr.CodeConflict)
}

func TestAskersAreApart(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	f.configure(space, nil)
	in := f.ask(alice, "key")
	other := inquiries.Asker{UserID: alice.UserID, TokenID: "atk_2"}
	_, err := f.svc.Get(f.ctx, other, space, in.ID)
	wantCode(t, err, apperr.CodeNotFound)
	_, err = f.svc.Cancel(f.ctx, other, space, in.ID)
	wantCode(t, err, apperr.CodeNotFound)
	_, err = f.svc.Get(f.ctx, alice, "spc_other", in.ID)
	wantCode(t, err, apperr.CodeNotFound)
	if own := f.ask(other, "key"); own.ID == in.ID {
		t.Fatal("another token got the same inquiry")
	}
}

func TestLevelIsTheLower(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	f.configure(space, func(s *inquiries.Settings) { s.MaxLevel = inquiries.ProjectSummary })
	in := f.ask(alice, "k")
	if in.AskedLevel != inquiries.Documentation || in.Level != inquiries.ProjectSummary {
		t.Fatalf("levels %s %s", in.AskedLevel, in.Level)
	}
}

func TestRateAndQueueLimits(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		limits func(*inquiries.Limits)
		// free makes room again.
		free time.Duration
	}{
		{"hourly per token", func(l *inquiries.Limits) { l.HourlyToken = 3 }, time.Hour},
		{"daily per space", func(l *inquiries.Limits) { l.Daily = 3 }, 24 * time.Hour},
		{"unfinished per space", func(l *inquiries.Limits) { l.Unfinished = 3 }, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFx(t)
			f.configure(space, func(s *inquiries.Settings) { tc.limits(&s.Limits) })
			var wg sync.WaitGroup
			var mu sync.Mutex
			var ok []string
			for i := range 8 {
				wg.Go(func() {
					in, _, err := f.svc.Create(f.ctx, alice, space, fmt.Sprint(i), request("q"))
					mu.Lock()
					defer mu.Unlock()
					switch {
					case err == nil:
						ok = append(ok, in.ID)
					case apperr.CodeOf(err) != apperr.CodeRateLimited:
						t.Error(err)
					}
				})
			}
			wg.Wait()
			if len(ok) != 3 {
				t.Fatalf("%d created, want 3", len(ok))
			}
			if tc.free > 0 {
				f.clk.Advance(tc.free + time.Second)
			} else {
				_, err := f.svc.Cancel(f.ctx, alice, space, ok[0])
				must(t, err)
			}
			f.ask(alice, "later")
		})
	}
}

// A refusal by a count over time says when that count makes room, rounded up to a mark that shows no inquiry's moment.
// No other refusal says a time.
func TestRetryAfter(t *testing.T) {
	t.Parallel()
	refused := func(f *fx, a inquiries.Asker, want time.Duration) {
		f.t.Helper()
		_, _, err := f.svc.Create(f.ctx, a, space, "refused", request("q"))
		var e *apperr.Error
		if !errors.As(err, &e) || e.Code != apperr.CodeRateLimited || e.RetryAfter != want {
			f.t.Fatalf("got %v (retry after %v), want rate_limited after %v", err, e.RetryAfter, want)
		}
	}
	at := func(day, hour, minute int) time.Time { return time.Date(2026, 11, day, hour, minute, 0, 0, time.UTC) }
	hourly := func(l *inquiries.Limits, n int64) { l.HourlyToken = n }
	daily := func(l *inquiries.Limits, n int64) { l.Daily = n }
	for _, tc := range []struct {
		name  string
		limit func(*inquiries.Limits, int64)
		// The two inquiries are asked at first and second; each leaves the count a window later.
		first, second time.Time
		window        time.Duration
		// The marks said for the first and for the second.
		markFirst, markSecond time.Time
	}{
		{"hourly per token", hourly, at(3, 9, 3), at(3, 9, 13), time.Hour, at(3, 10, 10), at(3, 10, 20)},
		{"daily per space", daily, at(3, 9, 3), at(3, 10, 13), 24 * time.Hour, at(4, 10, 0), at(4, 11, 0)},
		{"hourly, leaving on a mark", hourly, at(3, 9, 0), at(3, 9, 10), time.Hour, at(3, 10, 10), at(3, 10, 20)},
		{"daily, leaving on a mark", daily, at(3, 9, 0), at(3, 10, 0), 24 * time.Hour, at(4, 10, 0), at(4, 11, 0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFx(t)
			f.configure(space, func(s *inquiries.Settings) { tc.limit(&s.Limits, 2) })
			to := func(when time.Time) { f.clk.Advance(when.Sub(f.clk.Now())) }
			to(tc.first)
			f.ask(alice, "1")
			to(tc.second)
			f.ask(alice, "2")
			f.clk.Advance(5 * time.Minute)
			refused(f, alice, tc.markFirst.Sub(f.clk.Now()))
			// With the limit lowered, both have to leave.
			f.configure(space, func(s *inquiries.Settings) { tc.limit(&s.Limits, 1) })
			refused(f, alice, tc.markSecond.Sub(f.clk.Now()))
			to(tc.second.Add(tc.window - time.Millisecond))
			refused(f, alice, tc.markSecond.Sub(f.clk.Now()))
			// The count itself is not rounded: room is made when the inquiry leaves, not at the mark.
			f.clk.Advance(time.Millisecond)
			f.ask(alice, "3")
		})
	}
	t.Run("no time known", func(t *testing.T) {
		t.Parallel()
		f := newFx(t)
		f.configure(space, func(s *inquiries.Settings) { s.Limits.Unfinished = 1 })
		f.ask(alice, "1")
		refused(f, alice, 0)
	})
}

func TestRunningLimits(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	for _, id := range []string{space, "spc_b", "spc_c"} {
		if id != space {
			f.addSpace(id)
		}
		f.configure(id, nil)
	}
	create := func(spaceID, key string) string {
		in, _, err := f.svc.Create(f.ctx, alice, spaceID, key, request("q"))
		must(t, err)
		return in.ID
	}
	a1, a2, b, c := create(space, "1"), create(space, "2"), create("spc_b", "3"), create("spc_c", "4")
	f.start(a1)
	if err := f.svc.Start(f.ctx, a2, acc); !errors.Is(err, inquiries.ErrBusy) {
		t.Fatalf("second run in a space: %v", err)
	}
	f.start(b)
	if err := f.svc.Start(f.ctx, c, acc); !errors.Is(err, inquiries.ErrBusy) {
		t.Fatalf("third run on a node: %v", err)
	}
}

func TestPausedSpaceStaysQueuedUntilItExpires(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	f.configure(space, nil)
	in := f.ask(alice, "k")
	f.exec(`UPDATE spaces SET state = 'paused' WHERE id = ?`, space)
	if err := f.svc.Start(f.ctx, in.ID, acc); !errors.Is(err, inquiries.ErrBusy) {
		t.Fatalf("start in a paused space: %v", err)
	}
	wantState(t, f.get(in.ID), inquiries.Queued, "")
	next, err := f.svc.NextDeadline(f.ctx)
	must(t, err)
	if !next.Equal(*in.ExpiresAt) {
		t.Fatalf("next deadline %v, want %v", next, *in.ExpiresAt)
	}
	f.clk.Advance(time.Hour)
	f.expire()
	wantState(t, f.get(in.ID), inquiries.Expired, "")
}

func TestAnswerAndDecline(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	f.configure(space, nil)
	in := f.ask(alice, "k")
	ref := f.start(in.ID)
	must(t, f.svc.Record(f.ctx, ref, answer))
	// The first result is final, and nothing shows before the run is over.
	must(t, f.svc.Record(f.ctx, ref, inquiries.Result{Answer: "second"}))
	must(t, f.svc.Record(f.ctx, ref, inquiries.Result{Decline: inquiries.Unclear}))
	if got := f.get(in.ID); got.State != inquiries.Running || got.Answer != "" || got.Evidence != nil {
		t.Fatalf("running: %+v", got)
	}
	must(t, f.svc.Finish(f.ctx, ref, inquiries.RunCompleted))
	got := f.get(in.ID)
	if got.State != inquiries.Answered || got.Answer != answer.Answer || !slices.Equal(got.Evidence, answer.Evidence) {
		t.Fatalf("answered: %+v", got)
	}
	want := []string{"answer", "asked_level", "correlation_id", "created_at", "effective_level", "evidence", "expires_at", "finished_at", "id", "space_id", "state"}
	if k := fields(t, got); !slices.Equal(k, want) {
		t.Fatalf("fields %v", k)
	}

	in = f.ask(alice, "d")
	ref = f.start(in.ID)
	must(t, f.svc.Record(f.ctx, ref, inquiries.Result{Decline: inquiries.NotFound}))
	must(t, f.svc.Finish(f.ctx, ref, inquiries.RunCompleted))
	if got := f.get(in.ID); got.State != inquiries.Declined || got.DeclineReason != inquiries.NotFound {
		t.Fatalf("declined: %+v", got)
	}
	in = f.ask(alice, "bad")
	ref = f.start(in.ID)
	for _, r := range []inquiries.Result{{}, {Decline: inquiries.NotReleased}, {Answer: strings.Repeat("a", 8001)}, {Decline: inquiries.Unclear, Answer: "a"}} {
		wantCode(t, f.svc.Record(f.ctx, ref, r), apperr.CodeInvalid)
	}
}

func TestSecondRunThenFailure(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		outcome inquiries.Outcome
		record  bool
		code    string
	}{
		{inquiries.RunDied, true, inquiries.RunFailed},
		{inquiries.RunCompleted, false, inquiries.RunFailed},
		{inquiries.RunNotCounted, true, inquiries.NotVerified},
		{inquiries.RunNoSource, false, inquiries.SourceUnavailable},
	} {
		t.Run(fmt.Sprint(tc.outcome), func(t *testing.T) {
			t.Parallel()
			f := newFx(t)
			f.configure(space, nil)
			in := f.ask(alice, "k")
			var first inquiries.Ref
			for attempt := range 2 {
				ref := f.start(in.ID)
				if attempt == 1 {
					// What the first run says changes nothing, and the second records its own.
					if err := f.svc.Record(f.ctx, first, answer); !errors.Is(err, inquiries.ErrStale) {
						t.Fatalf("stale record: %v", err)
					}
					if err := f.svc.Finish(f.ctx, first, inquiries.RunCompleted); !errors.Is(err, inquiries.ErrStale) {
						t.Fatalf("stale finish: %v", err)
					}
				}
				first = ref
				if tc.record {
					must(t, f.svc.Record(f.ctx, ref, answer))
				}
				must(t, f.svc.Finish(f.ctx, ref, tc.outcome))
			}
			wantState(t, f.get(in.ID), inquiries.Failed, tc.code)
		})
	}
}

func TestOutcomesWithoutRetry(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	f.configure(space, nil)
	for outcome, code := range map[inquiries.Outcome]string{
		inquiries.RunNotVerified: inquiries.NotVerified, inquiries.RunNoAccount: inquiries.AccountUnavailable, 0: inquiries.InternalError,
	} {
		in := f.ask(alice, code)
		ref := f.start(in.ID)
		must(t, f.svc.Record(f.ctx, ref, answer))
		must(t, f.svc.Finish(f.ctx, ref, outcome))
		wantState(t, f.get(in.ID), inquiries.Failed, code)
	}
}

func TestLaunchFailureAndEndDuringLaunch(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	f.configure(space, nil)
	in := f.ask(alice, "k")
	f.run.err = errors.New("no node")
	for range 2 {
		if err := f.svc.Start(f.ctx, in.ID, acc); err == nil {
			t.Fatal("start succeeded")
		}
	}
	wantState(t, f.get(in.ID), inquiries.Failed, inquiries.RunFailed)

	f.run.err = nil
	in = f.ask(alice, "c")
	f.run.during = func(l inquiries.Launch) {
		_, err := f.svc.Cancel(f.ctx, alice, space, l.InquiryID)
		must(t, err)
		f.run.stopped = nil // a stop before the run existed did nothing
	}
	must(t, f.svc.Start(f.ctx, in.ID, acc))
	if !f.run.wasStopped(f.run.last().RunID) {
		t.Fatal("the run launched after the cancel was left running")
	}

	// An error from the launch doesn't say that the node did not start the run.
	in = f.ask(alice, "e")
	f.run.err = errors.New("timed out")
	must(t, ignoreLaunchError(f.svc.Start(f.ctx, in.ID, acc), f.run.err))
	if !f.run.wasStopped(f.run.last().RunID) {
		t.Fatal("the run that may have started was left running")
	}
	wantState(t, f.get(in.ID), inquiries.Cancelled, "")
}

func ignoreLaunchError(err, launch error) error {
	if errors.Is(err, launch) {
		return nil
	}
	return fmt.Errorf("start: %w", err)
}

func TestLateResultsChangeNothing(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]struct {
		do    func(f *fx, id string)
		state inquiries.State
	}{
		"cancelled": {func(f *fx, id string) {
			_, err := f.svc.Cancel(f.ctx, alice, space, id)
			must(f.t, err)
		}, inquiries.Cancelled},
		"expired": {func(f *fx, _ string) { f.clk.Advance(time.Hour); f.expire() }, inquiries.Expired},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFx(t)
			f.configure(space, func(s *inquiries.Settings) { s.Limits.RunMinutes = 60 })
			in := f.ask(alice, "k")
			ref := f.start(in.ID)
			must(t, f.svc.Record(f.ctx, ref, answer))
			end.do(f, in.ID)
			if !f.run.wasStopped(ref.RunID) {
				t.Fatal("the run was not stopped")
			}
			before := f.get(in.ID)
			for _, err := range []error{f.svc.Record(f.ctx, ref, answer), f.svc.Finish(f.ctx, ref, inquiries.RunCompleted), f.svc.Start(f.ctx, in.ID, acc)} {
				if !errors.Is(err, inquiries.ErrStale) {
					t.Fatalf("late: %v", err)
				}
			}
			again, err := f.svc.Cancel(f.ctx, alice, space, in.ID)
			must(t, err)
			after := f.get(in.ID)
			if after.State != end.state || after.Answer != "" || !after.FinishedAt.Equal(*before.FinishedAt) || again.State != end.state {
				t.Fatalf("after: %+v", after)
			}
		})
	}
}

func TestAnswerAfterTheDeadlineIsNotReleased(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	f.configure(space, nil)
	in := f.ask(alice, "k")
	ref := f.start(in.ID)
	must(t, f.svc.Record(f.ctx, ref, answer))
	f.clk.Advance(time.Hour) // the timer has not run yet
	if err := f.svc.Record(f.ctx, ref, answer); !errors.Is(err, inquiries.ErrStale) {
		t.Fatalf("late record: %v", err)
	}
	must(t, f.svc.Finish(f.ctx, ref, inquiries.RunCompleted))
	wantState(t, f.get(in.ID), inquiries.Expired, "")
}

func TestRunDeadlineKillsTheRun(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	f.configure(space, nil)
	in := f.ask(alice, "k")
	for range 2 {
		ref := f.start(in.ID)
		f.clk.Advance(10 * time.Minute)
		f.expire()
		if !f.run.wasStopped(ref.RunID) {
			t.Fatal("the run was not stopped")
		}
	}
	wantState(t, f.get(in.ID), inquiries.Failed, inquiries.RunFailed)
}

func TestHeldAnswers(t *testing.T) {
	t.Parallel()
	for name, set := range map[string]func(f *fx){
		"scan finds": func(f *fx) { f.hold = true },
		"scan errors": func(f *fx) {
			f.scan = func(context.Context) (bool, string, error) { return false, "", errors.New("x") }
		},
		"scan panics": func(f *fx) { f.scan = func(context.Context) (bool, string, error) { panic("x") } },
		"scan times out": func(f *fx) {
			f.scan = func(ctx context.Context) (bool, string, error) { <-ctx.Done(); return false, "", nil }
		},
		"every answer": func(f *fx) { f.configure(space, func(s *inquiries.Settings) { s.ReviewMode = inquiries.ReviewEvery }) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFx(t)
			f.configure(space, nil)
			set(f)
			in := f.ask(alice, "k")
			f.answerIt(in.ID)
			got := f.get(in.ID)
			want := []string{"asked_level", "correlation_id", "created_at", "effective_level", "expires_at", "id", "space_id", "state"}
			if got.State != inquiries.AwaitingReview || !slices.Equal(fields(t, got), want) {
				t.Fatalf("held: %+v", got)
			}
			st, err := f.release(in.ID, true)
			must(t, err)
			if st != inquiries.Answered || f.get(in.ID).Answer != answer.Answer {
				t.Fatalf("released: %s", st)
			}
			if _, err := f.release(in.ID, false); !errors.Is(err, inquiries.ErrStale) {
				t.Fatalf("second decision: %v", err)
			}
			if len(f.closed) != 0 {
				t.Fatalf("the decided review was closed again: %v", f.closed)
			}
		})
	}
}

func TestDeniedAndExpiredReview(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	f.configure(space, nil)
	f.hold = true
	in := f.ask(alice, "k")
	f.answerIt(in.ID)
	_, err := f.release(in.ID, false)
	must(t, err)
	if got := f.get(in.ID); got.State != inquiries.Declined || got.DeclineReason != inquiries.NotReleased || got.Answer != "" {
		t.Fatalf("denied: %+v", got)
	}
	in = f.ask(alice, "l")
	f.answerIt(in.ID)
	f.clk.Advance(72 * time.Hour)
	st, err := f.release(in.ID, true) // before the timer ran
	must(t, err)
	if st != inquiries.Expired || f.get(in.ID).Answer != "" {
		t.Fatalf("late approval: %s", st)
	}
	in = f.ask(alice, "m")
	f.answerIt(in.ID)
	f.clk.Advance(72 * time.Hour)
	f.expire()
	wantState(t, f.get(in.ID), inquiries.Expired, "")
	if !slices.Contains(f.closed, "hum_"+in.ID) {
		t.Fatalf("review not closed: %v", f.closed)
	}
}

func TestHeldPlaces(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	f.configure(space, func(s *inquiries.Settings) { s.Limits.Running, s.Limits.HourlyToken = 2, 100 })
	f.hold = true
	asker := func(n int) inquiries.Asker {
		return inquiries.Asker{UserID: "usr_x", TokenID: fmt.Sprintf("atk_%d", n)}
	}
	// Each token asks three before any answer is held, so admission lets all of them in.
	type item struct {
		a  inquiries.Asker
		id string
	}
	var items []item
	for _, tok := range []int{1, 1, 1, 2, 2, 3, 3, 4} {
		items = append(items, item{asker(tok), f.ask(asker(tok), fmt.Sprint(len(items))).ID})
	}
	// Two runs end at the same time, again and again.
	for i := 0; i < len(items); i += 2 {
		refs := []inquiries.Ref{f.start(items[i].id), f.start(items[i+1].id)}
		var wg sync.WaitGroup
		for _, ref := range refs {
			must(t, f.svc.Record(f.ctx, ref, answer))
			wg.Go(func() {
				if err := f.svc.Finish(f.ctx, ref, inquiries.RunCompleted); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
	}
	held, byToken := 0, map[string]int{}
	for _, it := range items {
		got, err := f.svc.Get(f.ctx, it.a, space, it.id)
		must(t, err)
		if got.State == inquiries.AwaitingReview {
			held++
			byToken[it.a.TokenID]++
			continue
		}
		wantState(t, got, inquiries.Failed, inquiries.ReviewFull)
		if got.Answer != "" || got.ExpiresAt != nil {
			t.Fatalf("an unreleased answer shows, or an expiry: %+v", got)
		}
	}
	if held != 5 || byToken["atk_1"] != 2 {
		t.Fatalf("held %d, by token %v", held, byToken)
	}
	// The space's places are full: new inquiries are refused, and so are a full token's.
	_, _, err := f.svc.Create(f.ctx, asker(9), space, "new", request("q"))
	wantCode(t, err, apperr.CodeRateLimited)
	f.addSpace("spc_b")
	f.configure("spc_b", nil)
	_, _, err = f.svc.Create(f.ctx, asker(1), "spc_b", "new", request("q"))
	wantCode(t, err, apperr.CodeRateLimited)
}

// Every way a space stops allowing an inquiry ends it as withdrawn, and no later result or approval releases anything.
func TestWithdrawn(t *testing.T) {
	t.Parallel()
	off := func(f *fx) { f.configure(space, func(s *inquiries.Settings) { s.Enabled = false }) }
	lower := func(f *fx) { f.configure(space, func(s *inquiries.Settings) { s.MaxLevel = inquiries.ProjectSummary }) }
	block := func(f *fx) { must(f.t, f.svc.BlockAccount(f.ctx, admin, acc, "settings_applied")) }
	restore := func(f *fx) {
		must(f.t, f.s.W().TxNamed(f.ctx, "test.restore", func(tx *store.Tx) error {
			return inquiries.RestoreTx(f.ctx, tx, f.aw, func(_ context.Context, _ *store.Tx, _, action string) error {
				f.closed = append(f.closed, action)
				return nil
			})
		}))
	}
	for name, withdraw := range map[string]func(*fx){"off": off, "lowered": lower, "blocked": block, "restored": restore} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFx(t)
			f.configure(space, func(s *inquiries.Settings) { s.Limits.Running = 2 })
			f.hold = true
			held := f.ask(alice, "h")
			f.answerIt(held.ID)
			running := f.ask(alice, "r")
			ref := f.start(running.ID)
			must(t, f.svc.Record(f.ctx, ref, answer))
			queued := f.ask(alice, "q")

			withdraw(f)

			wantState(t, f.get(held.ID), inquiries.Failed, inquiries.Withdrawn)
			wantState(t, f.get(running.ID), inquiries.Failed, inquiries.Withdrawn)
			switch name {
			case "off", "restored":
				wantState(t, f.get(queued.ID), inquiries.Failed, inquiries.Withdrawn)
			case "lowered":
				if got := f.get(queued.ID); got.State != inquiries.Queued || got.Level != inquiries.ProjectSummary {
					t.Fatalf("queued: %+v", got)
				}
			case "blocked":
				wantState(t, f.get(queued.ID), inquiries.Queued, "")
				if err := f.svc.Start(f.ctx, queued.ID, acc); !errors.Is(err, inquiries.ErrBusy) {
					t.Fatalf("start on a blocked account: %v", err)
				}
				must(t, f.svc.UnblockAccount(f.ctx, admin, acc))
				f.start(queued.ID)
			}
			if !slices.Contains(f.closed, "hum_"+held.ID) || (name != "restored" && !f.run.wasStopped(ref.RunID)) {
				t.Fatalf("closed %v, stopped %v", f.closed, f.run.stopped)
			}
			if _, err := f.release(held.ID, true); !errors.Is(err, inquiries.ErrStale) {
				t.Fatalf("late approval: %v", err)
			}
			if err := f.svc.Finish(f.ctx, ref, inquiries.RunCompleted); !errors.Is(err, inquiries.ErrStale) {
				t.Fatalf("late finish: %v", err)
			}
			if f.get(held.ID).Answer != "" || f.get(running.ID).Answer != "" {
				t.Fatal("an answer was released")
			}
		})
	}
}

// The release and the finish check again themselves, also where nothing ended the inquiry at the time of the change.
func TestCheckedAgainAtRelease(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]string{
		"off":              `UPDATE inquiry_settings SET enabled = 0`,
		"lowered":          `UPDATE inquiry_settings SET max_level = 'project_summary'`,
		"account disabled": `UPDATE accounts SET enabled = 0`,
		"account blocked":  `INSERT INTO inquiry_account_blocks (account_id, reason, blocked_at) VALUES ('acc_1', 'x', 0)`,
		"space archived":   `UPDATE spaces SET state = 'archived'`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFx(t)
			f.configure(space, func(s *inquiries.Settings) { s.Limits.Running = 2 })
			f.hold = true
			held := f.ask(alice, "h")
			f.answerIt(held.ID)
			running := f.ask(alice, "r")
			ref := f.start(running.ID)
			must(t, f.svc.Record(f.ctx, ref, answer))
			f.exec(change)
			_, err := f.release(held.ID, true)
			must(t, err)
			wantState(t, f.get(held.ID), inquiries.Failed, inquiries.Withdrawn)
			f.hold = false
			must(t, f.svc.Finish(f.ctx, ref, inquiries.RunCompleted))
			wantState(t, f.get(running.ID), inquiries.Failed, inquiries.Withdrawn)
		})
	}
}

func TestTextIsRemovedAfter30Days(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	f.configure(space, func(s *inquiries.Settings) { s.Limits.Daily = 1 })
	in := f.ask(alice, "k")
	f.answerIt(in.ID)
	f.pin(in.ID, "rep_1")
	f.exec(`INSERT INTO inquiry_reads (inquiry_id, seq, run_id, kind, repository_id, path, commit_id, blob_id, line_from, line_to, bytes, created_at)
		VALUES (?, 1, 'run_x', 'file', 'rep_1', 'docs/a.md', 'abc', 'def', 1, 2, 3, 0)`, in.ID)
	finished := *f.get(in.ID).FinishedAt
	next, err := f.svc.NextDeadline(f.ctx)
	must(t, err)
	if !next.Equal(finished.Add(30 * 24 * time.Hour)) {
		t.Fatalf("next deadline %v", next)
	}
	f.clk.Advance(30*24*time.Hour - time.Second)
	f.expire()
	if f.get(in.ID).Answer == "" {
		t.Fatal("removed early")
	}
	f.clk.Advance(time.Second)
	f.expire()
	got := f.get(in.ID)
	if got.State != inquiries.Answered || got.Answer != "" || len(got.Evidence) != 0 || got.CorrelationID != "" {
		t.Fatalf("after: %+v", got)
	}
	var row string
	must(t, f.s.ReadDB().QueryRowContext(f.ctx, `SELECT question || context || correlation_id || answer || evidence_json || scan_result FROM inquiries`).Scan(&row))
	if row != "[]" {
		t.Fatalf("text left: %q", row)
	}
	if r, v := f.count("inquiry_reads"), f.count("inquiry_revisions"); r != 0 || v != 0 {
		t.Fatalf("%d reads and %d revisions left", r, v)
	}
	// The key still names the inquiry. The request's digest is gone, so no request conflicts with it any more.
	if n := f.count("inquiries WHERE request_hash <> zeroblob(32)"); n != 0 {
		t.Fatal("the request's digest is left")
	}
	for _, q := range []string{"what does it do?", "another"} {
		again, created, err := f.svc.Create(f.ctx, alice, space, "k", request(q))
		must(t, err)
		if created || again.ID != in.ID {
			t.Fatal("the key was used twice")
		}
	}
	if next, err = f.svc.NextDeadline(f.ctx); err != nil || !next.IsZero() {
		t.Fatalf("next deadline %v %v", next, err)
	}
	// The audit log holds no text.
	var details string
	must(t, f.s.ReadDB().QueryRowContext(f.ctx, `SELECT group_concat(details_json) FROM audit_events`).Scan(&details))
	for _, s := range []string{"what does it do", "ctx-text", "corr-text", "the answer", "README"} {
		if strings.Contains(details, s) {
			t.Fatalf("audit holds %q", s)
		}
	}
}

func TestSettingsRepositories(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	f.exec(`INSERT INTO space_repositories (id, space_id, name, path, url, created_at, created_by, updated_at, updated_by, clone_policy)
		VALUES ('rep_1', ?, 'app', 'app', '', 0, 't', 0, 't', 'manual')`, space)
	set := inquiries.DefaultSettings(space)
	set.Repositories = []inquiries.Repository{{RepositoryID: "rep_other", Branch: "main", PublicLabel: "app"}}
	_, err := f.svc.SetSettings(f.ctx, admin, set)
	wantCode(t, err, apperr.CodeInvalid)
	set.Repositories[0].RepositoryID = "rep_1"
	set.PublicNames = []string{"app"}
	got, err := f.svc.SetSettings(f.ctx, admin, set)
	must(t, err)
	if len(got.Repositories) != 1 || got.Repositories[0].PublicLabel != "app" || !slices.Equal(got.PublicNames, set.PublicNames) || got.Version != 1 {
		t.Fatalf("settings %+v", got)
	}
}

func TestResultNeedsTheQuestionFetched(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	f.configure(space, nil)
	in := f.ask(alice, "k")
	first := f.startUnfetched(in.ID)
	if err := f.svc.Record(f.ctx, first, answer); !errors.Is(err, inquiries.ErrNotFetched) {
		t.Fatalf("record without a fetch: %v", err)
	}
	must(t, f.svc.RecordFetch(f.ctx, first))
	must(t, f.svc.RecordFetch(f.ctx, first))
	must(t, f.svc.Finish(f.ctx, first, inquiries.RunDied))

	// The first run's fetch is not the second's, and the first can fetch no more.
	second := f.startUnfetched(in.ID)
	if err := f.svc.RecordFetch(f.ctx, first); !errors.Is(err, inquiries.ErrStale) {
		t.Fatalf("an earlier run's fetch: %v", err)
	}
	if err := f.svc.Record(f.ctx, second, inquiries.Result{Decline: inquiries.Unclear}); !errors.Is(err, inquiries.ErrNotFetched) {
		t.Fatalf("record on the first run's fetch: %v", err)
	}
	f.clk.Advance(10 * time.Minute)
	if err := f.svc.RecordFetch(f.ctx, second); !errors.Is(err, inquiries.ErrStale) {
		t.Fatalf("a fetch after the run's deadline: %v", err)
	}
}

func TestUncountedAnswerIsNotKept(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	f.configure(space, nil)
	in := f.ask(alice, "k")
	ref := f.start(in.ID)
	must(t, f.svc.Record(f.ctx, ref, inquiries.Result{Answer: "A"}))
	must(t, f.svc.Finish(f.ctx, ref, inquiries.RunNotCounted))
	ref = f.start(in.ID)
	must(t, f.svc.Record(f.ctx, ref, inquiries.Result{Answer: "B"}))
	must(t, f.svc.Finish(f.ctx, ref, inquiries.RunCompleted))
	if got := f.get(in.ID); got.State != inquiries.Answered || got.Answer != "B" || len(got.Evidence) != 0 {
		t.Fatalf("after the second run: %+v", got)
	}
}

func TestLapsedGate(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	f.configure(space, nil)
	waiting, late := f.ask(alice, "w"), f.ask(alice, "l")
	f.gate = apperr.New(apperr.CodePrecondition, "confirm the account again")
	if err := f.svc.Start(f.ctx, waiting.ID, acc); !errors.Is(err, inquiries.ErrBusy) {
		t.Fatalf("start with a lapsed gate: %v", err)
	}
	wantState(t, f.get(waiting.ID), inquiries.Queued, "")

	set, err := f.svc.GetSettings(f.ctx, space)
	must(t, err)
	set.MaxLevel = inquiries.Documentation
	set, err = f.svc.SetSettings(f.ctx, admin, set)
	must(t, err) // lowering never needs the gate
	wider := set
	wider.Limits.Daily++
	_, err = f.svc.SetSettings(f.ctx, admin, wider)
	wantCode(t, err, apperr.CodePrecondition)

	// At the deadline it fails, whether Start or Expire finds it.
	f.clk.Advance(time.Hour)
	if err := f.svc.Start(f.ctx, late.ID, acc); !errors.Is(err, inquiries.ErrStale) {
		t.Fatalf("start of a late one: %v", err)
	}
	wantState(t, f.get(late.ID), inquiries.Failed, inquiries.Withdrawn)
	f.expire()
	wantState(t, f.get(waiting.ID), inquiries.Failed, inquiries.Withdrawn)

	set.Enabled = false
	_, err = f.svc.SetSettings(f.ctx, admin, set)
	must(t, err) // neither does turning off
}

func TestGateIsToldTheAccount(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	f.configure(space, nil)
	f.exec(`INSERT INTO accounts (id, name, kind, secret_enc, secret_rotated_at, created_at, created_by, updated_at)
		VALUES ('acc_2', 'two', 'claude_oauth_token', x'00', 0, 0, 't', 0)`)
	f.refuses = "acc_2"
	in := f.ask(alice, "k")
	if err := f.svc.Start(f.ctx, in.ID, "acc_2"); !errors.Is(err, inquiries.ErrBusy) || len(f.run.launched) != 0 {
		t.Fatalf("start on an account the gate refuses: %v", err)
	}
	wantState(t, f.get(in.ID), inquiries.Queued, "")
	f.start(in.ID)
}

// A gate that fails is no refusal: the inquiry stays as it is until the gate answers.
func TestGateErrorAtTheDeadline(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	f.configure(space, nil)
	in := f.ask(alice, "k")
	f.gate = errors.New("database is gone")
	f.clk.Advance(time.Hour)
	if _, err := f.svc.Expire(f.ctx); !errors.Is(err, f.gate) {
		t.Fatalf("expire: %v", err)
	}
	if err := f.svc.Start(f.ctx, in.ID, acc); !errors.Is(err, f.gate) {
		t.Fatalf("start: %v", err)
	}
	wantState(t, f.get(in.ID), inquiries.Queued, "")
	f.gate = nil
	f.expire()
	wantState(t, f.get(in.ID), inquiries.Expired, "")
}

// A queued second run does not keep the commit of what was taken away since the first run pinned it.
func TestNarrowingDropsQueuedPins(t *testing.T) {
	t.Parallel()
	one := inquiries.Repository{RepositoryID: "rep_1", Branch: "main", PublicLabel: "one"}
	two := inquiries.Repository{RepositoryID: "rep_2", Branch: "main", PublicLabel: "two"}
	list := func(f *fx, repos ...inquiries.Repository) {
		f.configure(space, func(s *inquiries.Settings) { s.Repositories = repos })
	}
	other := one
	other.Branch = "public"
	for name, change := range map[string]func(*fx){
		"another branch": func(f *fx) { list(f, other, two) },
		"removed and added again": func(f *fx) {
			list(f, two)
			list(f, other, two)
		},
		"another branch with a lower level": func(f *fx) {
			f.configure(space, func(s *inquiries.Settings) {
				s.Repositories, s.MaxLevel = []inquiries.Repository{other, two}, inquiries.ProjectSummary
			})
		},
		"removed from the space": func(f *fx) {
			must(f.t, f.s.W().TxNamed(f.ctx, "test.remove", func(tx *store.Tx) error {
				return inquiries.RepositoryRemovedTx(f.ctx, tx, f.aw, admin, space, "rep_1", nil, nil)
			}))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFx(t)
			f.repository("rep_1")
			f.repository("rep_2")
			list(f, one, two)
			in := f.ask(alice, "k")
			ref := f.start(in.ID)
			f.pin(in.ID, "rep_1")
			f.pin(in.ID, "rep_2")
			must(t, f.svc.Finish(f.ctx, ref, inquiries.RunDied))
			ended := f.ask(alice, "k2") // its pins are not this change's to forget
			_, err := f.svc.Cancel(f.ctx, alice, space, ended.ID)
			must(t, err)
			f.pin(ended.ID, "rep_1")

			change(f)

			wantState(t, f.get(in.ID), inquiries.Queued, "")
			if n, kept := f.count("inquiry_revisions WHERE inquiry_id = '"+in.ID+"'"), f.count("inquiry_revisions WHERE repository_id = 'rep_2'"); n != 1 || kept != 1 {
				t.Fatalf("%d pins, %d of the untouched repository", n, kept)
			}
			if n := f.count("inquiry_revisions WHERE inquiry_id = '" + ended.ID + "'"); n != 1 {
				t.Fatalf("%d pins of the other inquiry, want 1", n)
			}
		})
	}
}

// The removal of a repository from its space stops the runs it ends, after the commit.
func TestRepositoryRemovalStopsTheRun(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	f.repository("rep_1")
	f.configure(space, func(s *inquiries.Settings) {
		s.Repositories = []inquiries.Repository{{RepositoryID: "rep_1", Branch: "main", PublicLabel: "one"}}
	})
	in := f.ask(alice, "k")
	ref := f.start(in.ID)
	var stopped []string
	// The request that removes it ends with the commit; the stop still goes out, and one that fails is logged.
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	stop := func(ctx context.Context, runID string) error {
		stopped = append(stopped, runID)
		cancel()
		must(t, ctx.Err())
		return errors.New("the node is away")
	}
	remove := func(rollback error) error {
		return f.s.W().TxNamed(f.ctx, "test.remove", func(tx *store.Tx) error {
			must(t, inquiries.RepositoryRemovedTx(ctx, tx, f.aw, admin, space, "rep_1", nil, stop))
			if len(stopped) != 0 {
				t.Fatal("stopped inside the transaction")
			}
			return rollback
		})
	}
	undo := errors.New("undo")
	if err := remove(undo); !errors.Is(err, undo) || len(stopped) != 0 {
		t.Fatalf("rolled back: %v, stopped %v", err, stopped)
	}
	must(t, remove(nil))
	if !slices.Equal(stopped, []string{ref.RunID}) {
		t.Fatalf("stopped %v", stopped)
	}
	wantState(t, f.get(in.ID), inquiries.Failed, inquiries.Withdrawn)
}

func TestGateIsAskedForWhatWidens(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	f.repository("rep_1")
	f.repository("rep_2")
	f.configure(space, func(s *inquiries.Settings) {
		s.Repositories = []inquiries.Repository{{RepositoryID: "rep_1", Branch: "main", PublicLabel: "one", SummaryPaths: []string{"a", "b"}}}
		s.MaxLevel, s.ReviewMode, s.ExtraText = inquiries.Documentation, inquiries.ReviewEvery, "text"
		s.DeniedPaths, s.PublicNames, s.LinkHosts = []string{"x"}, []string{"one"}, []string{"example.com"}
	})
	f.gate = apperr.New(apperr.CodePrecondition, "lapsed")
	cur, err := f.svc.GetSettings(f.ctx, space)
	must(t, err)
	for name, widen := range map[string]func(*inquiries.Settings){
		"level":  func(s *inquiries.Settings) { s.MaxLevel = inquiries.TechnicalReadOnly },
		"review": func(s *inquiries.Settings) { s.ReviewMode = inquiries.ReviewHeld },
		"limit":  func(s *inquiries.Settings) { s.Limits.DailyTokens++ },
		"repository": func(s *inquiries.Settings) {
			s.Repositories = append(s.Repositories, inquiries.Repository{RepositoryID: "rep_2", Branch: "main", PublicLabel: "two"})
		},
		"branch":       func(s *inquiries.Settings) { s.Repositories[0].Branch = "other" },
		"public label": func(s *inquiries.Settings) { s.Repositories[0].PublicLabel = "other" },
		"summary path": func(s *inquiries.Settings) { s.Repositories[0].SummaryPaths = []string{"a", "b", "c"} },
		"denied path":  func(s *inquiries.Settings) { s.DeniedPaths = nil },
		"public name":  func(s *inquiries.Settings) { s.PublicNames = []string{"one", "owner"} },
		"link host":    func(s *inquiries.Settings) { s.LinkHosts = []string{"example.org"} },
		"text":         func(s *inquiries.Settings) { s.ExtraText = "other" },
		"model":        func(s *inquiries.Settings) { s.Model = "other" },
	} {
		set := cur
		set.Repositories = slices.Clone(cur.Repositories)
		widen(&set)
		if _, err := f.svc.SetSettings(f.ctx, admin, set); apperr.CodeOf(err) != apperr.CodePrecondition {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Every limit, also one added later.
	for i := range reflect.TypeFor[inquiries.Limits]().NumField() {
		set := cur
		l := reflect.ValueOf(&set.Limits).Elem().Field(i)
		l.SetInt(l.Int() + 1)
		if _, err := f.svc.SetSettings(f.ctx, admin, set); apperr.CodeOf(err) != apperr.CodePrecondition {
			t.Errorf("limit %s: %v", reflect.TypeFor[inquiries.Limits]().Field(i).Name, err)
		}
	}
	set := cur
	set.Repositories, set.LinkHosts, set.ExtraText, set.Limits.Daily = nil, nil, "", 1
	set.DeniedPaths = []string{"x", "y"}
	_, err = f.svc.SetSettings(f.ctx, admin, set)
	must(t, err)
}

func TestNarrowedReading(t *testing.T) {
	t.Parallel()
	repos := func(s *inquiries.Settings) {
		s.Repositories = []inquiries.Repository{
			{RepositoryID: "rep_1", Branch: "main", PublicLabel: "one", SummaryPaths: []string{"a"}},
			{RepositoryID: "rep_2", Branch: "main", PublicLabel: "two"},
		}
		s.Limits.Running, s.Limits.HourlyToken, s.Limits.HeldToken = 2, 100, 5
	}
	change := func(c func(*inquiries.Settings)) func(*fx) {
		return func(f *fx) { f.configure(space, c) }
	}
	for name, tc := range map[string]struct {
		do func(*fx)
		// all: every held answer is closed, not only those that may draw on rep_1.
		all bool
	}{
		"repository unlisted": {change(func(s *inquiries.Settings) { s.Repositories = s.Repositories[1:] }), false},
		"another branch":      {change(func(s *inquiries.Settings) { s.Repositories[0].Branch = "public" }), false},
		"listed path removed": {change(func(s *inquiries.Settings) { s.Repositories[0].SummaryPaths = nil }), false},
		"path denied":         {change(func(s *inquiries.Settings) { s.DeniedPaths = []string{"internal"} }), true},
		"repository removed from the space": {func(f *fx) {
			must(f.t, f.s.W().TxNamed(f.ctx, "test.remove", func(tx *store.Tx) error {
				return inquiries.RepositoryRemovedTx(f.ctx, tx, f.aw, admin, space, "rep_1", nil, nil)
			}))
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFx(t)
			f.repository("rep_1")
			f.repository("rep_2")
			f.configure(space, repos)
			f.hold = true
			held := func(key string, pinned ...string) string {
				in := f.ask(alice, key)
				f.answerIt(in.ID)
				for _, r := range pinned {
					f.pin(in.ID, r)
				}
				return in.ID
			}
			on1, on2, unknown := held("1", "rep_1", "rep_2"), held("2", "rep_2"), held("u")
			running := f.ask(alice, "r")
			ref := f.start(running.ID)
			must(t, f.svc.Record(f.ctx, ref, answer))
			// Held, and only a read ties it to rep_1.
			read := held("read", "rep_2")
			f.exec(`INSERT INTO inquiry_reads (inquiry_id, seq, run_id, kind, repository_id, path, commit_id, blob_id, line_from, line_to, bytes, created_at)
				VALUES (?, 1, 'run_x', 'file', 'rep_1', 'a', 'abc', 'def', 1, 2, 3, 0)`, read)
			queued := f.ask(alice, "q")

			tc.do(f)

			wantState(t, f.get(read), inquiries.Failed, inquiries.Withdrawn)

			wantState(t, f.get(running.ID), inquiries.Failed, inquiries.Withdrawn)
			wantState(t, f.get(queued.ID), inquiries.Queued, "")
			wantState(t, f.get(on1), inquiries.Failed, inquiries.Withdrawn)
			wantState(t, f.get(unknown), inquiries.Failed, inquiries.Withdrawn)
			if _, err := f.release(on1, true); !errors.Is(err, inquiries.ErrStale) {
				t.Fatalf("approval afterwards: %v", err)
			}
			if tc.all {
				wantState(t, f.get(on2), inquiries.Failed, inquiries.Withdrawn)
			} else {
				wantState(t, f.get(on2), inquiries.AwaitingReview, "")
			}
		})
	}
}

func TestGuards(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	f.configure(space, nil)

	late := f.ask(alice, "late")
	f.clk.Advance(time.Hour)
	if err := f.svc.Start(f.ctx, late.ID, acc); !errors.Is(err, inquiries.ErrStale) || len(f.run.launched) != 0 {
		t.Fatalf("start of an expired one: %v", err)
	}
	wantState(t, f.get(late.ID), inquiries.Expired, "")

	f.hold = true
	held := f.ask(alice, "h")
	f.answerIt(held.ID)
	err := f.s.W().TxNamed(f.ctx, "test.release", func(tx *store.Tx) error {
		_, err := f.svc.ReleaseTx(f.ctx, tx, admin, "spc_other", held.ID, true)
		return err
	})
	wantCode(t, err, apperr.CodeNotFound)
	wantState(t, f.get(held.ID), inquiries.AwaitingReview, "")

	f.exec(`UPDATE spaces SET state = 'archived'`)
	_, _, err = f.svc.Create(f.ctx, alice, space, "a", request("q"))
	if !errors.Is(err, inquiries.ErrDisabled) {
		t.Fatalf("create in an archived space: %v", err)
	}
}

func TestOnlyTheScannedAnswerIsReleased(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	must(t, f.s.Close())
	f.scanTimeout = time.Minute
	f.open()
	f.configure(space, nil)
	in := f.ask(alice, "k")
	f.scan = func(ctx context.Context) (bool, string, error) {
		err := f.s.W().TxNamed(ctx, "test.change", func(tx *store.Tx) error {
			_, err := tx.SQL.ExecContext(ctx, `UPDATE inquiries SET answer = 'not the scanned one'`)
			return err
		})
		return false, "", err
	}
	f.answerIt(in.ID)
	wantState(t, f.get(in.ID), inquiries.AwaitingReview, "")
}
