package proto

import "time"

// MinorUsageLimit is the first minor version that carries usage limits (ADR-0079): a run report may carry the limit the
// node detected in the run's transcript (RunReport.Limit). A node below it never reports a limit, and central ignores a
// limit on a report from a session negotiated below it (RunReport.ForMinor).
const MinorUsageLimit = 12

// MinorAccountUsage is the first minor version that carries account usage data (account-switching plan §3.9): a run
// report may carry the non-limit StopFailure class the node saw (RunReport.Failure) and the source of a limit's reset
// time (RunLimit.Source). A node below it sends neither, and central ignores both on a report from a session negotiated
// below it (RunReport.ForMinor).
const MinorAccountUsage = 13

// Sources of a limit's reset time (RunLimit.Source). The transcript is the default and is sent as empty. The status
// line only ever fills a reset the transcript record lacked; it never opens a limit.
const (
	LimitSourceTranscript = "transcript"
	LimitSourceStatusLine = "statusline"
)

// FailureClasses is the allowlist of RunReport.Failure: Claude Code's StopFailure error values other than rate_limit
// (which the transcript scan owns). Anything else is dropped, never stored as text.
var FailureClasses = []string{"authentication_failed", "oauth_org_not_allowed", "account_on_hold", "verification_required", "billing_error",
	"overloaded", "invalid_request", "model_not_found", "server_error", "unknown", "max_output_tokens", "cloud_credential_error"}

// FailureClass returns f when it is on the allowlist and "" otherwise.
func FailureClass(f string) string {
	for _, v := range FailureClasses {
		if f == v {
			return f
		}
	}
	return ""
}

// Usage-limit kinds (RunLimit.Kind): Claude Code's rateLimitType values, the two gateway cases and unknown (the
// wrap-up path carries no kind). Anything else is reported as unknown.
const (
	LimitFiveHour       = "five_hour"
	LimitSevenDay       = "seven_day"
	LimitSevenDayOpus   = "seven_day_opus"
	LimitSevenDaySonnet = "seven_day_sonnet"
	// LimitSevenDayOverage is Claude Code's seven_day_overage_included (in the binary, not yet seen in a transcript).
	LimitSevenDayOverage = "seven_day_overage_included"
	LimitOverage         = "overage"
	LimitGatewayQuota    = "gateway_quota"
	LimitGatewayBudget   = "gateway_budget"
	LimitUnknown         = "unknown"
)

// LimitKinds is the allowlist of usage-limit kinds, the same as the CHECK on usage_limits.kind (runs.limit_kind has
// none, so a kind added later needs no runs-table rebuild).
var LimitKinds = []string{LimitFiveHour, LimitSevenDay, LimitSevenDayOpus, LimitSevenDaySonnet, LimitSevenDayOverage, LimitOverage,
	LimitGatewayQuota, LimitGatewayBudget, LimitUnknown}

// MaxLimitReset bounds how far a reported reset may be from when the limit was seen, and how long ago that may be: a
// reset outside it is reported as unknown, so a forged transcript record holds an account for at most this long
// (ADR-0079).
const MaxLimitReset = 8 * 24 * time.Hour

// MaxLimitSkew is how far ahead of central's clock a reported since may be and still be kept as the node sent it (a
// node clock running slightly ahead). Clamping it to now instead would store a new since on every repeat.
const MaxLimitSkew = 5 * time.Minute

// LimitKind maps a reported kind onto the allowlist: an unlisted value becomes LimitUnknown.
func LimitKind(k string) string {
	for _, v := range LimitKinds {
		if k == v {
			return k
		}
	}
	return LimitUnknown
}

// RunLimit is a run's usage limit as the node detected it from typed transcript fields (minor ≥ 12). It never carries
// transcript text. Cleared reports that the limit is over (Kind and ResetsAt are then empty): omitempty on
// RunReport.Limit can't express clearing.
type RunLimit struct {
	Kind string `json:"kind,omitempty"`
	// ResetsAt is when the limit resets, in (Since, Since+MaxLimitReset], possibly already past; nil when unknown.
	ResetsAt *time.Time `json:"resets_at,omitempty"`
	// Since is when the node first saw the limit, within [now-MaxLimitReset, now+MaxLimitSkew].
	Since   time.Time `json:"since,omitzero"`
	Cleared bool      `json:"cleared,omitempty"`
	// Source (minor ≥ 13) is where ResetsAt came from: LimitSourceStatusLine when the node filled a reset the transcript
	// record lacked from the status line's rate-limit window; empty otherwise. Never set without a ResetsAt.
	Source string `json:"source,omitempty"`
}

// Normalized returns l as it may be stored or sent, and false when it is not a limit at all (not cleared and no kind).
// Since is bounded to [now-MaxLimitReset, now+MaxLimitSkew] (zero, or further ahead: now). The kind is mapped onto the allowlist. A reset outside
// (Since, Since+MaxLimitReset] becomes unknown; one that already passed but is inside it is kept, so a limit seen
// before a reset is not turned into an open unknown one. A cleared limit carries no kind and no reset.
func (l RunLimit) Normalized(now time.Time) (RunLimit, bool) {
	if !l.Cleared && l.Kind == "" {
		return RunLimit{}, false
	}
	since := l.Since
	switch earliest := now.Add(-MaxLimitReset); {
	case since.IsZero(), since.After(now.Add(MaxLimitSkew)):
		since = now
	case since.Before(earliest):
		since = earliest
	}
	since = since.UTC()
	if l.Cleared {
		return RunLimit{Since: since, Cleared: true}, true
	}
	out := RunLimit{Kind: LimitKind(l.Kind), Since: since}
	if r := l.ResetsAt; r != nil && r.After(since) && !r.After(since.Add(MaxLimitReset)) {
		v := r.UTC()
		out.ResetsAt = &v
		if l.Source == LimitSourceStatusLine {
			out.Source = LimitSourceStatusLine
		}
	}
	return out, true
}

// ForMinor returns the report as a session negotiated at minor may carry it: below MinorUsageLimit it has no limit,
// below MinorAccountUsage no failure class and no limit source, and below MinorInquiry no settings check. The node applies it before sending, central on
// receipt. The receiver (and the limit it points to) is never changed.
func (r RunReport) ForMinor(minor int) RunReport {
	if minor < MinorInquiry {
		r.InquirySettings = ""
	}
	if minor < MinorUsageLimit {
		r.Limit = nil
	}
	if minor < MinorAccountUsage {
		r.Failure, r.FailureCleared = "", false
		// A reset the status line filled is dropped with its source: the limit is what the transcript alone gave.
		if r.Limit != nil && r.Limit.Source != "" {
			l := *r.Limit
			if l.Source == LimitSourceStatusLine {
				l.ResetsAt = nil
			}
			l.Source = ""
			r.Limit = &l
		}
	}
	return r
}
