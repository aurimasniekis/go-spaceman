package gitlab

import (
	"encoding/json"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Limits on what is kept.
const (
	maxName   = 1 << 10  // names, statuses, refs, titles
	maxText   = 64 << 10 // descriptions, comments, messages
	maxURL    = 2 << 10
	maxLabels = 100
	maxPeople = 100
	maxCommit = 20 // a push lists at most 20 commits
	maxJobs   = 500
)

type valueType int

const (
	tName valueType = iota
	tText
	tPersonName // a free-form name: dropped when it could be an e-mail address
	tLink
	tNumber
	tBool
	tObject
	tList
	tNames // a list of short strings
)

// shape says which value is kept under a key. A value of another type is dropped.
type shape struct {
	typ    valueType
	fields fields // tObject
	elem   *shape // tList
	max    int    // tList, tNames
}

type fields map[string]shape

var (
	vName   = shape{typ: tName}
	vText   = shape{typ: tText}
	vLink   = shape{typ: tLink}
	vNumber = shape{typ: tNumber}
	vFlag   = shape{typ: tBool}
)

func obj(f fields) shape          { return shape{typ: tObject, fields: f} }
func list(e shape, max int) shape { return shape{typ: tList, elem: &e, max: max} }
func with(a fields, b fields) fields {
	out := fields{}
	for _, m := range []fields{a, b} {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}

var (
	projectShape = obj(fields{"id": vNumber, "name": vName, "namespace": vName, "path_with_namespace": vName,
		"web_url": vLink, "default_branch": vName})
	author = obj(fields{"name": {typ: tPersonName}})
	commit = obj(fields{"id": vName, "title": vName, "message": vText, "timestamp": vName, "url": vLink, "author": author})
	person = obj(fields{"id": vNumber, "username": vName, "state": vName})
	people = list(person, maxPeople)
	labels = list(obj(fields{"title": vName}), maxLabels)

	environment = obj(fields{"name": vName, "action": vName, "deployment_tier": vName})
	upstream    = obj(fields{"project": obj(fields{"id": vNumber, "path_with_namespace": vName, "web_url": vLink}),
		"pipeline_id": vNumber, "job_id": vNumber, "bridge_id": vNumber})

	// The merge request fields shared by merge request events and comments on merge requests.
	mergeRequest = fields{"id": vNumber, "iid": vNumber, "title": vName, "description": vText, "state": vName, "draft": vFlag,
		"work_in_progress": vFlag, "source_branch": vName, "target_branch": vName, "source_project_id": vNumber,
		"target_project_id": vNumber, "url": vLink, "merge_status": vName, "detailed_merge_status": vName,
		"merge_commit_sha": vName, "last_commit": commit, "source": projectShape, "created_at": vName, "updated_at": vName}

	job = obj(fields{"id": vNumber, "stage": vName, "name": vName, "status": vName, "failure_reason": vName,
		"allow_failure": vFlag, "when": vName, "manual": vFlag, "exit_code": vNumber, "created_at": vName, "started_at": vName,
		"finished_at": vName, "duration": vNumber, "environment": environment})

	ref = fields{"ref": vName, "before": vName, "after": vName, "checkout_sha": vName, "ref_protected": vFlag,
		"total_commits_count": vNumber, "message": vText, "commits": list(commit, maxCommit)}
)

// shapes is the allowlist of the payload, per event.
var shapes = map[string]fields{
	EventPush:    with(ref, fields{"project": projectShape}),
	EventTagPush: with(ref, fields{"project": projectShape}),
	EventIssue: {"project": projectShape, "labels": labels, "assignees": people, "object_attributes": obj(fields{
		"id": vNumber, "iid": vNumber, "title": vName, "description": vText, "state": vName, "action": vName, "type": vName,
		"url": vLink, "created_at": vName, "updated_at": vName, "closed_at": vName})},
	EventNote: {"project": projectShape,
		"object_attributes": obj(fields{"id": vNumber, "note": vText, "noteable_type": vName, "noteable_id": vNumber, //nolint:misspell // GitLab's field names
			"action": vName, "system": vFlag, "internal": vFlag, "commit_id": vName, "url": vLink, "created_at": vName,
			"updated_at": vName, "st_diff": obj(fields{"old_path": vName, "new_path": vName})}),
		"merge_request": obj(mergeRequest),
		"issue":         obj(fields{"id": vNumber, "iid": vNumber, "title": vName, "state": vName, "confidential": vFlag}),
		"commit":        commit,
		"snippet":       obj(fields{"id": vNumber, "title": vName})},
	EventMergeRequest: {"project": projectShape, "labels": labels, "assignees": people, "reviewers": people,
		"object_attributes": obj(with(mergeRequest, fields{"action": vName, "oldrev": vName, "system": vFlag,
			"system_action": vName}))},
	EventPipeline: {"project": projectShape, "commit": commit, "builds": list(job, maxJobs), "bridges": list(job, maxJobs),
		"source_pipeline": upstream,
		"object_attributes": obj(fields{"id": vNumber, "iid": vNumber, "name": vName, "ref": vName, "tag": vFlag, "sha": vName,
			"before_sha": vName, "source": vName, "status": vName, "detailed_status": vName,
			"stages": {typ: tNames, max: maxLabels}, "created_at": vName, "finished_at": vName, "duration": vNumber,
			"url": vLink, "root_pipeline_id": vNumber, "default_branch": vFlag}),
		"merge_request": obj(fields{"id": vNumber, "iid": vNumber, "title": vName, "source_branch": vName,
			"source_project_id": vNumber, "target_branch": vName, "target_project_id": vNumber, "state": vName, "url": vLink})},
	EventJob: {"project": projectShape, "environment": environment, "source_pipeline": upstream,
		"ref": vName, "tag": vFlag, "sha": vName, "before_sha": vName, "retries_count": vNumber, "build_id": vNumber,
		"build_name": vName, "build_stage": vName, "build_status": vName, "build_failure_reason": vName,
		"build_allow_failure": vFlag, "build_duration": vNumber, "build_created_at": vName, "build_started_at": vName,
		"build_finished_at": vName, "pipeline_id": vNumber,
		"commit": obj(fields{"id": vNumber, "sha": vName, "name": vName, "message": vText, "status": vName,
			"author_name": {typ: tPersonName}})},
	EventDeployment: {"project": projectShape, "status": vName, "status_changed_at": vName, "deployment_id": vNumber,
		"deployable_id": vNumber, "deployable_url": vLink, "environment": vName, "environment_tier": vName,
		"environment_slug": vName, "environment_external_url": vLink, "short_sha": vName, "commit_url": vLink,
		"commit_title": vName, "ref": vName, "approver": person,
		"approval": obj(fields{"id": vNumber, "status": vName, "comment": vText, "created_at": vName})},
	EventRelease: {"project": projectShape, "id": vNumber, "name": vName, "description": vText, "tag": vName,
		"action": vName, "url": vLink, "created_at": vName, "released_at": vName, "commit": commit},
}

// build copies the allowed fields of in.
func build(f fields, in map[string]any, links address) map[string]any {
	out := map[string]any{}
	for key, s := range f {
		if v, ok := s.value(in[key], links); ok {
			out[key] = v
		}
	}
	return out
}

func (s shape) value(v any, links address) (any, bool) {
	switch s.typ {
	case tName:
		x, ok := v.(string)
		return truncate(x, maxName), ok
	case tText:
		x, ok := v.(string)
		return truncate(x, maxText), ok
	case tPersonName:
		x, ok := v.(string)
		return truncate(x, maxName), ok && !strings.Contains(x, "@")
	case tLink:
		x, _ := v.(string)
		return links.link(x)
	case tNumber:
		x, ok := v.(json.Number)
		if !ok || len(x) > 32 {
			return nil, false
		}
		_, err := strconv.ParseFloat(x.String(), 64)
		return x, err == nil
	case tBool:
		x, ok := v.(bool)
		return x, ok
	case tObject:
		x, ok := v.(map[string]any)
		if !ok {
			return nil, false
		}
		return build(s.fields, x, links), true
	case tList, tNames:
		x, ok := v.([]any)
		if !ok {
			return nil, false
		}
		elem := vName
		if s.typ == tList {
			elem = *s.elem
		}
		out := []any{}
		for _, e := range x {
			if len(out) == s.max {
				break
			}
			if kept, ok := elem.value(e, links); ok {
				out = append(out, kept)
			}
		}
		return out, true
	}
	return nil, false
}

// truncate cuts s to at most n bytes without splitting a rune.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
