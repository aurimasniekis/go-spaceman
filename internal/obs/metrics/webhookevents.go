package metrics

import "github.com/prometheus/client_golang/prometheus"

// Stored webhook events (internal/events, ADR-0129). Sources, spaces, subscriptions and projects are never labels.

// WebhookOutcome is what a worker did with one stored event.
type WebhookOutcome string

// Webhook outcomes.
const (
	WebhookDelivered   WebhookOutcome = "delivered"   // handled: an item, a duplicate, or filtered out
	WebhookQuarantined WebhookOutcome = "quarantined" // the subscription could not use it
	WebhookDropped     WebhookOutcome = "dropped"     // the space may not see it (any more)
	WebhookRetried     WebhookOutcome = "retried"     // failed, and tried again later
)

// WebhookExpiry is why a waiting event was given up.
type WebhookExpiry string

// Webhook expiries.
const (
	WebhookExpiredAge          WebhookExpiry = "waited_too_long"
	WebhookExpiredSubscription WebhookExpiry = "subscription_budget"
	WebhookExpiredSpace        WebhookExpiry = "space_budget"
	WebhookExpiredSource       WebhookExpiry = "source_budget"
	WebhookExpiredQuarantine   WebhookExpiry = "quarantine_limit" // an open quarantine entry dropped over a limit
)

// WebhookCleaned is what housekeeping deleted.
type WebhookCleaned string

// Cleaned kinds.
const (
	WebhookCleanedBodies     WebhookCleaned = "bodies"          // bodies no subscription waited for
	WebhookCleanedRows       WebhookCleaned = "rows"            // messages past their retention
	WebhookCleanedOverLimit  WebhookCleaned = "rows_over_limit" // messages over the limit of a source
	WebhookCleanedQuarantine WebhookCleaned = "quarantine"      // quarantine entries, past retention or over a limit
	WebhookCleanedSecrets    WebhookCleaned = "secrets"         // secrets whose overlap ended
)

// WebhookTotal is a running total of the intake.
type WebhookTotal string

// Running totals.
const (
	WebhookTotalBacklog     WebhookTotal = "backlog"
	WebhookTotalStoredBytes WebhookTotal = "stored_bytes"
)

var (
	enumWebhookOutcome = newEnum(WebhookDelivered, WebhookQuarantined, WebhookDropped, WebhookRetried)
	enumWebhookExpiry  = newEnum(WebhookExpiredAge, WebhookExpiredSubscription, WebhookExpiredSpace, WebhookExpiredSource,
		WebhookExpiredQuarantine)
	enumWebhookCleaned = newEnum(WebhookCleanedBodies, WebhookCleanedRows, WebhookCleanedOverLimit, WebhookCleanedQuarantine,
		WebhookCleanedSecrets)
	enumWebhookTotal = newEnum(WebhookTotalBacklog, WebhookTotalStoredBytes)
)

type webhookEventMetrics struct {
	outcomes, expired, cleaned, repairs *prometheus.CounterVec
	waiting, oldest, stored, silent     prometheus.Gauge
}

func newWebhookEventMetrics(f factory) webhookEventMetrics {
	return webhookEventMetrics{
		outcomes: f.counterVec("webhook_deliveries_total", "Stored webhook events handled for a subscription, by outcome.", "outcome"),
		expired:  f.counterVec("webhook_events_expired_total", "Webhook events given up before delivery, by reason.", "reason"),
		cleaned:  f.counterVec("webhook_cleanup_total", "What housekeeping deleted of the webhook intake, by kind.", "kind"),
		repairs:  f.counterVec("webhook_total_repairs_total", "Running totals of the webhook intake found wrong and repaired.", "total"),
		waiting:  f.gauge("webhook_events_waiting", "Webhook events waiting to be delivered, counted once per subscription."),
		oldest:   f.gauge("webhook_oldest_waiting_seconds", "Age of the oldest waiting webhook event (0: none)."),
		stored:   f.gauge("webhook_stored_bytes", "Bytes of the stored webhook event bodies; at 1 GiB the endpoint answers 503."),
		silent:   f.gauge("webhook_silent_sources", "Enabled webhook sources that have had no event for 7 days but had one before."),
	}
}

// WebhookDelivery counts one stored event handled for a subscription.
func (m *Metrics) WebhookDelivery(o WebhookOutcome) {
	if m == nil {
		return
	}
	m.webhookEvents.outcomes.WithLabelValues(enumWebhookOutcome.norm(string(o))).Inc()
}

// WebhookExpired counts waiting events given up.
func (m *Metrics) WebhookExpired(reason WebhookExpiry, n int64) {
	if m == nil {
		return
	}
	m.webhookEvents.expired.WithLabelValues(enumWebhookExpiry.norm(string(reason))).Add(float64(n))
}

// WebhookCleanup counts what housekeeping deleted.
func (m *Metrics) WebhookCleanup(kind WebhookCleaned, n int64) {
	if m == nil || n <= 0 {
		return
	}
	m.webhookEvents.cleaned.WithLabelValues(enumWebhookCleaned.norm(string(kind))).Add(float64(n))
}

// WebhookTotalRepaired counts a repaired running total.
func (m *Metrics) WebhookTotalRepaired(total WebhookTotal) {
	if m == nil {
		return
	}
	m.webhookEvents.repairs.WithLabelValues(enumWebhookTotal.norm(string(total))).Inc()
}

// WebhookState sets the gauges of the intake.
func (m *Metrics) WebhookState(waiting, storedBytes, silentSources int64, oldestSeconds float64) {
	if m == nil {
		return
	}
	m.webhookEvents.waiting.Set(float64(waiting))
	m.webhookEvents.stored.Set(float64(storedBytes))
	m.webhookEvents.silent.Set(float64(silentSources))
	m.webhookEvents.oldest.Set(oldestSeconds)
}
