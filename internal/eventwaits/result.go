package eventwaits

import (
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// The result message of a wait (ADR-0123 §6.3). Subject and body carry only fields GitHub constrains or SpaceMan
// generated; free text (workflow names and paths, the agent's note) is truncated and shown in a code span, and links
// are GitHub URLs only (githubURL dropped any other when the fact was read). The event kind's result is a fixed summary,
// never payload text.

// ResultSender is the system sender of wait results (the messages' from_id): with the dedup key ResultDedupKey(id), a
// retried transaction never writes a second result.
const ResultSender = "event-wait"

// ResultDedupKey is the dedup key of a wait's result message.
func ResultDedupKey(waitID string) string { return "event-wait:" + waitID }

// ResultRecipient says where a wait's result goes (§6.2): control's to control (any control run, and it auto-starts
// control); every other run kind's to its agent instance, read by whichever run of it is live next.
func ResultRecipient(w *Wait) (toKind, toID string) {
	if w.RunKind == "control" {
		return "control", ""
	}
	return "instance", w.InstanceID
}

// maxSubject bounds a message subject (messages.Send's rule).
const maxSubject = 200

var stateWords = map[string]string{StateMatched: "matched", StateTimedOut: "timed out", StateUncovered: "uncovered", StateError: "failed",
	StateCancelled: "cancelled"}

// RenderResult builds the subject and Markdown body of a resolved wait's result message.
func RenderResult(w *Wait) (subject, body string) {
	o := w.Outcome
	kind, rest, _ := strings.Cut(w.Label, " ")
	if w.Label == "" {
		kind, rest = w.Kind, w.Repository
	}
	what := kind
	if o.Result != "" && w.State == StateMatched {
		what += " " + enumText(o.Result)
	}
	if rest != "" {
		what += " · " + rest
	}
	subject = truncate(fmt.Sprintf("Wait %s %s: %s", w.ID, stateWords[w.State], what), maxSubject)

	var b strings.Builder
	line := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	line("Outcome: %s", outcomeText(w))
	line("Waited for: %s", waitedFor(w))
	for _, s := range o.Runs {
		line("- %s", seenText(s))
	}
	if o.PullRequest != nil {
		line("- %s", seenText(*o.PullRequest))
	}
	if o.MergeRequest != nil {
		line("- %s", seenText(*o.MergeRequest))
	}
	if e := o.Event; e != nil {
		line("- Subscription %s, subject %s, event %s, received %s", code(e.Subscription), code(e.Subject), code(e.EventID), stamp(e.ReceivedAt))
	}
	if o.Lookback {
		line("Answered at once from what SpaceMan had already received.")
	}
	if len(o.Subscriptions) > 0 {
		line("Subscriptions: %s", Codes(o.Subscriptions))
	}
	for _, f := range o.Failing {
		t := "Not delivering: subscription " + code(f.Subscription)
		if f.Connection != "" {
			t += ", connection " + code(f.Connection)
		}
		if f.State != "" {
			t += ", state " + code(f.State)
		}
		if f.Cause != "" {
			t += ", last error " + code(f.Cause)
		}
		line("%s", t)
	}
	if len(o.Paused) > 0 {
		line("Paused: the space is paused, and %s deliver nothing while it is.", Codes(o.Paused))
	}
	if o.Reason != "" && w.State != StateTimedOut {
		line("Why: %s", o.Reason)
	}
	if w.Note != "" {
		line("Your note: %s", code(w.Note))
	}
	if items := inboxItems(o); len(items) > 0 {
		line("Inbox item: %s", strings.Join(items, ", "))
	}
	line("This wait is closed. Call spaceman_wait_for again to wait for something else.")
	return subject, b.String()
}

func outcomeText(w *Wait) string {
	o := w.Outcome
	switch w.State {
	case StateMatched:
		s := "matched"
		if o.Result != "" {
			s += " — " + enumText(o.Result)
		}
		if o.Expected > 0 {
			s += fmt.Sprintf(" (%d of %d workflows completed)", o.Completed, o.Expected)
		}
		return s
	case StateTimedOut:
		s := "timed out after " + w.Deadline.Sub(w.CreatedAt).Round(time.Minute).String()
		if o.Expected > 0 {
			s += fmt.Sprintf(" — %d of %d completed, none failed", o.Completed, o.Expected)
		}
		if o.Reason != "" {
			s += ". " + o.Reason
		}
		if len(o.Unlisted) > 0 {
			s += " Seen, but not in your list: " + Codes(o.Unlisted) + "."
		}
		return s
	case StateUncovered:
		return "uncovered — no subscription of the space delivers these events any more"
	case StateError:
		return "error — SpaceMan could not evaluate this wait"
	}
	return w.State
}

// waitedFor describes the matcher from its validated fields.
func waitedFor(w *Wait) string {
	m := w.Matcher
	if m.Kind == KindEvent {
		s := "an accepted event on " + code(m.Subject)
		if len(m.Filters) > 0 {
			s += fmt.Sprintf(" passing %d filter(s)", len(m.Filters))
		}
		return s
	}
	parts := []string{m.Kind + " on " + m.Repository}
	if m.MergeRequest != 0 {
		parts = append(parts, "merge request !"+itoa(m.MergeRequest))
	}
	if m.PipelineID != 0 {
		parts = append(parts, "pipeline "+itoa(m.PipelineID))
	}
	if m.Source != "" {
		parts = append(parts, "source "+code(m.Source))
	}
	if m.HeadSHA != "" {
		parts = append(parts, "commit "+m.HeadSHA)
	}
	if m.RunID != 0 {
		parts = append(parts, "run "+itoa(m.RunID))
	}
	if m.PullRequest != 0 {
		parts = append(parts, "pull request #"+itoa(m.PullRequest))
	}
	if len(m.Workflows) > 0 {
		parts = append(parts, "workflows "+Codes(m.Workflows))
	}
	if m.App != "" {
		parts = append(parts, "app "+code(m.App))
	}
	if len(m.Actions) > 0 {
		parts = append(parts, "actions "+strings.Join(m.Actions, ", "))
	}
	if m.Fresh {
		parts = append(parts, "fresh")
	}
	if m.MinAttempt > 0 {
		parts = append(parts, "attempt at least "+itoa(m.MinAttempt))
	}
	return strings.Join(parts, ", ")
}

// seenText is one CI completion, pull request event or review.
func seenText(s Seen) string {
	var t string
	switch s.Kind {
	case KindWorkflowRun:
		t = "workflow " + code(s.Name)
		if s.Path != "" {
			t += " (" + code(s.Path) + ")"
		}
		t += " run " + s.ObjectID
		if s.Attempt > 0 {
			t += fmt.Sprintf(" attempt %d", s.Attempt)
		}
		t += ": " + enumText(s.Conclusion)
	case KindCheckSuite:
		t = "check suite " + s.ObjectID
		if s.Name != "" {
			t += " (" + code(s.Name) + ")"
		}
		t += ": " + enumText(s.Conclusion)
	case KindPullRequest:
		t = "pull request #" + s.ObjectID + ": " + enumText(s.PRState)
	case KindPullRequestReview:
		t = "review " + s.ObjectID + ": " + enumText(s.Conclusion)
	case KindGitLabPipeline:
		t = "pipeline " + s.ObjectID
		if s.Name != "" {
			t += " (" + code(s.Name) + ")"
		}
		t += ": " + enumText(s.Conclusion)
	case KindGitLabMergeRequest:
		t = "merge request !" + s.ObjectID + ": " + enumText(s.PRState)
	default:
		t = s.Kind + " " + s.ObjectID
	}
	if len(s.HeadSHA) >= 7 {
		t += " · commit " + s.HeadSHA[:7]
	}
	if s.HTMLURL != "" {
		t += " — " + s.HTMLURL
	}
	if s.ReceivedAt > 0 {
		t += " · received " + stamp(s.ReceivedAt)
	}
	return t
}

func inboxItems(o Outcome) []string {
	var out []string
	add := func(id string) {
		if id != "" && !contains(out, id) {
			out = append(out, id)
		}
	}
	for _, s := range o.Runs {
		add(s.InboxItemID)
	}
	if o.PullRequest != nil {
		add(o.PullRequest.InboxItemID)
	}
	if o.MergeRequest != nil {
		add(o.MergeRequest.InboxItemID)
	}
	if o.Event != nil {
		add(o.Event.InboxItemID)
	}
	return out
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// githubEnums are the conclusion, pull request and review states GitHub documents. They appear as plain words; a value
// outside them (a payload GitHub did not shape, or a new one) is a one-line code span like any other free text.
var githubEnums = []string{"success", "failure", "neutral", "cancelled", "skipped", "timed_out", "action_required", "stale", "startup_failure", "failed", "canceled",
	"open", "closed", "merged", "approved", "changes_requested", "commented", "dismissed", "pending"}

// enumText shows a state or conclusion copied from a payload: plain when it is one of GitHub's or GitLab's, quoted otherwise.
func enumText(s string) string {
	if s == "" || slices.Contains(githubEnums, s) {
		return orDash(s)
	}
	return code(s)
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func stamp(us int64) string { return time.UnixMicro(us).UTC().Format(time.RFC3339) }

// code shows untrusted text as a code span: one line, at most maxText characters, no backticks to break out of it.
func code(s string) string {
	s = strings.Join(strings.Fields(strings.ReplaceAll(s, "`", "'")), " ")
	return "`" + truncate(s, maxText) + "`"
}

// Codes shows untrusted texts as a list of code spans.
func Codes(l []string) string {
	out := make([]string, len(l))
	for i, s := range l {
		out[i] = code(s)
	}
	return strings.Join(out, ", ")
}

// truncate bounds s to n characters, marking a cut with an ellipsis.
func truncate(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n-1]) + "…"
}
