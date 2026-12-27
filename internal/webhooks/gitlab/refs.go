package gitlab

import (
	"encoding/json"
	"errors"
	"fmt"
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
// merge request, the upstream merge request of a fork's pipeline and any link that is not below the event's own project.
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

	// A fork runs the pipelines of its merge requests itself, and their merge_request belongs to the project the fork was
	// made from.
	if object(payload, "merge_request") != nil && str(in, "object_kind") == EventPipeline {
		mr := object(in, "merge_request")
		targetID := integer(mr["target_project_id"])
		// A target that is there but is not a project ID cannot be the event's own project.
		badTarget := mr["target_project_id"] != nil && targetID == 0
		link := str(mr, "url")
		p, ok := links.path(link)
		p, _, isMR := strings.Cut(p, "/-/")
		ownLink := ok && own(p)
		otherTarget := badTarget || (targetID != 0 && projectID != 0 && targetID != projectID)
		// Without both IDs only the link can tell, and with a target but no project ID it has to say so.
		unknown := (targetID == 0 && link != "" && !ownLink) || (targetID != 0 && projectID == 0 && !ownLink)
		if otherTarget || unknown {
			if !isMR || own(p) {
				p = ""
			}
			refs = append(refs, reference{Project: otherPath(p), Drop: []string{"payload.merge_request"}})
		}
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

// Stored is an event body as it is kept: cleaned, and still holding what it says about other projects. It is a struct,
// not a byte slice, so that it cannot be passed on where a body is expected without saying which of its two ways out is
// meant.
type Stored struct{ raw []byte }

// FromStorage is the body that ForStorage returned.
func FromStorage(data []byte) Stored { return Stored{data} }

// ForStorage is the body with its marks, for the database only. Every reader of an event uses Filter.
func (s Stored) ForStorage() []byte { return s.raw }

// Header is what decides whether a space may see a stored event.
type Header struct {
	Project   string
	ProjectID int64 // 0 when the event has none
	// Confidential is true unless the event says that it is not.
	Confidential bool
}

// Header reads the event's own project and whether it is confidential, as Normalise wrote them.
func (s Stored) Header() (Header, error) {
	var doc struct {
		GitLab struct {
			Confidential *bool `json:"confidential"`
		} `json:"gitlab"`
		Repository struct {
			ID       int64  `json:"id"`
			FullName string `json:"full_name"`
		} `json:"repository"`
	}
	if err := json.Unmarshal(s.raw, &doc); err != nil {
		return Header{}, fmt.Errorf("gitlab: %w: %w", ErrInvalid, err)
	}
	c := doc.GitLab.Confidential
	return Header{Project: doc.Repository.FullName, ProjectID: doc.Repository.ID, Confidential: c == nil || *c}, nil
}

var errMarks = errors.New("damaged reference marks")

// Filter prepares a stored event for one reader: it removes every reference to another project that keep does not
// accept (the space's grant, or a space source's allowed projects) and the marks themselves. keep is called with a
// project path as GitLab wrote it; a reference that names no project is removed without asking. Every consumer calls
// this before a filter, a wait, a quarantine entry, an item or its attachment sees the event. It returns nothing when
// the marks are not as Normalise writes them, because what they were to remove is then unknown.
func (s Stored) Filter(keep func(project string) bool) ([]byte, error) {
	doc, err := decodeObject(s.raw)
	if err != nil {
		return nil, err
	}
	v, marked := doc[refsKey]
	delete(doc, refsKey)
	marks, ok := v.([]any)
	if marked && !ok {
		return nil, fmt.Errorf("gitlab: %w", errMarks)
	}
	for _, m := range marks {
		p, drop, err := readMark(m)
		if err != nil {
			return nil, fmt.Errorf("gitlab: %w", err)
		}
		if p != "" && keep(p) {
			continue
		}
		for _, path := range drop {
			remove(doc, strings.Split(path, "."))
		}
	}
	return encode(doc)
}

func readMark(v any) (project string, drop []string, err error) {
	mark, ok := v.(map[string]any)
	if !ok {
		return "", nil, errMarks
	}
	if p, present := mark["project"]; present {
		if project, ok = p.(string); !ok {
			return "", nil, errMarks
		}
	}
	list, ok := mark["drop"].([]any)
	if !ok || len(list) == 0 {
		return "", nil, errMarks
	}
	for _, e := range list {
		path, ok := e.(string)
		if !ok || path == "" {
			return "", nil, errMarks
		}
		drop = append(drop, path)
	}
	return project, drop, nil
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
