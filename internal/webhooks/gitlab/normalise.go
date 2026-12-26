// Package gitlab turns the body of a GitLab webhook request into the bounded, cleaned event SpaceMan stores and
// delivers (ADR-0129 decisions 2, 7 and 8; docs/contracts/gitlab-webhooks.md). It is pure code: no I/O, no database, no
// HTTP. The body is untrusted even when its signature holds, because a webhook's owner may replace it with a custom
// template of any shape: the output is built only from an allowlist of fields with fixed types, never from a copy of the
// input with keys removed.
package gitlab

import (
	"bytes"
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
	// Data is the JSON body to store. It may hold marked references to other projects: every reader must pass it through
	// Filter first.
	Data []byte
	// Shortened is true when lists or text were dropped to stay within MaxData.
	Shortened bool
}

var (
	sourceKeyRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,38}$`)
	tokenRE     = regexp.MustCompile(`^[a-z][a-z_]{0,31}$`)
	loginRE     = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,254}$`)
	segmentRE   = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)
)

// Normalise reads one request body. It does not verify the request: the caller has done that. Missing fields are not
// errors, because payloads differ between GitLab versions.
func Normalise(body []byte, o Options) (*Event, error) {
	if !sourceKeyRE.MatchString(o.SourceKey) {
		return nil, fmt.Errorf("gitlab: invalid source key %q", o.SourceKey)
	}
	in, err := decodeObject(body)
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
	if ev.Data, ev.Shortened, err = fit(doc, in, path, projectID, links); err != nil {
		return nil, err
	}
	return ev, nil
}

var eventNames = map[string]string{
	"push": EventPush, "tag_push": EventTagPush, "issue": EventIssue, "work_item": EventIssue, "note": EventNote,
	"merge_request": EventMergeRequest, "pipeline": EventPipeline, "build": EventJob, "deployment": EventDeployment,
	"release": EventRelease,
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
		if !segmentRE.MatchString(s) {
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
	if !loginRE.MatchString(login) {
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
		number, sha, ref, status, url = integer(in["deployment_id"]), str(in, "short_sha"), str(in, "ref"), str(in, "status"), str(in, "deployable_url")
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

// derive adds the values a filter cannot compute from two fields.
func derive(name string, in, payload map[string]any) {
	if name != EventPush {
		return
	}
	def := str(object(in, "project"), "default_branch")
	payload["is_default_branch"] = def != "" && str(in, "ref") == "refs/heads/"+def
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
		info, _ := doc["gitlab"].(map[string]any)
		info["shortened"] = true
	}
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
