package metrics

import "github.com/prometheus/client_golang/prometheus"

// Webhook requests (internal/webhooks, ADR-0129). Sources, spaces, projects and addresses are never labels.

// WebhookResult is what became of one request to a webhook endpoint.
type WebhookResult string

// Webhook results.
const (
	// Accepted: the answer is 200.
	WebhookStored      WebhookResult = "stored"
	WebhookRepeat      WebhookResult = "repeat"      // the message was stored before
	WebhookUnsupported WebhookResult = "unsupported" // an authentic event of a type SpaceMan does not handle
	WebhookNoProject   WebhookResult = "no_project"  // an authentic event that names no project
	// Refused before the request was verified.
	WebhookUnknown        WebhookResult = "unknown"         // no source has the hook ID
	WebhookInactive       WebhookResult = "inactive"        // the source is disabled, or its space archived
	WebhookBadMethod      WebhookResult = "bad_method"      // not POST
	WebhookBadType        WebhookResult = "bad_type"        // not application/json
	WebhookBadAddress     WebhookResult = "bad_address"     // outside the source's allowed addresses
	WebhookBadHeaders     WebhookResult = "bad_headers"     // the headers that authenticate are missing or malformed
	WebhookBadTimestamp   WebhookResult = "bad_timestamp"   // the signed time is more than 5 minutes off
	WebhookBadCredentials WebhookResult = "bad_credentials" // no valid signature or token
	WebhookTooLarge       WebhookResult = "too_large"       // a body over the limit (413)
	WebhookBadRead        WebhookResult = "bad_read"        // the body did not arrive, or not in time
	WebhookBadMessageID   WebhookResult = "bad_message_id"  // a message ID outside the accepted form
	// Refused or lost although verified, or not the request's fault.
	WebhookBadBody     WebhookResult = "bad_body"     // not a GitLab event
	WebhookRateLimited WebhookResult = "rate_limited" // over the source's accepted requests per minute (429)
	WebhookBusy        WebhookResult = "busy"         // no place to read or normalise the body in time (503)
	WebhookStoreFull   WebhookResult = "store_full"   // the total of stored events is reached (503)
	WebhookError       WebhookResult = "error"        // a storage or other internal failure
)

var enumWebhookResult = newEnum(WebhookStored, WebhookRepeat, WebhookUnsupported, WebhookNoProject, WebhookUnknown, WebhookInactive,
	WebhookBadMethod, WebhookBadType, WebhookBadAddress, WebhookBadHeaders, WebhookBadTimestamp, WebhookBadCredentials, WebhookTooLarge,
	WebhookBadRead, WebhookBadMessageID, WebhookBadBody, WebhookRateLimited, WebhookBusy, WebhookStoreFull, WebhookError)

func newWebhookRequests(f factory) *prometheus.CounterVec {
	return f.counterVec("webhook_requests_total", "Requests to webhook endpoints by result.", "result")
}

// WebhookRequest counts one request to a webhook endpoint by its result.
func (m *Metrics) WebhookRequest(r WebhookResult) {
	if m == nil {
		return
	}
	m.webhookRequests.WithLabelValues(enumWebhookResult.norm(string(r))).Inc()
}
