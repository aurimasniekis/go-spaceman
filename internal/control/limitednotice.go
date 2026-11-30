package control

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/human"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
)

const (
	// limitedResetGrace mirrors the fleet's grace after a known reset (limitRunResetGrace), when it parks a run that is
	// still limited; limitedNoticeMargin is the extra time the watchdog gives that park before it tells people.
	limitedResetGrace   = 10 * time.Minute
	limitedNoticeMargin = 5 * time.Minute
)

// LimitedPastResetDedup is the dedup key of the notice that a control run stays limited past its reset: one human
// action per run and limit window (the dedup holds across passes, so no memory is kept) (the time the node first saw the limit), so a restart of central raises nothing twice.
func LimitedPastResetDedup(runID string, since time.Time) string {
	return fmt.Sprintf("control-limited:%s:%d", runID, since.UnixMicro())
}

// limitedPastReset reports whether a control run's open limit has a known reset that passed by the grace and the
// margin: the run idles at its limit, which the watchdog's own guard ignores and nothing else reports.
func limitedPastReset(c *fleet.Run, now time.Time) bool {
	l := c.Limit
	return l != nil && l.ResetsAt != nil && !l.ResetsAt.Add(limitedResetGrace+limitedNoticeMargin).After(now)
}

// checkLimited tells the space's people once per episode that its live control run is still limited well after the
// limit's known reset. It does nothing for a run with a park, wait or armed switch (they bring it back), for a limit
// with no known reset, or for one that has not passed the grace. It runs whether or not the watchdog's nudges are on.
func (w *Watchdog) checkLimited(ctx context.Context, spaceID string) {
	sv := w.sv
	last, err := sv.fl.LatestControlRun(ctx, spaceID)
	if err != nil || last.Desired != "running" || last.Observed != "running" {
		return
	}
	c, err := sv.fl.GetRun(ctx, last.ID)
	if err != nil {
		sv.log.Warn("watchdog: read limited control", slog.String("space.id", spaceID), obs.Err(err))
		return
	}
	now := sv.clock.Now()
	if !limitedPastReset(c, now) {
		return
	}
	key := LimitedPastResetDedup(c.ID, c.Limit.Since)
	if scheduled, err := sv.fl.LimitScheduled(ctx, c); err != nil || scheduled {
		if err != nil {
			sv.log.Warn("watchdog: read limited control", slog.String("space.id", spaceID), obs.Err(err))
		}
		return
	}
	sp, err := sv.fl.GetSpace(ctx, spaceID)
	if err != nil {
		return
	}
	account := "the gateway"
	if ref := c.Launch.AccountRef; ref != "" && c.Launch.Gateway == nil {
		name, err := sv.fl.AccountName(ctx, ref)
		if err != nil {
			name = ref
		}
		account = fmt.Sprintf("account %q", name)
	}
	title := fmt.Sprintf("Control is still at its usage limit in %s", sp.Name)
	body := fmt.Sprintf("In %s, the control run on %s is still at its %s usage limit %s after the limit was due to reset (%s). "+
		"Control is idle, so the space's work waits on it, and nothing is scheduled to bring it back: no park, wait or account switch. "+
		"Open control's terminal and continue it, or stop it and start control again (on another account if the limit is still open).\n\n"+
		"You get one such notice per limit window.",
		sp.Name, account, limitKind(c.Limit.Kind), approxDuration(now.Sub(*c.Limit.ResetsAt)), c.Limit.ResetsAt.UTC().Format(time.RFC3339))
	_, _, err = sv.human.Create(ctx, audit.System, spaceID, human.CreateInput{Type: human.TypeMessage, Priority: "high",
		Title: title, Body: body, Request: []byte(`{"requires_ack":false}`),
		Requester:     human.Requester{Kind: "system", Label: "Control watchdog"},
		CorrelationID: c.ID, DedupKey: key, Internal: true})
	switch apperr.CodeOf(err) {
	case "":
	case apperr.CodeRateLimited, apperr.CodePrecondition:
		sv.log.Info("watchdog: limited-control notice deferred", slog.String(obs.FieldRunID, c.ID), obs.Err(err))
	default:
		sv.log.Warn("watchdog: limited-control notice", slog.String(obs.FieldRunID, c.ID), obs.Err(err))
	}
}

// limitKind is a limit kind in words for the notice.
func limitKind(kind string) string {
	switch kind {
	case "five_hour":
		return "5-hour"
	case "seven_day":
		return "weekly"
	case "seven_day_opus":
		return "weekly Opus"
	case "seven_day_sonnet":
		return "weekly Sonnet"
	case "seven_day_overage_included":
		return "weekly overage"
	case "overage":
		return "overage"
	case "gateway_quota", "gateway_budget":
		return "gateway"
	}
	return "unknown-kind"
}
