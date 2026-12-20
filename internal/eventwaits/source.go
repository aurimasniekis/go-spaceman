package eventwaits

import (
	"context"
	"strings"

	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// SourceIssue is a subscription whose event source was not delivering when a wait resolved: the subscription and
// connection names (both chosen by the space's admins; connections are global and admin-managed), the runtime state and
// a short fixed category of the last error. The raw error text is never kept: it can carry hosts, addresses and ports.
type SourceIssue struct {
	Subscription string `json:"subscription"`
	Connection   string `json:"connection,omitempty"`
	State        string `json:"state,omitempty"`
	Cause        string `json:"cause,omitempty"`
}

// sourceIssue reports a subscription whose source is failing: its runtime state is error or stopped. A running source
// is not listed even when it carries a warning (a dropped core NATS message, a slow consumer), and neither is a
// healthy or unknown one.
func (svc *Service) sourceIssue(ctx context.Context, tx *store.Tx, s db.EventSubscription) (SourceIssue, bool) {
	if svc.o.SourceState == nil || s.Enabled != 1 {
		return SourceIssue{}, false
	}
	state, last := svc.o.SourceState(s.ID)
	if state != "error" && state != "stopped" {
		return SourceIssue{}, false
	}
	is := SourceIssue{Subscription: s.Name, State: state, Cause: errorCategory(last)}
	if c, err := tx.Q.GetEventConnection(ctx, s.ConnectionID); err == nil {
		is.Connection = c.Name
	}
	return is, true
}

// causes maps a last error to a fixed category, first match wins; the order puts the specific before the general. An
// empty error has no category.
var causes = []struct {
	cause string
	words []string
}{
	{"DNS failure", []string{"no such host", "lookup ", "name resolution", "dns"}},
	{"connection refused", []string{"connection refused", "no servers available"}},
	{"TLS", []string{"x509", "tls:", "certificate", "handshake"}},
	{"permission denied", []string{"permissions violation", "permission denied", "forbidden", "denied"}},
	{"authentication", []string{"authorization violation", "authentication", "unauthorized", "invalid credentials", "bad credentials", "user authentication"}},
	{"throttled", []string{"slow consumer", "rate limit", "too many requests", "maximum account", "maximum connections", "maximum subscriptions", "throttl"}},
	{"timeout", []string{"timeout", "timed out", "deadline exceeded"}},
}

// errorCategory returns the category of a raw error text, never the text itself.
func errorCategory(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	l := strings.ToLower(raw)
	for _, c := range causes {
		for _, w := range c.words {
			if strings.Contains(l, w) {
				return c.cause
			}
		}
	}
	return "other"
}
