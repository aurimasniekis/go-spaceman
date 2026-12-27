// Package gitlab turns the body of a GitLab webhook request into the bounded, cleaned event SpaceMan stores and
// delivers (ADR-0129 decisions 2, 7 and 8; docs/contracts/gitlab-webhooks.md). It is pure code: no I/O, no database, no
// HTTP. The body is untrusted even when its signature holds, because a webhook's owner may replace it with a custom
// template of any shape: the output is built only from an allowlist of fields with fixed types, never from a copy of the
// input with keys removed.
package gitlab

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
)

// MaxData is the largest normalised event body.
const MaxData = 1 << 20

// Event names, as they appear in the subject and in data.gitlab.event. They are GitLab's object_kind, except that a
// "build" is a job and a "work_item" is an issue.
const (
	EventPush         = "push"
	EventTagPush      = "tag_push"
	EventIssue        = "issue"
	EventNote         = "note"
	EventMergeRequest = "merge_request"
	EventPipeline     = "pipeline"
	EventJob          = "job"
	EventDeployment   = "deployment"
	EventRelease      = "release"
)

var (
	// ErrInvalid is a body that is not one JSON object with an object_kind: the request is refused.
	ErrInvalid = errors.New("gitlab: not a webhook body")
	// ErrUnsupported is a well-formed event of a type SpaceMan does not handle: it is counted, not delivered.
	ErrUnsupported = errors.New("gitlab: unsupported event type")
	// ErrNoProject is an event that names no valid project (a group-level epic, for example): it is counted, not
	// delivered.
	ErrNoProject = errors.New("gitlab: event without a project")
)

// Options describe the source that received the request.
type Options struct {
	// SourceKey is the source's subject token.
	SourceKey string
	// Address is the source's GitLab address (scheme, host and, for an instance under a path, that path). Links that do
	// not point there are dropped; with no usable address every link is dropped.
	Address string
}

// Event is one normalised event.
type Event struct {
	Name   string // one of the Event constants
	Action string
	// Confidential is true for a confidential issue or work item and a confidential or internal comment, and for an
	// issue or comment that does not say (ADR-0129 decision 8).
	Confidential bool
	Project      string // path with namespace, as GitLab wrote it
	ProjectID    int64  // 0 when the body has none
	Subject      string
	// Data is the body to store. It may hold marked references to other projects, so it gives up its content only to
	// its Filter method and to the store.
	Data Stored
	// Shortened is true when jobs, lists or text were dropped to stay within the limits.
	Shortened bool
}

var (
	sourceKeyRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,38}$`)
	tokenRE     = regexp.MustCompile(`^[a-z][a-z_]{0,31}$`)
	loginRE     = regexp.MustCompile(`^[A-Za-z0-9_.][A-Za-z0-9_.-]{0,254}$`)
	segmentRE   = regexp.MustCompile(`^[A-Za-z0-9_.][A-Za-z0-9_.-]*$`)
)

// A path segment and a login may start with a dot (GitLab's PATH_START_CHAR), but "." and ".." name nothing.
func dotSegment(s string) bool { return s == "." || s == ".." }

// Normalise reads one request body. It does not verify the request: the caller has done that. Missing fields are not
// errors, because payloads differ between GitLab versions.
func Normalise(body []byte, o Options) (*Event, error) {
	if !sourceKeyRE.MatchString(o.SourceKey) {
		return nil, fmt.Errorf("gitlab: invalid source key %q", o.SourceKey)
	}
	in, err := decodeBody(body)
	if err != nil {
		return nil, err
	}
	objectKind, ok := in["object_kind"].(string)
	if !ok || objectKind == "" {
		return nil, fmt.Errorf("%w: no object_kind", ErrInvalid)
	}
	name, ok := eventNames[objectKind]
	if !ok {
		return nil, ErrUnsupported
	}
	project := object(in, "project")
	path, _ := project["path_with_namespace"].(string)
	if !validProjectPath(path) {
		return nil, ErrNoProject
	}
	projectID := integer(project["id"])
	if projectID == 0 {
		projectID = integer(in["project_id"])
	}

	links := newAddress(o.Address)
	payload := build(shapes[name], in, links)
	ev := &Event{Name: name, Project: path, ProjectID: projectID, Confidential: confidential(name, in)}
	ev.Action = action(name, in)
	ev.Subject = "evt.gitlab." + o.SourceKey + ".webhook." + name + "." + ev.Action

	resource := resourceOf(name, in, links)
	derive(name, in, payload)
	owner, _, _ := strings.Cut(path, "/")
	repository := map[string]any{"full_name": path, "owner": map[string]any{"login": owner}}
	if projectID != 0 {
		repository["id"] = projectID
	}
	doc := map[string]any{
		"schema_version": 1,
		"gitlab":         map[string]any{"event": name, "action": ev.Action, "confidential": ev.Confidential},
		"repository":     repository,
		"actor":          actorOf(in),
		"resource":       resource,
		"payload":        payload,
	}
	if name == EventPipeline && (longer(in["builds"], maxJobs) || longer(in["bridges"], maxJobs)) {
		markShortened(doc)
		ev.Shortened = true
	}
	data, cut, err := fit(doc, in, path, projectID, links)
	if err != nil {
		return nil, err
	}
	ev.Data, ev.Shortened = Stored{data}, ev.Shortened || cut
	return ev, nil
}

var eventNames = map[string]string{
	"push": EventPush, "tag_push": EventTagPush, "issue": EventIssue, "work_item": EventIssue, "note": EventNote,
	"merge_request": EventMergeRequest, "pipeline": EventPipeline, "build": EventJob, "deployment": EventDeployment,
	"release": EventRelease,
}

// readKeys are the top-level members of a request body that are read: those of the allowlist, and the few that only
// decide something. decodeBody skips every other one, so a member read from the body must be in one of the two.
var readKeys = func() map[string]bool {
	keys := map[string]bool{"object_kind": true, "project_id": true, "event_type": true, "user": true, "user_id": true,
		"user_username": true, "approver": true}
	for _, f := range shapes {
		for k := range f {
			keys[k] = true
		}
	}
	return keys
}()

// decodeBody reads a request body as decodeObject does, but builds only the members in readKeys: a body may be 4 MiB of
// small values under a name nothing reads, which cost far more decoded than as bytes. The whole body is still checked.
func decodeBody(body []byte) (map[string]any, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if raw == nil {
		return nil, fmt.Errorf("%w: not a single JSON object", ErrInvalid)
	}
	in := make(map[string]any, len(readKeys))
	for k, r := range raw {
		if !readKeys[k] {
			continue
		}
		dec := json.NewDecoder(bytes.NewReader(r))
		dec.UseNumber()
		var v any
		if err := dec.Decode(&v); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
		}
		in[k] = v
	}
	return in, nil
}

// decodeObject reads exactly one JSON object, keeping numbers as written.
func decodeObject(body []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var v map[string]any
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) || v == nil {
		return nil, fmt.Errorf("%w: not a single JSON object", ErrInvalid)
	}
	return v, nil
}

func validProjectPath(p string) bool {
	if len(p) > 1024 {
		return false
	}
	segments := strings.Split(p, "/")
	if len(segments) < 2 {
		return false
	}
	for _, s := range segments {
		if !segmentRE.MatchString(s) || dotSegment(s) {
			return false
		}
	}
	return true
}

func object(m map[string]any, key string) map[string]any {
	o, _ := m[key].(map[string]any)
	return o
}

func str(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

// integer is v as a positive integer, or 0.
func integer(v any) int64 {
	n, ok := v.(json.Number)
	if !ok {
		return 0
	}
	i, err := strconv.ParseInt(n.String(), 10, 64)
	if err != nil || i < 0 {
		return 0
	}
	return i
}

// confidential applies the table "Which fields say that an event is confidential" of the contract. A flag that is
// present and neither a boolean nor null counts as saying "confidential".
func confidential(name string, in map[string]any) bool {
	attrs := object(in, "object_attributes")
	eventType := str(in, "event_type")
	switch name {
	case EventNote:
		if eventType == "confidential_note" || flagged(attrs, "internal") || flagged(object(in, "issue"), "confidential") {
			return true
		}
		return eventType != "note"
	case EventIssue:
		if flagged(attrs, "confidential") || eventType == "confidential_issue" || eventType == "confidential_work_item" {
			return true
		}
		return attrs["confidential"] != false && eventType != "issue" && eventType != "work_item"
	}
	return false
}

// flagged reports whether the flag is present and anything but false or null.
func flagged(m map[string]any, key string) bool {
	v := m[key]
	return v != nil && v != false
}

func action(name string, in map[string]any) string {
	attrs := object(in, "object_attributes")
	var a string
	switch name {
	case EventMergeRequest:
		a = str(attrs, "action")
		if a == "update" && str(attrs, "oldrev") != "" {
			a = "new_commits"
		}
	case EventIssue:
		a = str(attrs, "action")
	case EventNote:
		// Before comment edits sent events, a comment had no action and only its creation was sent.
		if a = str(attrs, "action"); attrs["action"] == nil {
			a = "create"
		}
	case EventPipeline:
		a = str(attrs, "status")
	case EventJob:
		a = str(in, "build_status")
	case EventDeployment:
		a = str(in, "status")
	case EventRelease:
		a = str(in, "action")
	case EventPush, EventTagPush:
		switch {
		case zeroSHA(str(in, "after")):
			a = "deleted"
		case zeroSHA(str(in, "before")):
			a = "created"
		default:
			a = "updated"
		}
	}
	if !tokenRE.MatchString(a) {
		return "unknown"
	}
	return a
}

func zeroSHA(s string) bool { return len(s) >= 40 && strings.Trim(s, "0") == "" }

func actorOf(in map[string]any) map[string]any {
	user := object(in, "user")
	// A deployment approval or rejection is the approver's doing; "user" is whoever started the deployment.
	if approver := object(in, "approver"); approver != nil {
		user = approver
	}
	id, login := integer(user["id"]), str(user, "username")
	if user == nil {
		// Push and tag events name their user in top-level fields.
		id, login = integer(in["user_id"]), str(in, "user_username")
	}
	// Item titles carry the login, so a custom template cannot put free text there.
	if !loginRE.MatchString(login) || dotSegment(login) {
		login = ""
	}
	actor := map[string]any{"login": login}
	if id != 0 {
		actor["id"] = id
	}
	return actor
}

func shortRef(ref string) string {
	if s, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
		return s
	}
	s, _ := strings.CutPrefix(ref, "refs/tags/")
	return s
}

// resourceOf is the thing the event is about. Unknown parts are left out.
func resourceOf(name string, in map[string]any, links address) map[string]any {
	attrs := object(in, "object_attributes")
	kind := name
	var number int64
	var sha, ref, status, url string
	switch name {
	case EventMergeRequest:
		number, ref, status, url = integer(attrs["iid"]), str(attrs, "source_branch"), str(attrs, "state"), str(attrs, "url")
		sha = str(object(attrs, "last_commit"), "id")
	case EventIssue:
		number, status, url = integer(attrs["iid"]), str(attrs, "state"), str(attrs, "url")
	case EventNote:
		url = str(attrs, "url")
		switch str(attrs, "noteable_type") { //nolint:misspell // GitLab's field name
		case "MergeRequest":
			mr := object(in, "merge_request")
			kind, number, status, ref = EventMergeRequest, integer(mr["iid"]), str(mr, "state"), str(mr, "source_branch")
			sha = str(object(mr, "last_commit"), "id")
		case "Issue":
			issue := object(in, "issue")
			kind, number, status = EventIssue, integer(issue["iid"]), str(issue, "state")
		case "Commit":
			kind, sha = "commit", str(attrs, "commit_id")
		case "Snippet":
			kind, number = "snippet", integer(object(in, "snippet")["id"])
		}
	case EventPipeline:
		number, sha, ref, status, url = integer(attrs["id"]), str(attrs, "sha"), str(attrs, "ref"), str(attrs, "status"), str(attrs, "url")
	case EventJob:
		number, sha, ref, status = integer(in["build_id"]), str(in, "sha"), str(in, "ref"), str(in, "build_status")
	case EventDeployment:
		number, ref, status, url = integer(in["deployment_id"]), str(in, "ref"), str(in, "status"), str(in, "deployable_url")
		sha = deploymentSHA(in)
	case EventRelease:
		number, ref, url = integer(in["id"]), str(in, "tag"), str(in, "url")
		sha = str(object(in, "commit"), "id")
	case EventPush, EventTagPush:
		ref, sha = shortRef(str(in, "ref")), str(in, "checkout_sha")
		if sha == "" && !zeroSHA(str(in, "after")) {
			sha = str(in, "after")
		}
		kind = "branch"
		if name == EventTagPush {
			kind = "tag"
		}
	}
	out := map[string]any{"kind": kind}
	if number != 0 {
		out["number"] = number
	}
	// Titles carry the status too.
	if !tokenRE.MatchString(status) {
		status = ""
	}
	for k, v := range map[string]string{"sha": sha, "ref": ref, "status": status} {
		if v != "" {
			out[k] = truncate(v, maxName)
		}
	}
	if u, ok := links.link(url); ok {
		out["url"] = u
	}
	return out
}

var fullSHARE = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

// deploymentSHA is the full commit ID at the end of commit_url, which pipeline and job events carry too, when it agrees
// with short_sha; otherwise short_sha, the only ID the body has besides.
func deploymentSHA(in map[string]any) string {
	short, url := str(in, "short_sha"), str(in, "commit_url")
	if full := url[strings.LastIndexByte(url, '/')+1:]; fullSHARE.MatchString(full) && strings.HasPrefix(full, short) {
		return full
	}
	return short
}

// derive adds the values a template cannot compute: a filter compares no two fields, and a body walks no list.
func derive(name string, in, payload map[string]any) {
	switch name {
	case EventNote:
		// The title of what was commented on: a comment has a merge request or an issue, never both.
		title := str(object(payload, "merge_request"), "title")
		if title == "" {
			title = str(object(payload, "issue"), "title")
		}
		if title != "" {
			payload["target_title"] = title
		}
	case EventPush:
		def := str(object(in, "project"), "default_branch")
		payload["is_default_branch"] = def != "" && str(in, "ref") == "refs/heads/"+def
		// A deleted branch has no commit to be keyed by. A hash of the ref, because a branch name is free text.
		if zeroSHA(str(in, "after")) {
			sum := sha256.Sum256([]byte(str(in, "ref")))
			payload["deleted_key"] = "deleted:" + hex.EncodeToString(sum[:16])
		}
	case EventPipeline:
		if s := failedJobs(payload); s != "" {
			payload["failed_jobs"] = s
		}
		if id := latestJobID(in); id != 0 {
			payload["latest_job_id"] = id
		}
	}
}

// maxFailedJobs is how many failed jobs of a pipeline are named.
const maxFailedJobs = 20

// failedJobs names the jobs and bridges of a pipeline that failed and were not allowed to.
func failedJobs(payload map[string]any) string {
	var names []string
	more := 0
	for _, key := range []string{"builds", "bridges"} {
		list, _ := payload[key].([]any)
		for _, e := range list {
			job, _ := e.(map[string]any)
			if str(job, "status") != "failed" || job["allow_failure"] == true || str(job, "name") == "" {
				continue
			}
			if len(names) == maxFailedJobs {
				more++
				continue
			}
			names = append(names, truncate(str(job, "name"), 100))
		}
	}
	s := strings.Join(names, ", ")
	if more > 0 {
		s += " and " + strconv.Itoa(more) + " more"
	}
	return s
}

// latestJobID is the highest ID among a pipeline's jobs and bridges, all of them and not only those that are kept: a
// pipeline keeps its ID and has no attempt number when it is retried, and only the retried jobs' new IDs say which of two
// events is the later one (event waits).
func latestJobID(in map[string]any) int64 {
	var latest int64
	for _, key := range []string{"builds", "bridges"} {
		list, _ := in[key].([]any)
		for _, e := range list {
			job, _ := e.(map[string]any)
			latest = max(latest, integer(job["id"]))
		}
	}
	return latest
}

// bulky are the payload lists dropped first from an event that is too large.
var bulky = []string{"builds", "bridges", "commits"}

// fit marks the references to other projects and encodes doc within MaxData.
func fit(doc, in map[string]any, project string, projectID int64, links address) ([]byte, bool, error) {
	payload, _ := doc["payload"].(map[string]any)
	steps := []func(){
		func() {
			for _, k := range bulky {
				delete(payload, k)
			}
		},
		func() { shorten(payload, 4<<10) },
		func() { doc["payload"] = map[string]any{} },
	}
	shortened := false
	for {
		delete(doc, refsKey)
		if refs := references(doc, in, project, projectID, links); len(refs) > 0 {
			doc[refsKey] = refs
		}
		data, err := encode(doc)
		if err != nil {
			return nil, false, err
		}
		if len(data) <= MaxData {
			return data, shortened, nil
		}
		if len(steps) == 0 {
			return nil, false, fmt.Errorf("%w: too large", ErrInvalid)
		}
		steps[0]()
		steps = steps[1:]
		shortened = true
		markShortened(doc)
	}
}

func markShortened(doc map[string]any) {
	info, _ := doc["gitlab"].(map[string]any)
	info["shortened"] = true
}

// longer reports whether v is a list of more than n elements.
func longer(v any, n int) bool {
	l, _ := v.([]any)
	return len(l) > n
}

func shorten(v any, n int) any {
	switch x := v.(type) {
	case string:
		return truncate(x, n)
	case map[string]any:
		for k, e := range x {
			x[k] = shorten(e, n)
		}
	case []any:
		for i, e := range x {
			x[i] = shorten(e, n)
		}
	}
	return v
}

func encode(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, fmt.Errorf("gitlab: encode event: %w", err)
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}
