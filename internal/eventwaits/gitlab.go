package eventwaits

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/events/template"
)

// The GitLab kinds that have facts (ADR-0129 and ADR-0123). Their events are those of a webhook source, in the form
// internal/webhooks/gitlab makes of them and as far as the space's grant lets it see them.
const (
	KindGitLabPipeline     = "gitlab_pipeline"
	KindGitLabMergeRequest = "gitlab_merge_request"
)

// The merge request actions a wait may name; the lookback answers the terminal ones (terminalPR).
var gitlabMRActions = []string{"approved", "closed", "merged", "new_commits"}

// childPipeline is the source of a child pipeline, which finishes before the pipeline that started it: a wait for a
// commit or a merge request does not count it.
const childPipeline = "parent_pipeline"

// sourceOf is the key of the webhook source an event came from, part of the key of facts, coverage and matching; empty for
// an event that came over Pulse.
func sourceOf(subject string) string {
	if !strings.HasPrefix(subject, "evt.gitlab.") {
		return ""
	}
	if p := strings.Split(subject, "."); len(p) > 2 {
		return p[2]
	}
	return ""
}

func gitlabKind(kind string) bool {
	return kind == KindGitLabPipeline || kind == KindGitLabMergeRequest
}

// gitlabSubjectParts splits evt.gitlab.<source key>.webhook.<event>.<action>.
func gitlabSubjectParts(subject string) (event, action string, ok bool) {
	p := strings.Split(subject, ".")
	if len(p) != 6 || p[0] != "evt" || p[1] != "gitlab" || p[3] != "webhook" {
		return "", "", false
	}
	return p[4], p[5], true
}

// glEvent is the part of a normalised GitLab event facts read. Every value is untrusted.
type glEvent struct {
	Repository struct {
		ID       json.Number `json:"id"`
		FullName string      `json:"full_name"`
	} `json:"repository"`
	Resource struct {
		Number json.Number `json:"number"`
		SHA    string      `json:"sha"`
		Status string      `json:"status"`
		URL    string      `json:"url"`
	} `json:"resource"`
	Payload struct {
		ObjectAttributes struct {
			Source     string `json:"source"`
			FinishedAt string `json:"finished_at"`
			UpdatedAt  string `json:"updated_at"`
		} `json:"object_attributes"`
		MergeRequest struct {
			IID             json.Number `json:"iid"`
			TargetProjectID json.Number `json:"target_project_id"`
		} `json:"merge_request"`
		LatestJobID json.Number `json:"latest_job_id"`
	} `json:"payload"`
}

// parseGitLab reads the fact a GitLab pipeline or merge request event states.
func parseGitLab(e template.Event) (f fact, repo string, ok bool) {
	event, action, ok := gitlabSubjectParts(e.Subject)
	if !ok || (event != "pipeline" && event != "merge_request") {
		return f, "", false
	}
	var g glEvent
	if err := json.Unmarshal(e.Data, &g); err != nil || g.Repository.FullName == "" {
		return f, "", false
	}
	number := g.Resource.Number.String()
	if !validKey(number) || number == "0" {
		return f, "", false
	}
	f.key, f.headSHA, f.htmlURL, f.prs, f.source = number, g.Resource.SHA, trunc(g.Resource.URL), "[]", sourceOf(e.Subject)
	a := g.Payload.ObjectAttributes
	if event == "pipeline" {
		f.kind, f.name = KindGitLabPipeline, trunc(a.Source)
		// The action is the pipeline's status. A pipeline that waits for a person ("manual") has not finished.
		switch action {
		case "success", "failed", "canceled", "skipped":
			f.status, f.conclusion, f.stateAt = "completed", action, gitlabTime(a.FinishedAt)
		case "running":
			f.status = "in_progress"
		case "created", "waiting_for_resource", "preparing", "pending", "manual", "scheduled", "canceling":
			f.status = "requested"
		default:
			return f, "", false
		}
		// A retried pipeline keeps its ID and has no attempt number; the jobs a retry adds have higher IDs.
		f.attempt, _ = g.Payload.LatestJobID.Int64()
		// The merge request of a fork's pipeline is another project's.
		if mr := g.Payload.MergeRequest; validKey(mr.IID.String()) && mr.TargetProjectID != "" && mr.TargetProjectID == g.Repository.ID {
			f.prs = "[" + mr.IID.String() + "]"
		}
		return f, g.Repository.FullName, true
	}
	f.kind, f.stateAt, f.prs = KindGitLabMergeRequest, gitlabTime(a.UpdatedAt), "["+number+"]"
	switch g.Resource.Status {
	case "merged":
		f.prState = "merged"
	case "closed":
		f.prState = "closed"
	default:
		f.prState = "open"
	}
	return f, g.Repository.FullName, true
}

// gitlabTime reads a time as GitLab writes it in webhook bodies, in microseconds; 0 when it cannot.
func gitlabTime(s string) int64 {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05 MST", "2006-01-02 15:04:05 -0700"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UnixMicro()
		}
	}
	return 0
}

// newerPipeline is newer for a pipeline, which has no attempt number: an event with later jobs (a retry) replaces the
// stored state; among events of the same jobs a finished state replaces an unfinished one and never the reverse, and of
// two finished ones the later finish wins. A late older event therefore never moves a state backwards.
func newerPipeline(f fact, eventID string, first int64, cur factRow) bool {
	if f.attempt != 0 && cur.attempt != 0 && f.attempt != cur.attempt {
		return f.attempt > cur.attempt
	}
	done, was := f.status == "completed", cur.status == "completed"
	if done != was {
		return done
	}
	if done && f.stateAt != 0 && cur.stateAt != 0 && f.stateAt != cur.stateAt {
		return f.stateAt > cur.stateAt
	}
	if !done {
		if a, b := statusRank(f.status), statusRank(cur.status); a != b {
			return a > b
		}
	}
	return eventID != cur.eventID && first >= cur.receivedAt
}

// newerMergeRequest is newer for a merge request: the later update wins.
func newerMergeRequest(f fact, eventID string, first int64, cur factRow) bool {
	if f.stateAt != 0 && cur.stateAt != 0 && f.stateAt != cur.stateAt {
		return f.stateAt > cur.stateAt
	}
	return eventID != cur.eventID && first >= cur.receivedAt
}

// momentary reports an action that happened whatever the merge request's state is now, so it is offered to the waits
// even when its event is not newer than the stored state.
func momentary(kind, action string) bool {
	return kind == KindGitLabMergeRequest && (action == "approved" || action == "new_commits")
}

// considerGitLab is consider for the GitLab kinds.
func (w *Wait) considerGitLab(f fact, action string, s Seen) (done, changed bool) {
	m := &w.Matcher
	if f.source != m.Source {
		return false, false
	}
	if m.Kind == KindGitLabPipeline {
		if f.status != "completed" {
			return false, false
		}
		switch {
		case m.PipelineID != 0:
			if f.key != itoa(m.PipelineID) {
				return false, false
			}
		case f.name == childPipeline:
			return false, false
		case m.HeadSHA != "":
			if !strings.EqualFold(f.headSHA, m.HeadSHA) {
				return false, false
			}
		default:
			if !slices.Contains(prList(f.prs), m.MergeRequest) {
				return false, false
			}
		}
		if a, known := w.AfterAttempts[f.key]; m.Fresh && known && f.attempt <= a {
			return false, false
		}
		w.Outcome = Outcome{Result: class(f.conclusion), Runs: []Seen{s}}
		return true, true
	}
	if f.key != itoa(m.MergeRequest) {
		return false, false
	}
	var acts []string
	switch {
	case action == "approved" || action == "new_commits":
		acts = []string{action}
	case action == "merge" || (action == "" && f.prState == "merged"):
		acts = []string{"closed", "merged"}
	case action == "close" || (action == "" && f.prState == "closed"):
		acts = []string{"closed"}
	}
	for _, a := range m.Actions {
		if slices.Contains(acts, a) {
			w.Outcome = Outcome{Result: a, MergeRequest: &s}
			return true, true
		}
	}
	return false, false
}

func (m *Matcher) normalizeGitLab(v *apperr.Validation) {
	if !reGitLabProject.MatchString(m.Repository) || len(m.Repository) > 1024 ||
		slices.ContainsFunc(strings.Split(m.Repository, "/"), func(s string) bool { return s == "." || s == ".." }) {
		v.Add("repository", "must be the project's full path (group/project, with any subgroups)")
	}
	if m.Subject != "" || len(m.Filters) > 0 {
		v.Add("subject", "subject and filters are only for kind event")
	}
	if m.PullRequest != 0 || m.RunID != 0 || len(m.Workflows) > 0 || m.App != "" || m.MinAttempt != 0 {
		v.Add("kind", "pull_request, run_id, workflows, app and min_attempt are for the GitHub kinds only")
	}
	if m.MergeRequest < 0 {
		v.Add("merge_request", "must be a positive number")
	}
	if m.PipelineID < 0 {
		v.Add("pipeline_id", "must be a positive number")
	}
	if m.Source != "" && !reSourceKey.MatchString(m.Source) {
		v.Add("source", "must be a webhook source's key, as in the subject evt.gitlab.<source>.webhook.…")
	}
	if m.Kind == KindGitLabMergeRequest {
		if m.MergeRequest <= 0 {
			v.Add("merge_request", "the merge request number (!N) is required")
		}
		if m.HeadSHA != "" || m.PipelineID != 0 || m.Fresh {
			v.Add("kind", "head_sha, pipeline_id and fresh are for pipelines only")
		}
		var acts []string
		for _, a := range m.Actions {
			a = strings.TrimSpace(a)
			if !slices.Contains(gitlabMRActions, a) {
				v.Add("actions", "must be among %s", strings.Join(gitlabMRActions, ", "))
				continue
			}
			if !slices.Contains(acts, a) {
				acts = append(acts, a)
			}
		}
		slices.Sort(acts)
		m.Actions = acts
		if len(acts) == 0 {
			v.Add("actions", "name at least one of %s", strings.Join(gitlabMRActions, ", "))
		}
		return
	}
	keys := 0
	for _, set := range []bool{m.HeadSHA != "", m.MergeRequest != 0, m.PipelineID != 0} {
		if set {
			keys++
		}
	}
	if keys != 1 {
		v.Add("head_sha", "exactly one of head_sha, merge_request and pipeline_id is required")
	}
	if m.HeadSHA != "" && !reSHA.MatchString(m.HeadSHA) && !reSHA256.MatchString(m.HeadSHA) {
		v.Add("head_sha", "must be a full commit SHA")
	}
	if len(m.Actions) > 0 {
		v.Add("actions", "are not used for a pipeline")
	}
}

// gitlabSubjects are the subjects a GitLab matcher needs a subscription to deliver; without a source its key is a
// wildcard.
func (m *Matcher) gitlabSubjects() []string {
	source := m.Source
	if source == "" {
		source = "*"
	}
	base := "evt.gitlab." + source + ".webhook."
	if m.Kind == KindGitLabPipeline {
		return []string{base + "pipeline.success", base + "pipeline.failed"}
	}
	var out []string
	for _, a := range m.Actions {
		switch a {
		case "merged":
			a = "merge"
		case "closed":
			a = "close"
		}
		out = append(out, base+"merge_request."+a)
	}
	return out
}

func (m *Matcher) gitlabLabel() string {
	switch {
	case m.HeadSHA != "":
		return m.Kind + " " + m.Repository + "@" + m.HeadSHA[:7]
	case m.PipelineID != 0:
		return m.Kind + " " + m.Repository + " pipeline " + strconv.FormatInt(m.PipelineID, 10)
	}
	return m.Kind + " " + m.Repository + "!" + strconv.FormatInt(m.MergeRequest, 10)
}
