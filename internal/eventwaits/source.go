package eventwaits

import (
	"context"
	"regexp"
	"strings"

	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// SourceIssue is a subscription whose event source was not delivering when a wait resolved: the subscription and
// connection names (both chosen by the space's operators), the runtime state and the last error, redacted.
type SourceIssue struct {
	Subscription string `json:"subscription"`
	Connection   string `json:"connection,omitempty"`
	State        string `json:"state,omitempty"`
	Error        string `json:"error,omitempty"`
}

// sourceIssue reports a subscription whose source is failing: its state is error or stopped, or it has a last error. A
// healthy (running, no error) or unknown source yields nothing.
func (svc *Service) sourceIssue(ctx context.Context, tx *store.Tx, s db.EventSubscription) (SourceIssue, bool) {
	if svc.o.SourceState == nil || s.Enabled != 1 {
		return SourceIssue{}, false
	}
	state, last := svc.o.SourceState(s.ID)
	if last == "" && state != "error" && state != "stopped" {
		return SourceIssue{}, false
	}
	is := SourceIssue{Subscription: s.Name, State: state, Error: redact(last)}
	if c, err := tx.Q.GetEventConnection(ctx, s.ConnectionID); err == nil {
		is.Connection = c.Name
	}
	return is, true
}

var urlLike = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://\S*`)

// redact drops what an error text may carry about the infrastructure: URLs (server addresses, credentials in them). The
// result is one line, truncated where shown.
func redact(s string) string {
	return strings.Join(strings.Fields(urlLike.ReplaceAllString(s, "<url>")), " ")
}
