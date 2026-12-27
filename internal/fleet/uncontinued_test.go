package fleet

import (
	"context"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// newErrorEnv is failEnv whose run-failure hook also stores the message control gets for a run that stays stopped at an
// error, as control does, and that counts how often the deadline loop was woken.
func newErrorEnv(t *testing.T) (*failEnv, *int) {
	t.Helper()
	e, woken := newFailEnv(t), 0
	e.svc.opts.WakeDeadlines = func() { woken++ }
	e.svc.opts.OnRunFailureTx = func(ctx context.Context, tx *store.Tx, ev RunFailureEvent) error {
		e.runFails = append(e.runFails, ev)
		if ev.Why == FailureRetriesExhausted || ev.Why == FailureNeedsPerson {
			return nil // stored under a key of its own
		}
		return tx.Q.InsertMessage(ctx, db.InsertMessageParams{ID: ids.New(ids.Message), SpaceID: ev.Run.SpaceID, FromKind: "system", ToKind: "control",
			Kind: "notification", Subject: "x", DedupKey: RunErrorKey(ev.Run.ID, ev.Run.Turn), CreatedAt: tx.NowMicros()})
	}
	return e, &woken
}

// errorTurn plays a turn of run that stops with an API error the way Claude Code and herdr-core report it: working,
// then status error with the turn counter advanced; the class follows in a report of its own.
func (e *failEnv) errorTurn(run, class string) {
	e.t.Helper()
	t := int(e.rawRun(run).Turn)
	e.freport(run, "working", t, "", true)
	e.clk.Advance(time.Minute)
	e.freport(run, "error", t+1, "", true)
	if class != "" {
		e.freport(run, "error", t+1, class, false)
	}
}

// answer acknowledges the run's newest input command as its node does.
func (e *failEnv) answer(run, result, reason string) {
	e.t.Helper()
	var id string
	if err := e.s.ReadDB().QueryRowContext(e.ctx, `SELECT id FROM node_commands WHERE run_id = ? AND kind = ? AND state IN ('pending', 'sent')
		ORDER BY created_at DESC, id DESC LIMIT 1`, run, proto.CmdInput).Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	b, err := proto.Encode(ids.New(ids.Message), proto.TypeAck, e.clk.Now(), proto.Ack{CommandID: id, Result: result, Reason: reason})
	if err != nil {
		e.t.Fatal(err)
	}
	env, err := proto.Decode(b)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := e.svc.hub.handle(e.ctx, &session{nodeID: "nod_1", seq: 1, minor: proto.MaxMinor}, env); err != nil {
		e.t.Fatal(err)
	}
}

func (e *failEnv) retryDue() int {
	e.t.Helper()
	n, err := e.svc.FailureRetriesDue(e.ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	return n
}

// tellDue runs the job that tells control about runs that stay stopped, and checks that it leaves nothing due behind
// (the deadline loop would spin).
func (e *failEnv) tellDue() int {
	e.t.Helper()
	n, err := e.svc.UncontinuedRunsDue(e.ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	if at, err := e.svc.NextUncontinuedRun(e.ctx); err != nil || !at.IsZero() && !at.After(e.clk.Now()) {
		e.t.Fatalf("still due at %v after the job ran (%v)", at, err)
	}
	return n
}

// ADR-0128, the production incident with a node agent that refuses input at status error: the refused prompt is no
// retry, it is sent again a bounded number of times, and then control is told once. Nothing is told while a prompt is
// due or on its way, and a repeat of the job (a restart of central) tells nothing again.
func TestRefusedRetryIsRepeatedThenTold(t *testing.T) {
	e, woken := newErrorEnv(t)
	e.running("run_w", "worker", 2)
	e.errorTurn("run_w", "server_error")
	if *woken == 0 {
		t.Fatal("a run that stopped at an error didn't wake the deadline loop")
	}
	// Refusals while a restarted agent had not read the screen yet are no failed deliveries: however many there are, the
	// prompt stays due and nobody is told.
	for i := 0; i <= failureRefusedMax; i++ {
		e.clk.Advance(5 * time.Minute)
		if e.retryDue() != 1 {
			t.Fatalf("prompt %d not sent after refusals for an unread screen", i)
		}
		e.answer("run_w", proto.AckRejected, proto.RefusedUnread)
		if r := e.rawRun("run_w"); r.FailureRetries != 0 || !r.FailureAt.Valid {
			t.Fatalf("after unread refusal %d: %d retries, due again %v", i, r.FailureRetries, r.FailureAt.Valid)
		}
		if n := e.tellDue(); n != 0 {
			t.Fatal("told after a refusal for an unread screen")
		}
	}
	for i := 1; i <= failureRefusedMax; i++ {
		if n := e.tellDue(); n != 0 {
			t.Fatalf("told while retry %d was due", i)
		}
		e.clk.Advance(5 * time.Minute)
		if e.retryDue() != 1 {
			t.Fatalf("prompt %d not sent", i)
		}
		e.clk.Advance(time.Hour)
		if n := e.tellDue(); n != 0 {
			t.Fatalf("told while prompt %d was on its way", i)
		}
		if r := e.rawRun("run_w"); r.FailureRetries != 1 {
			t.Fatalf("%d retries with one on its way", r.FailureRetries)
		}
		e.answer("run_w", proto.AckRejected, proto.RefusedBusy)
		if r := e.rawRun("run_w"); r.FailureRetries != 0 || r.FailureAt.Valid != (i < failureRefusedMax) {
			t.Fatalf("after refusal %d: %d retries, due again %v", i, r.FailureRetries, r.FailureAt.Valid)
		}
	}
	if n := e.tellDue(); n != 1 {
		t.Fatalf("told %d after the last refusal, want 1", n)
	}
	ev := e.runFails[0]
	if ev.Why != FailureRetryRefused || ev.Class != "server_error" || ev.Refused != failureRefusedMax || ev.Refusal != proto.RefusedBusy || ev.Retries != 0 {
		t.Fatalf("event %+v", ev)
	}
	e.clk.Advance(24 * time.Hour)
	if e.retryDue() != 0 || e.tellDue() != 0 || len(e.runFails) != 1 || e.retryPrompts("run_w") != 2*failureRefusedMax+1 {
		t.Fatalf("told or retried again: %d events, %d prompts", len(e.runFails), e.retryPrompts("run_w"))
	}
	// Somebody continues the run and it stops again: a new turn gets its retries, and its own message.
	e.errorTurn("run_w", "overloaded")
	e.clk.Advance(5 * time.Minute)
	if e.retryDue() != 1 {
		t.Fatal("the next stopped turn got no prompt")
	}
	e.answer("run_w", proto.AckAccepted, "")
	if e.tellDue() != 0 {
		t.Fatal("told before the typed prompt could start a turn")
	}
	e.clk.Advance(errorSettle)
	if e.tellDue() != 1 || e.runFails[1].Why != FailureRetryNoEffect {
		t.Fatalf("a typed prompt without effect: %+v", e.runFails)
	}
}

// A node that types the prompt again after one refusal: the run gets its full number of retries, and control hears only
// that they ran out, once.
func TestRefusedRetryThenDelivered(t *testing.T) {
	e, _ := newErrorEnv(t)
	e.running("run_w", "worker", 2)
	e.errorTurn("run_w", "overloaded")
	delivered := 0
	for i := range 8 {
		e.clk.Advance(5 * time.Minute)
		if e.retryDue() == 0 {
			break
		}
		if i == 0 {
			e.answer("run_w", proto.AckRejected, proto.RefusedInputUnreachable)
			continue
		}
		e.answer("run_w", proto.AckAccepted, "")
		delivered++
		e.errorTurn("run_w", "overloaded")
	}
	e.clk.Advance(time.Hour)
	if told := e.tellDue(); delivered != failureRetryMax || told != 0 || len(e.runFails) != 1 || e.runFails[0].Why != FailureRetriesExhausted {
		t.Fatalf("%d delivered, %d told, events %+v", delivered, told, e.runFails)
	}
}

// A node that can't tell whether the prompt was delivered answers rejected too, but the prompt may have reached the run:
// it stays counted and is not sent again, and control hears once that no turn started.
func TestUncertainRetryStaysCounted(t *testing.T) {
	e, _ := newErrorEnv(t)
	e.running("run_w", "worker", 2)
	e.errorTurn("run_w", "server_error")
	e.clk.Advance(5 * time.Minute)
	if e.retryDue() != 1 {
		t.Fatal("no prompt")
	}
	e.answer("run_w", proto.AckRejected, proto.RefusedInputUncertain)
	if r := e.rawRun("run_w"); r.FailureRetries != 1 || r.FailureAt.Valid {
		t.Fatalf("after an uncertain send: %d retries, due again %v", r.FailureRetries, r.FailureAt.Valid)
	}
	if e.tellDue() != 0 {
		t.Fatal("told before a typed prompt could start a turn")
	}
	e.clk.Advance(time.Hour)
	if e.retryDue() != 0 {
		t.Fatal("a prompt that may have arrived was sent again")
	}
	if e.tellDue() != 1 || e.runFails[0].Why != FailureRetryNoEffect || e.runFails[0].Refused != 0 {
		t.Fatalf("events %+v", e.runFails)
	}
}

// A refusal that arrives after the run went on takes the prompt off the count and starts nothing.
func TestRefusedRetryAfterTheRunWentOn(t *testing.T) {
	e, _ := newErrorEnv(t)
	e.running("run_w", "worker", 2)
	e.errorTurn("run_w", "overloaded")
	e.clk.Advance(5 * time.Minute)
	e.retryDue()
	e.freport("run_w", "working", 3, "", true)
	e.answer("run_w", proto.AckRejected, proto.RefusedBusy)
	if r := e.rawRun("run_w"); r.FailureRetries != 0 || r.FailureAt.Valid || r.Failure != "" {
		t.Fatalf("run %+v", r)
	}
	e.clk.Advance(time.Hour)
	if e.retryDue() != 0 || e.tellDue() != 0 {
		t.Fatal("a working run was retried or told about")
	}
}

// Whatever the class, control is told once about a run that stays at an error, after a settle time.
func TestUncontinuedRunToldWhateverTheClass(t *testing.T) {
	for _, class := range []string{"", "invalid_request", "model_not_found", "max_output_tokens", "unknown"} {
		t.Run("class "+class, func(t *testing.T) {
			e, _ := newErrorEnv(t)
			e.running("run_w", "worker", 2)
			e.errorTurn("run_w", class)
			if e.tellDue() != 0 {
				t.Fatal("told before the class could arrive")
			}
			e.clk.Advance(errorSettle)
			if e.tellDue() != 1 || e.tellDue() != 0 || len(e.runFails) != 1 || e.runFails[0].Why != FailureNotRetried || e.runFails[0].Class != class {
				t.Fatalf("events %+v", e.runFails)
			}
		})
	}
	t.Run("retries off", func(t *testing.T) {
		e, _ := newErrorEnv(t)
		e.retryAfter = 0
		e.running("run_w", "worker", 2)
		e.errorTurn("run_w", "overloaded")
		e.clk.Advance(errorSettle)
		if e.tellDue() != 1 || e.runFails[0].Why != FailureRetriesOff {
			t.Fatalf("events %+v", e.runFails)
		}
	})
	t.Run("a gateway run refused by its account", func(t *testing.T) {
		e, _ := newErrorEnv(t)
		e.running("run_w", "worker", 2)
		e.exec(`UPDATE runs SET launch_json = '{"gateway":{"kind":"harbor-pilot","project_id":"prj_web"},"prompt":"x"}' WHERE id = 'run_w'`)
		e.errorTurn("run_w", "billing_error")
		e.clk.Advance(errorSettle)
		if len(e.failures) != 0 || e.tellDue() != 1 {
			t.Fatalf("events %+v, account events %+v", e.runFails, e.failures)
		}
	})
}

// Nobody is told about a run something still continues or one already told about.
func TestUncontinuedRunNotTold(t *testing.T) {
	for name, set := range map[string]func(*failEnv){
		"at a usage limit": func(e *failEnv) {
			e.exec(`UPDATE runs SET limit_kind = 'five_hour', limit_since = 1 WHERE id = 'run_w'`)
		},
		"armed switch": func(e *failEnv) {
			e.exec(`INSERT INTO account_switches (id, space_id, instance_id, run_kind, from_run_id, harness, role, from_account_id, to_account_id, cause, limit_kind, state, created_at, updated_at)
				VALUES ('asw_1', 'spc_a', 'ins_x', 'worker', 'run_w', 'claude-code', 'implementor', 'acc_1', 'acc_2', 'account_failure', 'billing_error', 'pending', 0, 0)`)
		},
		"stopping": func(e *failEnv) { e.exec(`UPDATE runs SET desired = 'stopped' WHERE id = 'run_w'`) },
		"ended":    func(e *failEnv) { e.exec(`UPDATE runs SET observed = 'exited' WHERE id = 'run_w'`) },
		"control, idle": func(e *failEnv) { // its watchdog covers an idle one
			e.freport("run_w", "error", 3, "overloaded", false)
			e.clk.Advance(5 * time.Minute)
			if e.retryDue() != 1 { // without a prompt for this turn an idle run is not listed, whatever its kind
				e.t.Fatal("no prompt")
			}
			e.answer("run_w", proto.AckAccepted, "")
			e.exec(`UPDATE runs SET kind = 'control', status = 'done' WHERE id = 'run_w'`)
		},
		"working":     func(e *failEnv) { e.freport("run_w", "working", 3, "", true) },
		"at a dialog": func(e *failEnv) { e.freport("run_w", "blocked", 3, "", true) },
		"needs person": func(e *failEnv) {
			e.freport("run_w", "error", 3, ClassVerificationRequired, false)
			e.runFails = nil // told in the report's transaction
		},
		"told of its account": func(e *failEnv) {
			e.freport("run_w", "error", 3, "billing_error", false)
			e.exec(`DELETE FROM account_switches`)
			e.exec(`UPDATE runs SET desired = 'running' WHERE id = 'run_w'`)
			e.exec(`DELETE FROM limit_waits`)
			e.exec(`INSERT INTO messages (id, space_id, from_kind, to_kind, kind, subject, dedup_key, created_at)
				SELECT 'msg_1', 'spc_a', 'system', 'control', 'notification', 'x', 'account-failure:run_w:billing_error', failure_at FROM runs WHERE id = 'run_w'`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			e, _ := newErrorEnv(t)
			e.running("run_w", "worker", 2)
			e.errorTurn("run_w", "")
			set(e)
			e.clk.Advance(time.Hour)
			if e.tellDue() != 0 || len(e.runFails) != 0 {
				t.Fatalf("told: %+v", e.runFails)
			}
		})
	}
}

// Messages wake a run that stopped at an error: the notifier is kicked once when it stops there.
func TestErrorKicksTheNotifier(t *testing.T) {
	e, _ := newErrorEnv(t)
	kicked := 0
	e.svc.opts.OnRunTakesNotice = func(string) { kicked++ }
	e.running("run_w", "worker", 2)
	e.errorTurn("run_w", "")
	e.freport("run_w", "error", 3, "", true)
	if kicked != 1 {
		t.Fatalf("kicked %d times", kicked)
	}
}

// A run that was stuck before central kept refusals (its retry counted, its prompt under another key) is told about too.
func TestRunStuckBeforeTheUpgradeIsTold(t *testing.T) {
	e, _ := newErrorEnv(t)
	e.running("run_w", "worker", 2)
	e.errorTurn("run_w", "server_error")
	e.exec(`UPDATE runs SET failure_at = NULL, failure_retries = 1 WHERE id = 'run_w'`)
	e.clk.Advance(2 * time.Hour)
	if e.tellDue() != 1 || e.tellDue() != 0 || e.runFails[0].Why != FailureRetryNoEffect || e.runFails[0].Class != "server_error" {
		t.Fatalf("events %+v", e.runFails)
	}
}
