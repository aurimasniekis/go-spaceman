package agent

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/harness"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/runner/runnertest"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// Acknowledged final usage reports on the node (ADR-0113).

// ufCentral welcomes the node at minor, forwards what it sends and can drop the connection (the node reconnects).
type ufCentral struct {
	srv    *httptest.Server
	minor  atomic.Int32
	refuse atomic.Bool // refuse new connections (central unreachable)
	msgs   chan proto.Envelope
	out    chan []byte
	conn   atomic.Pointer[websocket.Conn]
}

func newUFCentral(t *testing.T, minor int) *ufCentral {
	t.Helper()
	fc := &ufCentral{msgs: make(chan proto.Envelope, 256), out: make(chan []byte, 16)}
	fc.minor.Store(int32(minor))
	fc.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fc.refuse.Load() {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{proto.Subprotocol}})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		conn.SetReadLimit(proto.MaxMessage)
		fc.conn.Store(conn)
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		go func() {
			for {
				select {
				case b := <-fc.out:
					if conn.Write(ctx, websocket.MessageText, b) != nil {
						return
					}
				case <-ctx.Done():
					return
				}
			}
		}()
		for {
			_, b, err := conn.Read(ctx)
			if err != nil {
				return
			}
			env, err := proto.Decode(b)
			if err != nil {
				return
			}
			if env.Type == proto.TypeHello {
				fc.send(t, proto.TypeWelcome, proto.Welcome{NodeID: "nod_test", Minor: int(fc.minor.Load()), HeartbeatInterval: time.Hour})
			}
			fc.msgs <- env
		}
	}))
	t.Cleanup(fc.srv.Close)
	return fc
}

func (fc *ufCentral) send(t *testing.T, typ string, body any) {
	b, err := proto.Encode("msg_"+typ, typ, time.Now(), body)
	if err != nil {
		t.Error(err)
		return
	}
	fc.out <- b
}

// drop closes the current connection.
func (fc *ufCentral) drop() {
	if c := fc.conn.Load(); c != nil {
		_ = c.CloseNow()
	}
}

// usageReport waits for the next usage.report (skipping other messages) and returns it; ok is false after wait.
func (fc *ufCentral) usageReport(t *testing.T, wait time.Duration) (proto.UsageReport, bool) {
	t.Helper()
	deadline := time.After(wait)
	for {
		select {
		case env := <-fc.msgs:
			if env.Type != proto.TypeUsage {
				continue
			}
			var rep proto.UsageReport
			if err := env.Decode(&rep); err != nil {
				t.Fatal(err)
			}
			return rep, true
		case <-deadline:
			return proto.UsageReport{}, false
		}
	}
}

// mustUsageReport is usageReport that fails the test after a timeout, and checks the report is runID's final one.
func (fc *ufCentral) mustUsageReport(t *testing.T, runID, what string) proto.UsageReport {
	t.Helper()
	rep, ok := fc.usageReport(t, 10*time.Second)
	if !ok {
		t.Fatalf("no usage.report: %s", what)
	}
	if rep.RunID != runID || !rep.Final {
		t.Fatalf("%s: report %+v", what, rep)
	}
	return rep
}

// noUsageReport fails if a usage.report arrives within wait.
func (fc *ufCentral) noUsageReport(t *testing.T, wait time.Duration, what string) {
	t.Helper()
	if rep, ok := fc.usageReport(t, wait); ok {
		t.Fatalf("%s: unexpected usage.report %+v", what, rep)
	}
}

// shortResend makes the resend backoff short for one test.
func shortResend(t *testing.T, lo, hi time.Duration) {
	t.Helper()
	oldLo, oldHi := usageResendMin, usageResendMax
	usageResendMin, usageResendMax = lo, hi
	t.Cleanup(func() { usageResendMin, usageResendMax = oldLo, oldHi })
}

func ufAgent(t *testing.T, log *slog.Logger) *Agent {
	t.Helper()
	a := pruneAgent(t, t.TempDir())
	a.o.Runner = runnertest.New()
	if log != nil {
		a.log = log
	}
	return a
}

func ufState(t *testing.T, a *Agent, runID string) (int, bool) {
	t.Helper()
	n, acked, found, err := a.j.UsageFinalState(context.Background(), runID)
	if err != nil || !found {
		t.Fatalf("no journaled final report for %s: %v", runID, err)
	}
	return n, acked
}

// A run that ends while disconnected keeps its final report journaled. At minor 18 the welcome sends it, the backoff
// sends it again while central does not answer, the timer stops while disconnected, a reconnect's welcome sends it
// again, and the ack ends it: nothing is sent after that.
func TestUsageFinalResentUntilAcked(t *testing.T) {
	shortResend(t, 150*time.Millisecond, 300*time.Millisecond)
	a := ufAgent(t, nil)
	ctx := context.Background()
	run := runRow{RunID: "run_uf1", Harness: harness.KindCodex}
	a.usageFinal(ctx, run)
	if n, acked := ufState(t, a, run.RunID); n != 0 || acked {
		t.Fatalf("disconnected: attempts %d acked %v", n, acked)
	}
	fc := newUFCentral(t, proto.MinorUsageAck)
	runAgent2(t, a, fc.srv.URL)
	first := fc.mustUsageReport(t, run.RunID, "after the welcome")
	if first.Source != proto.UsageUnavailable {
		t.Fatalf("report %+v", first)
	}
	fc.mustUsageReport(t, run.RunID, "on the backoff while connected")
	// The connection ends and central stays unreachable: the resend timer is stopped, nothing is sent.
	fc.refuse.Store(true)
	fc.drop()
	waitUntil(t, "timer stopped after the disconnect", func() bool {
		a.usageResendMu.Lock()
		defer a.usageResendMu.Unlock()
		c, _ := a.connMinor()
		return !c && a.usageResend == nil
	})
	_, _ = fc.usageReport(t, 50*time.Millisecond) // one may have been in flight as the connection dropped
	fc.refuse.Store(false)
	fc.mustUsageReport(t, run.RunID, "after the reconnect") // the welcome's resend
	fc.send(t, proto.TypeUsageAck, proto.UsageAck{RunID: run.RunID, Final: true})
	waitUntil(t, "acked", func() bool { _, acked := ufState(t, a, run.RunID); return acked })
	// At most one report was in flight when the ack landed; after it nothing more (the backoff is 300 ms at most).
	_, _ = fc.usageReport(t, 100*time.Millisecond)
	fc.noUsageReport(t, time.Second, "after the ack")
}

// A central below minor 18 never answers: the report goes out fire-and-forget, as before, and is marked acknowledged at
// once, both for a run that ended while disconnected (the welcome decides) and for one that ends while connected.
func TestUsageFinalOldCentralMarkedAckedAtOnce(t *testing.T) {
	shortResend(t, 100*time.Millisecond, 100*time.Millisecond)
	a := ufAgent(t, nil)
	ctx := context.Background()
	before := runRow{RunID: "run_uf_before", Harness: harness.KindCodex}
	a.usageFinal(ctx, before)
	fc := newUFCentral(t, proto.MinorUsageAck-1)
	runAgent2(t, a, fc.srv.URL)
	fc.mustUsageReport(t, before.RunID, "after the welcome")
	waitUntil(t, "marked acked", func() bool { _, acked := ufState(t, a, before.RunID); return acked })
	waitUntil(t, "connected", func() bool { c, _ := a.connMinor(); return c })
	during := runRow{RunID: "run_uf_during", Harness: harness.KindCodex}
	a.usageFinal(ctx, during)
	fc.mustUsageReport(t, during.RunID, "at the run's end")
	if _, acked := ufState(t, a, during.RunID); !acked {
		t.Fatal("a report to an old central was left unacknowledged")
	}
	fc.noUsageReport(t, 500*time.Millisecond, "resent to an old central")
	a.usageResendMu.Lock()
	armed := a.usageResend != nil
	a.usageResendMu.Unlock()
	if armed {
		t.Fatal("resend timer armed against an old central")
	}
}

// The first final report of a run is the one journaled and resent; a later one (run-end work repeated) changes nothing.
func TestUsageFinalFirstReportWins(t *testing.T) {
	a := ufAgent(t, nil)
	ctx := context.Background()
	first := proto.UsageReport{RunID: "run_uf2", Source: proto.UsageUnavailable, Final: true, Note: "first", Models: []proto.ModelUsage{}}
	if _, err := a.j.journalUsageFinal(ctx, first, a.now()); err != nil {
		t.Fatal(err)
	}
	row, err := a.j.journalUsageFinal(ctx, proto.UsageReport{RunID: "run_uf2", Source: proto.UsageUnavailable, Final: true, Note: "second"}, a.now())
	if err != nil || row.Report.Note != "first" {
		t.Fatalf("stored %+v %v", row.Report, err)
	}
}

// usage.ack ends a journaled report, also with Error (a refusal is final, logged once); an ack for a run without one
// is ignored.
func TestUsageAckWithErrorStopsAndUnknownIgnored(t *testing.T) {
	var buf syncBuffer
	a := ufAgent(t, slog.New(slog.NewTextHandler(&buf, nil)))
	ctx := context.Background()
	if _, err := a.j.journalUsageFinal(ctx, proto.UsageReport{RunID: "run_uf3", Source: proto.UsageUnavailable, Final: true}, a.now()); err != nil {
		t.Fatal(err)
	}
	a.usageAcked(ctx, proto.UsageAck{RunID: "run_unknown", Error: "x"})
	if _, acked := ufState(t, a, "run_uf3"); acked {
		t.Fatal("another run's ack acknowledged the report")
	}
	if _, found, _ := a.j.usageFinal(ctx, "run_unknown"); found {
		t.Fatal("an ack for an unknown run created a row")
	}
	a.usageAcked(ctx, proto.UsageAck{RunID: "run_uf3", Error: "the run is not assigned to this node"})
	if _, acked := ufState(t, a, "run_uf3"); !acked {
		t.Fatal("a refusal did not end the report")
	}
	if !strings.Contains(buf.String(), "central refused the final usage report") {
		t.Fatalf("refusal not logged: %s", buf.String())
	}
	if rows, err := a.j.unackedUsageFinals(ctx); err != nil || len(rows) != 0 {
		t.Fatalf("unacked %+v %v", rows, err)
	}
}

// The resend timer runs only while connected at minor 18: it is stopped when the connection ends, a late arm from the
// ended connection neither starts it nor stops the new connection's, and it is not armed below minor 18.
func TestUsageResendTimerFollowsTheConnection(t *testing.T) {
	a := ufAgent(t, nil)
	ctx := context.Background()
	if _, err := a.j.journalUsageFinal(ctx, proto.UsageReport{RunID: "run_uf4", Source: proto.UsageUnavailable, Final: true}, a.now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	armed := func() bool {
		a.usageResendMu.Lock()
		defer a.usageResendMu.Unlock()
		return a.usageResend != nil
	}
	connect := func(minor int) (context.Context, context.CancelFunc) {
		c, cancel := context.WithCancel(ctx)
		a.mu.Lock()
		a.connected, a.minor, a.connCtx = true, minor, c
		a.mu.Unlock()
		return c, cancel
	}
	old, endOld := connect(proto.MinorUsageAck)
	a.armUsageResend(old)
	if !armed() {
		t.Fatal("not armed while connected at minor 18")
	}
	endOld()
	a.mu.Lock()
	a.connected = false
	a.mu.Unlock()
	a.stopUsageResend()
	if armed() {
		t.Fatal("still armed after the disconnect")
	}
	a.armUsageResend(old)
	if armed() {
		t.Fatal("armed for an ended connection")
	}
	cur, endCur := connect(proto.MinorUsageAck)
	defer endCur()
	a.armUsageResend(cur)
	a.armUsageResend(old) // a late arm of the old connection
	if !armed() {
		t.Fatal("a late arm of the ended connection stopped the new connection's timer")
	}
	a.stopUsageResend()
	old17, end17 := connect(proto.MinorUsageAck - 1)
	defer end17()
	a.armUsageResend(old17)
	if armed() {
		t.Fatal("armed below minor 18")
	}
	if d := usageResendDelay(1); d != usageResendMin {
		t.Fatalf("first delay %v", d)
	}
	if d := usageResendDelay(3); d != 4*usageResendMin {
		t.Fatalf("third delay %v", d)
	}
	if d := usageResendDelay(50); d != usageResendMax {
		t.Fatalf("capped delay %v", d)
	}
}

// An unacknowledged final report holds its ended run in the journal; once acknowledged the run is pruned with it. An
// unacknowledged report older than usageFinalMaxAge is dropped with one warning and holds nothing.
func TestPruneHoldsUnackedUsageFinal(t *testing.T) {
	var buf syncBuffer
	dir := t.TempDir()
	j, err := OpenJournal(context.Background(), filepath.Join(dir, "journal"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = j.Close() })
	a := New(j, Options{DataDir: dir, Clock: clock.System{}, Log: slog.New(slog.NewTextHandler(&buf, nil))})
	ctx := context.Background()
	for _, id := range []string{"run_held", "run_acked", "run_stale"} {
		seedRun(t, a, id, proto.RunExited, 45*day)
		r, _ := a.j.getRun(ctx, id)
		a.noteSent([]runRow{r})
	}
	journal := func(id string, at time.Time) {
		if _, err := a.j.journalUsageFinal(ctx, proto.UsageReport{RunID: id, Source: proto.UsageUnavailable, Final: true}, at); err != nil {
			t.Fatal(err)
		}
	}
	journal("run_held", a.now().Add(-29*day))
	journal("run_acked", a.now())
	journal("run_stale", a.now().Add(-31*day))
	if _, err := a.j.ackUsageFinal(ctx, "run_acked", a.now()); err != nil {
		t.Fatal(err)
	}
	ack(a)
	if got := runIDs(t, a); len(got) != 1 || got[0] != "run_held" {
		t.Fatalf("journal after prune %v, want only run_held", got)
	}
	var rows int
	_ = a.j.s.ReadDB().QueryRow(`SELECT COUNT(*) FROM usage_finals`).Scan(&rows)
	if rows != 1 {
		t.Fatalf("%d usage_finals rows left, want run_held's", rows)
	}
	if n := strings.Count(buf.String(), "final usage reports central never acknowledged were dropped"); n != 1 {
		t.Fatalf("%d drop warnings: %s", n, buf.String())
	}
	if _, err := a.j.ackUsageFinal(ctx, "run_held", a.now()); err != nil {
		t.Fatal(err)
	}
	if n := a.pruneRuns(ctx); n != 1 {
		t.Fatalf("pruned %d after the ack", n)
	}
}

// A send whose journal write fails leaves next_at in the past; the re-arm must not then send in a loop: it waits at
// least usageResendMin.
func TestUsageFinalJournalWriteFailureDoesNotSpin(t *testing.T) {
	shortResend(t, 200*time.Millisecond, 200*time.Millisecond)
	a := ufAgent(t, nil)
	ctx := context.Background()
	if _, err := a.j.journalUsageFinal(ctx, proto.UsageReport{RunID: "run_uf_spin", Source: proto.UsageUnavailable, Final: true}, a.now()); err != nil {
		t.Fatal(err)
	}
	// Every write of the send's bookkeeping fails.
	if err := a.j.s.W().TxNamed(ctx, "test.trigger", func(tx *store.Tx) error {
		_, err := tx.SQL.ExecContext(ctx, `CREATE TRIGGER usage_finals_fail BEFORE UPDATE ON usage_finals BEGIN SELECT RAISE(ABORT, 'disk full'); END`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	fc := newUFCentral(t, proto.MinorUsageAck)
	runAgent2(t, a, fc.srv.URL)
	n := 0
	deadline := time.After(time.Second)
loop:
	for {
		select {
		case <-deadline:
			break loop
		default:
		}
		if _, ok := fc.usageReport(t, 20*time.Millisecond); ok {
			n++
		}
	}
	// One at the welcome, then one per 200 ms: about 5 in a second; a spin sends thousands.
	if n < 2 || n > 8 {
		t.Fatalf("%d reports in 1s with a failing journal write, want a few (one per usageResendMin)", n)
	}
}

// A report created 31 days ago and sent just now (updated_at is new) is still dropped: the age is created_at.
func TestDropStaleUsageFinalUsesCreatedAt(t *testing.T) {
	a := ufAgent(t, nil)
	ctx := context.Background()
	now := a.now()
	if _, err := a.j.journalUsageFinal(ctx, proto.UsageReport{RunID: "run_uf_old", Source: proto.UsageUnavailable, Final: true}, now.Add(-31*day)); err != nil {
		t.Fatal(err)
	}
	if err := a.j.usageFinalSent(ctx, "run_uf_old", 5, now.Add(time.Hour), now); err != nil {
		t.Fatal(err)
	}
	n, err := a.j.dropStaleUsageFinals(ctx, now.Add(-usageFinalMaxAge))
	if err != nil || n != 1 {
		t.Fatalf("dropped %d (%v), want the 31-day-old report though it was sent just now", n, err)
	}
}

// A report not yet due is not sent by the timer's pass.
func TestResendDueSkipsReportsNotYetDue(t *testing.T) {
	shortResend(t, time.Hour, time.Hour)
	a := ufAgent(t, nil)
	ctx := context.Background()
	// Journal the report before connecting. The welcome resends every unacknowledged report whether due or not, on a
	// goroutine that starts after the connection is marked up; a row journaled after "connected" would be sent by
	// that pass or not depending on scheduling. So consume the welcome's send first, then check the timer's pass.
	now := a.now()
	if _, err := a.j.journalUsageFinal(ctx, proto.UsageReport{RunID: "run_uf_future", Source: proto.UsageUnavailable, Final: true}, now); err != nil {
		t.Fatal(err)
	}
	if err := a.j.usageFinalSent(ctx, "run_uf_future", 1, now.Add(time.Hour), now); err != nil {
		t.Fatal(err)
	}
	fc := newUFCentral(t, proto.MinorUsageAck)
	runAgent2(t, a, fc.srv.URL)
	if _, ok := fc.usageReport(t, 10*time.Second); !ok {
		t.Fatal("the welcome did not resend the unacknowledged report")
	}
	if n, _ := ufState(t, a, "run_uf_future"); n != 2 {
		t.Fatalf("attempts %d after the welcome resend, want 2", n)
	}
	a.resendDueUsageFinals(a.connContext())
	fc.noUsageReport(t, 300*time.Millisecond, "not yet due")
	if n, _ := ufState(t, a, "run_uf_future"); n != 2 {
		t.Fatalf("attempts %d, want 2 (the timer's pass sent nothing)", n)
	}
}
