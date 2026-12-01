package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// Acknowledged final usage reports (ADR-0113). A run's final usage report is journaled before it is sent and sent again
// until central answers it with usage.ack (minor ≥ 18): after every welcome, and while the connection stays up on a
// backoff (usageResendMin doubling up to usageResendMax), which covers a frame lost on a live connection and a report
// whose transaction failed at central. The stored report is what is resent, so a resend does not depend on the transcript
// still being there. A central below minor 18 never answers: the report is sent fire-and-forget, as before, and marked
// acknowledged at once, so it does not hold the run in the journal. A run that ends while disconnected stays journaled
// unacknowledged and the next welcome decides.

var (
	// usageResendMin is the first resend delay of an unacknowledged final report; it doubles up to usageResendMax.
	usageResendMin = time.Minute
	usageResendMax = 30 * time.Minute
	// usageFinalMaxAge is how long an unacknowledged final report holds its run; an older one is dropped.
	usageFinalMaxAge = 30 * 24 * time.Hour
)

// usageResendDelay is the wait after the attempts-th send.
func usageResendDelay(attempts int) time.Duration {
	d := usageResendMin
	for i := 1; i < attempts && d < usageResendMax; i++ {
		d *= 2
	}
	return min(d, usageResendMax)
}

// usageFinalRow is a journaled final usage report.
type usageFinalRow struct {
	RunID    string
	Report   proto.UsageReport
	Attempts int
	NextAt   int64
	Acked    bool
}

// journalUsageFinal stores a run's final report unless one is already stored (the first final report of a run wins)
// and returns the stored row.
func (j *Journal) journalUsageFinal(ctx context.Context, rep proto.UsageReport, now time.Time) (usageFinalRow, error) {
	b, err := json.Marshal(rep)
	if err != nil {
		return usageFinalRow{}, err
	}
	if err := j.s.W().TxNamed(ctx, "journal.usage_final", func(tx *store.Tx) error {
		_, err := tx.SQL.ExecContext(ctx, `INSERT INTO usage_finals (run_id, report_json, attempts, next_at, acked, created_at, updated_at)
			VALUES (?, ?, 0, ?, 0, ?, ?) ON CONFLICT (run_id) DO NOTHING`, rep.RunID, string(b), now.UnixMicro(), now.UnixMicro(), now.UnixMicro())
		return err
	}); err != nil {
		return usageFinalRow{}, err
	}
	row, found, err := j.usageFinal(ctx, rep.RunID)
	if err == nil && !found {
		err = sql.ErrNoRows
	}
	return row, err
}

const usageFinalCols = `run_id, report_json, attempts, next_at, acked`

func scanUsageFinal(sc interface{ Scan(...any) error }) (usageFinalRow, error) {
	var r usageFinalRow
	var js string
	var acked int
	if err := sc.Scan(&r.RunID, &js, &r.Attempts, &r.NextAt, &acked); err != nil {
		return r, err
	}
	r.Acked = acked == 1
	return r, json.Unmarshal([]byte(js), &r.Report)
}

func (j *Journal) usageFinal(ctx context.Context, runID string) (usageFinalRow, bool, error) {
	r, err := scanUsageFinal(j.s.ReadDB().QueryRowContext(ctx, `SELECT `+usageFinalCols+` FROM usage_finals WHERE run_id = ?`, runID))
	if errors.Is(err, sql.ErrNoRows) {
		return r, false, nil
	}
	return r, err == nil, err
}

// UsageFinalState is the journaled final usage report of a run as far as delivery goes (diagnostics and tests): how
// often it was sent and whether central acknowledged it. found is false when none is journaled.
func (j *Journal) UsageFinalState(ctx context.Context, runID string) (attempts int, acked, found bool, err error) {
	r, found, err := j.usageFinal(ctx, runID)
	return r.Attempts, r.Acked, found, err
}

// unackedUsageFinals lists the final reports central has not acknowledged, the earliest due first.
func (j *Journal) unackedUsageFinals(ctx context.Context) ([]usageFinalRow, error) {
	rows, err := j.s.ReadDB().QueryContext(ctx, `SELECT `+usageFinalCols+` FROM usage_finals WHERE acked = 0 ORDER BY next_at, run_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []usageFinalRow
	for rows.Next() {
		r, err := scanUsageFinal(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// usageFinalSent records a send: the attempts so far and when the next resend is due.
func (j *Journal) usageFinalSent(ctx context.Context, runID string, attempts int, next, now time.Time) error {
	return j.s.W().TxNamed(ctx, "journal.usage_final_sent", func(tx *store.Tx) error {
		_, err := tx.SQL.ExecContext(ctx, `UPDATE usage_finals SET attempts = ?, next_at = ?, updated_at = ? WHERE run_id = ? AND acked = 0`,
			attempts, next.UnixMicro(), now.UnixMicro(), runID)
		return err
	})
}

// ackUsageFinal marks a run's final report acknowledged and reports whether it was waiting for that.
func (j *Journal) ackUsageFinal(ctx context.Context, runID string, now time.Time) (bool, error) {
	var n int64
	err := j.s.W().TxNamed(ctx, "journal.usage_final_ack", func(tx *store.Tx) error {
		res, err := tx.SQL.ExecContext(ctx, `UPDATE usage_finals SET acked = 1, updated_at = ? WHERE run_id = ? AND acked = 0`, now.UnixMicro(), runID)
		if err != nil {
			return err
		}
		n, err = res.RowsAffected()
		return err
	})
	return n > 0, err
}

// dropStaleUsageFinals deletes the unacknowledged final reports journaled before cutoff and returns how many.
func (j *Journal) dropStaleUsageFinals(ctx context.Context, cutoff time.Time) (int64, error) {
	var n int64
	err := j.s.W().TxNamed(ctx, "journal.usage_final_drop", func(tx *store.Tx) error {
		res, err := tx.SQL.ExecContext(ctx, `DELETE FROM usage_finals WHERE acked = 0 AND created_at < ?`, cutoff.UnixMicro())
		if err != nil {
			return err
		}
		n, err = res.RowsAffected()
		return err
	})
	return n, err
}

// connContext is the current connection's context (ended when it closes); an ended one before the first connection.
func (a *Agent) connContext() context.Context {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.connCtx == nil {
		return endedCtx
	}
	return a.connCtx
}

var endedCtx = func() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}()

// connMinor is whether a connection is up and the minor it negotiated.
func (a *Agent) connMinor() (bool, int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.connected, a.minor
}

// sendUsageFinal sends a journaled, unacknowledged final report as the connection allows: not at all while
// disconnected (the next welcome decides); fire-and-forget to a central below minor 18, which marks it acknowledged at
// once; otherwise as an attempt that waits for usage.ack, with the next resend due after the backoff.
func (a *Agent) sendUsageFinal(ctx context.Context, row usageFinalRow) {
	connected, minor := a.connMinor()
	if !connected {
		return
	}
	if minor < proto.MinorUsageAck {
		if minor >= proto.MinorMemory {
			_ = a.send(ctx, proto.TypeUsage, row.Report)
		}
		// This central never answers: the report must not hold the run for an ack that cannot come.
		if _, err := a.j.ackUsageFinal(ctx, row.RunID, a.now()); err != nil {
			a.log.Warn("final usage report not marked sent", slog.String(obs.FieldRunID, row.RunID), obs.Err(err))
		}
		return
	}
	now := a.now()
	attempts := row.Attempts + 1
	if err := a.j.usageFinalSent(ctx, row.RunID, attempts, now.Add(usageResendDelay(attempts)), now); err != nil {
		a.log.Warn("final usage report not journaled as sent", slog.String(obs.FieldRunID, row.RunID), obs.Err(err))
	}
	_ = a.send(ctx, proto.TypeUsage, row.Report)
}

// resendUsageFinals sends every final report central has not acknowledged (after a welcome), then arms the resend timer.
func (a *Agent) resendUsageFinals(ctx context.Context) {
	rows, err := a.j.unackedUsageFinals(ctx)
	if err != nil {
		return
	}
	for _, r := range rows {
		if ctx.Err() != nil {
			return
		}
		a.sendUsageFinal(ctx, r)
	}
	a.armUsageResend(ctx)
}

// resendDueUsageFinals sends the unacknowledged final reports whose resend is due, then arms the timer again. ctx is
// the connection's: once it ended, nothing is sent (the next welcome resends).
func (a *Agent) resendDueUsageFinals(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	rows, err := a.j.unackedUsageFinals(ctx)
	if err != nil {
		return
	}
	now := a.now().UnixMicro()
	for _, r := range rows {
		if r.NextAt <= now && ctx.Err() == nil {
			a.sendUsageFinal(ctx, r)
		}
	}
	a.armUsageResend(ctx)
}

// armUsageResend sets the agent's one resend timer to the earliest due unacknowledged final report, while the
// connection ctx belongs to is up at minor ≥ 18. A ctx of an ended connection changes nothing (the timer is the newer
// connection's, or was stopped when that connection ended).
func (a *Agent) armUsageResend(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	a.usageResendMu.Lock()
	defer a.usageResendMu.Unlock()
	if a.usageResend != nil {
		a.usageResend.Stop()
		a.usageResend = nil
	}
	if connected, minor := a.connMinor(); !connected || minor < proto.MinorUsageAck {
		return
	}
	rows, err := a.j.unackedUsageFinals(ctx)
	if err != nil || len(rows) == 0 {
		return
	}
	wait := time.Duration(rows[0].NextAt-a.now().UnixMicro()) * time.Microsecond
	if wait <= 0 {
		// Already due after a send: the journal write of its backoff failed. Wait the minimum instead of sending in a loop.
		wait = usageResendMin
	}
	a.usageResend = time.AfterFunc(wait, func() { a.track(func() { a.resendDueUsageFinals(ctx) }) })
}

// stopUsageResend stops the resend timer (the connection ended; the next welcome restarts it).
func (a *Agent) stopUsageResend() {
	a.usageResendMu.Lock()
	defer a.usageResendMu.Unlock()
	if a.usageResend != nil {
		a.usageResend.Stop()
		a.usageResend = nil
	}
}

// usageAcked handles central's usage.ack: the final report it answers is not sent again. An ack for a run without an
// unacknowledged report is ignored.
func (a *Agent) usageAcked(ctx context.Context, ack proto.UsageAck) {
	ok, err := a.j.ackUsageFinal(ctx, ack.RunID, a.now())
	if err != nil || !ok {
		return
	}
	if ack.Error != "" {
		a.log.Warn("central refused the final usage report", slog.String(obs.FieldRunID, ack.RunID), slog.String("reason", ack.Error))
	}
}

// pruneUsageFinals drops the final reports central has not acknowledged within usageFinalMaxAge, with one warning, so a
// node that can never reach central does not keep them (and their runs) for ever.
func (a *Agent) pruneUsageFinals(ctx context.Context) {
	n, err := a.j.dropStaleUsageFinals(ctx, a.now().Add(-usageFinalMaxAge))
	if err != nil {
		a.log.Warn("journal prune: final usage reports", obs.Err(err))
		return
	}
	if n > 0 {
		a.log.Warn("final usage reports central never acknowledged were dropped", slog.Int64("reports", n), slog.Duration("after", usageFinalMaxAge))
	}
}
