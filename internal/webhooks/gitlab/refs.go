package gitlab

import (
	"slices"
	"strconv"
	"strings"
)

// refsKey holds the marked references of a stored event.
const refsKey = "refs"

// reference is one mention of a project other than the event's own.
type reference struct {
	// Project is its path; empty when the body does not say which project it is, and such a reference is always removed.
	Project string `json:"project,omitempty"`
	// Drop are the dot paths of the object members that mention it.
	Drop []string `json:"drop"`
}

// references marks what mentions another project in doc (ADR-0129 decision 2): the upstream pipeline, the fork of a
// merge request and any link that is not below the event's own project.
func references(doc, in map[string]any, project string, projectID int64, links address) []reference {
	var refs []reference
	payload, _ := doc["payload"].(map[string]any)
	own := func(p string) bool { return strings.EqualFold(p, project) }

	if up := object(payload, "source_pipeline"); up != nil {
		if p := str(object(up, "project"), "path_with_namespace"); !own(p) {
			drop := []string{"payload.source_pipeline"}
			if object(payload, "object_attributes")["root_pipeline_id"] != nil {
				drop = append(drop, "payload.object_attributes.root_pipeline_id")
			}
			refs = append(refs, reference{Project: otherPath(p), Drop: drop})
		}
	} else {
		// Without the upstream it belongs to, a root other than the pipeline itself may name another project's pipeline.
		attrs := object(in, "object_attributes")
		kept := object(payload, "object_attributes")
		if kept["root_pipeline_id"] != nil && (integer(attrs["root_pipeline_id"]) != integer(attrs["id"]) || integer(attrs["id"]) == 0) {
			refs = append(refs, reference{Drop: []string{"payload.object_attributes.root_pipeline_id"}})
		}
	}

	// The fork a merge request comes from. The input decides, so that a source object the allowlist dropped or cut does
	// not hide it.
	for _, key := range []string{"object_attributes", "merge_request"} {
		kept := object(payload, key)
		mr := object(in, key)
		_, hasSource := mr["source"].(map[string]any)
		sourceID, targetID := integer(mr["source_project_id"]), integer(mr["target_project_id"])
		if kept == nil || (sourceID == 0 && !hasSource) {
			continue
		}
		p := str(object(mr, "source"), "path_with_namespace")
		sameID := sourceID != 0 && (sourceID == projectID || (projectID == 0 && sourceID == targetID))
		otherID := sourceID != 0 && !sameID
		if own(p) && !otherID {
			continue
		}
		if p == "" && sameID {
			continue
		}
		if own(p) {
			p = ""
		}
		refs = append(refs, reference{Project: otherPath(p), Drop: []string{
			"payload." + key + ".source", "payload." + key + ".source_project_id"}})
	}

	// Every link kept that is not below the event's own project, commit links of a fork included.
	foreign := map[string][]string{}
	walkLinks("", doc, func(at, s string) {
		p, ok := links.path(s)
		if !ok {
			return
		}
		if len(p) >= len(project) && own(p[:len(project)]) && (len(p) == len(project) || p[len(project)] == '/') {
			return
		}
		p, _, _ = strings.Cut(p, "/-/")
		foreign[otherPath(p)] = append(foreign[otherPath(p)], at)
	})
	names := make([]string, 0, len(foreign))
	for p := range foreign {
		names = append(names, p)
	}
	slices.Sort(names)
	for _, p := range names {
		slices.Sort(foreign[p])
		refs = append(refs, reference{Project: p, Drop: foreign[p]})
	}
	return refs
}

func otherPath(p string) string {
	if !validProjectPath(p) {
		return ""
	}
	return p
}

// linkKeys are the members of a normalised event that hold links. Free text is not searched: names that people write
// into it cannot be removed.
var linkKeys = map[string]bool{"url": true, "web_url": true, "deployable_url": true, "commit_url": true,
	"environment_external_url": true}

func walkLinks(at string, v any, f func(at, link string)) {
	join := func(k string) string {
		if at == "" {
			return k
		}
		return at + "." + k
	}
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			if s, ok := e.(string); ok && linkKeys[k] {
				f(join(k), s)
				continue
			}
			walkLinks(join(k), e, f)
		}
	case []any:
		for i, e := range x {
			walkLinks(join(strconv.Itoa(i)), e, f)
		}
	}
}

// Filter prepares a stored event for one reader: it removes every reference to another project that keep does not
// accept (the space's grant, or a space source's allowed projects) and the marks themselves. keep is called with a
// project path as GitLab wrote it; a reference that names no project is removed without asking. Every consumer of
// Event.Data calls this before a filter, a wait, a quarantine entry, an item or its attachment sees the event.
func Filter(data []byte, keep func(project string) bool) ([]byte, error) {
	doc, err := decodeObject(data)
	if err != nil {
		return nil, err
	}
	marks, _ := doc[refsKey].([]any)
	delete(doc, refsKey)
	for _, m := range marks {
		mark, _ := m.(map[string]any)
		if p := str(mark, "project"); p != "" && keep(p) {
			continue
		}
		drop, _ := mark["drop"].([]any)
		for _, d := range drop {
			path, _ := d.(string)
			remove(doc, strings.Split(path, "."))
		}
	}
	return encode(doc)
}

// remove deletes the object member at path, if it is there.
func remove(v any, path []string) {
	switch x := v.(type) {
	case map[string]any:
		if len(path) == 1 {
			delete(x, path[0])
			return
		}
		remove(x[path[0]], path[1:])
	case []any:
		if i, err := strconv.Atoi(path[0]); err == nil && i >= 0 && i < len(x) && len(path) > 1 {
			remove(x[i], path[1:])
		}
	}
}
