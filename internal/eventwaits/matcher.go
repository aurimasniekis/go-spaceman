package eventwaits

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/aurimasniekis/go-pulse/pkg/pulse/envelope"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/events/template"
)

// KindEvent is the generic matcher: the first accepted event on a subject whose data passes the agent's filters.
const KindEvent = "event"

// Bounds of a matcher (ADR-0123 §3.1).
const (
	MaxWorkflows = 10
	MaxFilters   = 10
	MaxNote      = 500
	maxEntry     = 200
)

// Pull request and review actions a wait may name.
var (
	prActions     = []string{"closed", "merged", "ready_for_review", "reopened", "synchronize"}
	reviewActions = []string{"approved", "changes_requested", "commented"}
	// terminalPR are the pull request actions the lookback answers (§5.3, decision C).
	terminalPR = []string{"closed", "merged"}
)

var (
	reRepository = regexp.MustCompile("^" + template.GitHubRepositoryPattern + "$")
	reSHA        = regexp.MustCompile("^[0-9a-f]{40}$")
	reApp        = regexp.MustCompile("^[a-z0-9][a-z0-9-]{0,99}$")
	rePath       = regexp.MustCompile(`^data(\.[A-Za-z0-9_-]+)+$`)

	reSHA256        = regexp.MustCompile("^[0-9a-f]{64}$")
	reSourceKey     = regexp.MustCompile("^" + template.GitLabSourceKeyPattern + "$")
	reGitLabProject = regexp.MustCompile("^" + template.GitLabProjectPattern + "$")
)

// Matcher is what a wait waits for (ADR-0123 §3.1). Its normalized JSON is stored, and its hash makes a repeated call
// from the same instance return the open wait it already has.
type Matcher struct {
	Kind        string `json:"kind"`
	Repository  string `json:"repository,omitempty"`
	HeadSHA     string `json:"head_sha,omitempty"`
	PullRequest int64  `json:"pull_request,omitempty"`
	// MergeRequest (a merge request's number in its project) and PipelineID are for the GitLab kinds.
	MergeRequest int64 `json:"merge_request,omitempty"`
	PipelineID   int64 `json:"pipeline_id,omitempty"`
	// Source is the key of the webhook source (GitLab kinds): events of another source never count. Create fills it in
	// when one source delivers the project to the space.
	Source     string            `json:"source,omitempty"`
	RunID      int64             `json:"run_id,omitempty"`
	Workflows  []string          `json:"workflows,omitempty"`
	App        string            `json:"app,omitempty"`
	Actions    []string          `json:"actions,omitempty"`
	Subject    string            `json:"subject,omitempty"`
	Filters    []template.Filter `json:"filters,omitempty"`
	Fresh      bool              `json:"fresh,omitempty"`
	MinAttempt int64             `json:"min_attempt,omitempty"`
}

func ci(kind string) bool { return kind == KindWorkflowRun || kind == KindCheckSuite }

// pinned reports whether the matcher names an immutable thing (a commit or a run) and so may be answered from the facts
// SpaceMan already holds.
func (m *Matcher) pinned() bool {
	return (ci(m.Kind) && (m.HeadSHA != "" || m.RunID != 0)) || (m.Kind == KindGitLabPipeline && (m.HeadSHA != "" || m.PipelineID != 0))
}

// lookback reports whether the wait is first checked against the facts in its creating transaction (§5.3): pinned CI
// matchers and pull request waits for a terminal state, never with fresh.
func (m *Matcher) lookback() bool {
	if m.Fresh {
		return false
	}
	if m.Kind == KindPullRequest || m.Kind == KindGitLabMergeRequest {
		return slices.ContainsFunc(m.Actions, func(a string) bool { return slices.Contains(terminalPR, a) })
	}
	return m.pinned()
}

// forwardOnly reports whether only events first received after the wait was created count (§5.3): every matcher that
// is not pinned, and a check suite wait with fresh (a check suite has no attempt, so fresh cuts by receive time).
func (m *Matcher) forwardOnly() bool {
	if m.Kind == KindCheckSuite && m.Fresh {
		return true
	}
	return !m.pinned()
}

// normalize validates the matcher and puts it in its canonical form (lower-case repository and commit, sorted actions).
func (m *Matcher) normalize() error {
	v := &apperr.Validation{}
	m.Kind = strings.TrimSpace(m.Kind)
	m.Repository = strings.ToLower(strings.TrimSpace(m.Repository))
	m.HeadSHA = strings.ToLower(strings.TrimSpace(m.HeadSHA))
	switch m.Kind {
	case KindWorkflowRun, KindCheckSuite, KindPullRequest, KindPullRequestReview:
		if !reRepository.MatchString(m.Repository) {
			v.Add("repository", "must be owner/name")
		}
		if m.Subject != "" || len(m.Filters) > 0 {
			v.Add("subject", "subject and filters are only for kind event")
		}
		if m.MergeRequest != 0 || m.PipelineID != 0 || m.Source != "" {
			v.Add("kind", "merge_request, pipeline_id and source are for the GitLab kinds only")
		}
	case KindGitLabPipeline, KindGitLabMergeRequest:
		m.normalizeGitLab(v)
	case KindEvent:
		if m.Repository != "" {
			v.Add("repository", "is not used with kind event; filter on data.repository.full_name instead")
		}
		m.normalizeEvent(v)
	default:
		v.Add("kind", "must be workflow_run, check_suite, pull_request, pull_request_review, gitlab_pipeline, gitlab_merge_request or event")
		return v.Err()
	}
	switch {
	case ci(m.Kind):
		m.normalizeCI(v)
	case m.Kind == KindPullRequest || m.Kind == KindPullRequestReview:
		m.normalizePR(v)
	}
	return v.Err()
}

func (m *Matcher) normalizeCI(v *apperr.Validation) {
	keys := 0
	for _, set := range []bool{m.HeadSHA != "", m.PullRequest != 0, m.RunID != 0} {
		if set {
			keys++
		}
	}
	if keys != 1 {
		v.Add("head_sha", "exactly one of head_sha, pull_request and run_id is required")
	}
	if m.HeadSHA != "" && !reSHA.MatchString(m.HeadSHA) {
		v.Add("head_sha", "must be a full 40-character commit SHA")
	}
	if m.PullRequest < 0 {
		v.Add("pull_request", "must be a positive number")
	}
	if m.RunID < 0 || (m.RunID != 0 && m.Kind != KindWorkflowRun) {
		v.Add("run_id", "is a positive workflow run ID, for kind workflow_run only")
	}
	if len(m.Workflows) > 0 && m.Kind != KindWorkflowRun {
		v.Add("workflows", "are for kind workflow_run only")
	}
	if len(m.Workflows) > 0 && m.RunID != 0 {
		v.Add("workflows", "cannot be combined with run_id, which names one run")
	}
	if len(m.Workflows) > MaxWorkflows {
		v.Add("workflows", "at most %d entries", MaxWorkflows)
	}
	seen := map[string]bool{}
	var wf []string
	for _, w := range m.Workflows {
		w = strings.TrimSpace(w)
		if w == "" || len(w) > maxEntry || !utf8.ValidString(w) || strings.ContainsAny(w, "\x00\n\r") {
			v.Add("workflows", "an entry is a workflow file path or name of at most %d characters", maxEntry)
			continue
		}
		if !seen[w] {
			seen[w] = true
			wf = append(wf, w)
		}
	}
	m.Workflows = wf
	if m.App != "" && (m.Kind != KindCheckSuite || !reApp.MatchString(m.App)) {
		v.Add("app", "is a GitHub App slug (e.g. github-actions), for kind check_suite only")
	}
	if m.MinAttempt < 0 || (m.MinAttempt != 0 && m.RunID == 0) {
		v.Add("min_attempt", "is a positive attempt number, with run_id only")
	}
	if m.MinAttempt != 0 && m.Fresh {
		v.Add("fresh", "use either fresh or min_attempt")
	}
	if len(m.Actions) > 0 {
		v.Add("actions", "are for the pull request kinds only")
	}
}

func (m *Matcher) normalizePR(v *apperr.Validation) {
	if m.PullRequest <= 0 {
		v.Add("pull_request", "the pull request number is required")
	}
	if m.HeadSHA != "" || m.RunID != 0 || len(m.Workflows) > 0 || m.App != "" || m.Fresh || m.MinAttempt != 0 {
		v.Add("kind", "head_sha, run_id, workflows, app, fresh and min_attempt are for the CI kinds only")
	}
	allowed := prActions
	if m.Kind == KindPullRequestReview {
		allowed = reviewActions
	}
	var acts []string
	for _, a := range m.Actions {
		a = strings.TrimSpace(a)
		if !slices.Contains(allowed, a) {
			v.Add("actions", "must be among %s", strings.Join(allowed, ", "))
			continue
		}
		if !slices.Contains(acts, a) {
			acts = append(acts, a)
		}
	}
	slices.Sort(acts)
	m.Actions = acts
	if m.Kind == KindPullRequest && len(acts) == 0 {
		v.Add("actions", "name at least one of %s", strings.Join(prActions, ", "))
	}
}

func (m *Matcher) normalizeEvent(v *apperr.Validation) {
	m.Subject = strings.TrimSpace(m.Subject)
	if m.HeadSHA != "" || m.PullRequest != 0 || m.MergeRequest != 0 || m.PipelineID != 0 || m.Source != "" || m.RunID != 0 || len(m.Workflows) > 0 || m.App != "" || len(m.Actions) > 0 || m.Fresh || m.MinAttempt != 0 {
		v.Add("kind", "kind event takes subject and filters only")
	}
	if err := envelope.ValidateFilter(m.Subject); err != nil || !strings.HasPrefix(m.Subject, "evt.") {
		v.Add("subject", "must be a Pulse subject under evt.")
	} else if own(m.Subject) {
		v.Add("subject", "SpaceMan's own events (evt.spaceman.>) cannot be waited for")
	}
	if len(m.Filters) > MaxFilters {
		v.Add("filters", "at most %d filters", MaxFilters)
	}
	for i := range m.Filters {
		f := &m.Filters[i]
		if f.IfSet != "" || f.UnlessSet != "" {
			v.Add("filters", "if_set and unless_set are not used here")
		}
		if !rePath.MatchString(f.Path) || len(f.Path) > 256 {
			v.Add("filters", "a path is data.… (letters, digits, _ and -)")
		}
		switch f.Op {
		case "eq", "ne", "prefix", "exists", "absent":
		case "in":
			if len(f.Values) == 0 || len(f.Values) > 50 {
				v.Add("filters", "in needs 1 to 50 values")
			}
		default:
			v.Add("filters", "op must be eq, ne, in, exists, absent or prefix")
		}
		for _, s := range append([]string{f.Value}, f.Values...) {
			if len(s) > 500 || strings.Contains(s, "{{") {
				v.Add("filters", "values are literal text of at most 500 characters")
			}
		}
	}
}

// own reports whether a subject filter can match SpaceMan's own events (evt.spaceman.…): its second token is spaceman or
// a wildcard.
func own(subject string) bool {
	p := strings.Split(subject, ".")
	return len(p) < 2 || p[1] == "spaceman" || p[1] == "*" || p[1] == ">"
}

// hash is the matcher's identity for the same-matcher index (normalized JSON).
func (m *Matcher) hash() string {
	b, _ := json.Marshal(m)
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// subjects are the subjects the matcher needs a subscription to deliver; the account token is a wildcard, since the
// account key is not tied to a repository anywhere in SpaceMan.
func (m *Matcher) subjects() []string {
	if gitlabKind(m.Kind) {
		return m.gitlabSubjects()
	}
	const base = "evt.github.*.webhook."
	switch m.Kind {
	case KindWorkflowRun:
		return []string{base + "workflow_run.completed"}
	case KindCheckSuite:
		return []string{base + "check_suite.completed"}
	case KindPullRequestReview:
		return []string{base + "pull_request_review.submitted"}
	case KindPullRequest:
		var out []string
		for _, a := range m.Actions {
			if a == "merged" {
				a = "closed"
			}
			if s := base + "pull_request." + a; !slices.Contains(out, s) {
				out = append(out, s)
			}
		}
		return out
	}
	return []string{m.Subject}
}

// intersect reports whether some subject matches both NATS filters (* is one token, a final > one or more).
func intersect(a, b string) bool {
	x, y := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; ; i++ {
		switch {
		case i < len(x) && x[i] == ">":
			return len(y) > i
		case i < len(y) && y[i] == ">":
			return len(x) > i
		case i == len(x) || i == len(y):
			return len(x) == len(y)
		case x[i] != "*" && y[i] != "*" && x[i] != y[i]:
			return false
		}
	}
}

// SubjectMatches reports whether a concrete subject matches a NATS filter.
func SubjectMatches(filter, subject string) bool {
	return !strings.ContainsAny(subject, "*>") && intersect(filter, subject)
}

// label is a short description from constrained fields only ("workflow_run owner/repo@1a2b3c4").
func (m *Matcher) label() string {
	if gitlabKind(m.Kind) {
		return m.gitlabLabel()
	}
	switch {
	case m.Kind == KindEvent:
		return "event " + m.Subject
	case m.HeadSHA != "":
		return m.Kind + " " + m.Repository + "@" + m.HeadSHA[:7]
	case m.RunID != 0:
		return m.Kind + " " + m.Repository + " run " + itoa(m.RunID)
	}
	return m.Kind + " " + m.Repository + "#" + itoa(m.PullRequest)
}
