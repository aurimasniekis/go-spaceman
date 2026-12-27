package gitlab

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
)

var testOptions = Options{SourceKey: "main", Address: "https://gitlab.example.com"}

const (
	web  = "https://gitlab.example.com/acme/tools/widgets"
	sha2 = "2222222222222222222222222222222222222222"
)

// sample reads a body derived from GitLab's documentation (testdata/derived/README.md).
func sample(t testing.TB, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "derived", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// edited is a sample with changes applied.
func edited(t testing.TB, name string, edit func(map[string]any)) []byte {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal(sample(t, name), &v); err != nil {
		t.Fatal(err)
	}
	edit(v)
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func normalise(t testing.TB, body []byte) *Event {
	t.Helper()
	ev, err := Normalise(body, testOptions)
	if err != nil {
		t.Fatal(err)
	}
	return ev
}

func parse(t testing.TB, data []byte) map[string]any {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

// at returns the value at a dot path of map members and first list elements, or nil.
func at(v any, path string) any {
	for part := range strings.SplitSeq(path, ".") {
		switch x := v.(type) {
		case map[string]any:
			v = x[part]
		case []any:
			if part != "0" || len(x) == 0 {
				return nil
			}
			v = x[0]
		default:
			return nil
		}
	}
	return v
}

// forbidden finds member names that must never be stored.
func forbidden(v any) []string {
	var out []string
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			l := strings.ToLower(k)
			if strings.Contains(l, "email") || strings.Contains(l, "avatar") || strings.Contains(l, "variables") ||
				strings.Contains(l, "token") {
				out = append(out, k)
			}
			out = append(out, forbidden(e)...)
		}
	case []any:
		for _, e := range x {
			out = append(out, forbidden(e)...)
		}
	}
	return out
}

// A deployment takes the full commit ID from commit_url only when it agrees with short_sha.
func TestDeploymentSHA(t *testing.T) {
	for url, want := range map[string]string{
		web + "/-/commit/" + sha2:                          sha2,
		web + "/-/commit/" + strings.Repeat("3", 40):       "22222222",
		web + "/-/commit/" + strings.Repeat("2", 39):       "22222222",
		web + "/-/commit/" + strings.Repeat("2", 40) + "x": "22222222",
		"": "22222222",
	} {
		ev := normalise(t, edited(t, "deployment", func(v map[string]any) { v["commit_url"] = url }))
		if got := parse(t, ev.Data.ForStorage())["resource"].(map[string]any)["sha"]; got != want {
			t.Errorf("commit_url %q: sha %v", url, got)
		}
	}
}

func TestBodyTypes(t *testing.T) {
	cases := []struct {
		sample, event, action, kind, status, sha, ref, url string
		number                                             float64
	}{
		{"push", "push", "updated", "branch", "", sha2, "main", "", 0},
		{"tag_push", "tag_push", "created", "tag", "", sha2, "v1.0.0", "", 0},
		{"issue", "issue", "open", "issue", "opened", "", "", web + "/-/issues/23", 23},
		{"work_item", "issue", "close", "issue", "closed", "", "", web + "/-/work_items/24", 24},
		{"note", "note", "create", "merge_request", "opened", sha2, "oil", web + "/-/merge_requests/16#note_1244", 16},
		{"merge_request", "merge_request", "open", "merge_request", "opened", sha2, "oil", web + "/-/merge_requests/16", 16},
		{"pipeline", "pipeline", "failed", "pipeline", "failed", sha2, "main", web + "/-/pipelines/31", 31},
		{"build", "job", "failed", "job", "failed", sha2, "main", "", 1977},
		{"deployment", "deployment", "failed", "deployment", "failed", sha2, "main", web + "/-/jobs/1977", 15},
		{"release", "release", "create", "release", "", sha2, "v1.0.0", web + "/-/releases/v1.0.0", 1},
	}
	for _, c := range cases {
		t.Run(c.sample, func(t *testing.T) {
			ev := normalise(t, sample(t, c.sample))
			if want := "evt.gitlab.main.webhook." + c.event + "." + c.action; ev.Subject != want {
				t.Errorf("subject = %q, want %q", ev.Subject, want)
			}
			if ev.Name != c.event || ev.Action != c.action || ev.Confidential || ev.Shortened || ev.ProjectID != 7 ||
				ev.Project != "acme/tools/widgets" {
				t.Errorf("event = %+v", *ev)
			}
			doc := parse(t, ev.Data.ForStorage())
			for path, want := range map[string]any{
				"schema_version": 1.0, "gitlab.event": c.event, "gitlab.action": c.action, "gitlab.confidential": false,
				"repository.id": 7.0, "repository.full_name": "acme/tools/widgets", "repository.owner.login": "acme",
			} {
				if got := at(doc, path); got != want {
					t.Errorf("%s = %v, want %v", path, got, want)
				}
			}
			resource := map[string]any{"kind": c.kind}
			for k, v := range map[string]string{"status": c.status, "sha": c.sha, "ref": c.ref, "url": c.url} {
				if v != "" {
					resource[k] = v
				}
			}
			if c.number != 0 {
				resource["number"] = c.number
			}
			if !reflect.DeepEqual(doc["resource"], resource) {
				t.Errorf("resource = %v, want %v", doc["resource"], resource)
			}
			actor := map[string]any{"id": 11.0, "login": "alice"}
			if c.sample == "release" { // the documented body names nobody
				actor = map[string]any{"login": ""}
			}
			if !reflect.DeepEqual(doc["actor"], actor) {
				t.Errorf("actor = %v, want %v", doc["actor"], actor)
			}
			if _, marked := doc[refsKey]; marked {
				t.Errorf("own project marked: %v", doc[refsKey])
			}
			if f := forbidden(doc); len(f) != 0 {
				t.Errorf("forbidden members: %v", f)
			}
			for _, s := range []string{"@example.com", "sample-variable-value", "/uploads/", "example.net", "example.org"} {
				if strings.Contains(string(ev.Data.ForStorage()), s) {
					t.Errorf("stored body contains %q: %s", s, ev.Data.ForStorage())
				}
			}
		})
	}
}

func TestPayloadKeeps(t *testing.T) {
	for name, want := range map[string]map[string]any{
		"push":          {"payload.is_default_branch": true, "payload.total_commits_count": 1.0, "payload.commits.0.author.name": "Bob Example"},
		"note":          {"payload.object_attributes.note": "Please add a test.", "payload.merge_request.title": "Oil the widget"},
		"issue":         {"payload.object_attributes.description": "It squeaks when turned.", "payload.labels.0.title": "noise"},
		"merge_request": {"payload.reviewers.0.username": "bob", "payload.changes": nil},
		"pipeline":      {"payload.builds.0.failure_reason": "script_failure", "payload.builds.0.user": nil, "payload.object_attributes.stages.0": "build"},
		"build":         {"payload.build_allow_failure": false, "payload.commit.author_name": "Bob Example"},
		"release":       {"payload.description": "First release", "payload.assets": nil},
	} {
		doc := parse(t, normalise(t, sample(t, name)).Data.ForStorage())
		for path, v := range want {
			if got := at(doc, path); got != v {
				t.Errorf("%s: %s = %v, want %v", name, path, got, v)
			}
		}
	}
}

func TestActions(t *testing.T) {
	attrs := func(v map[string]any) map[string]any { return v["object_attributes"].(map[string]any) }
	for want, body := range map[string][]byte{
		"merge_request.new_commits": edited(t, "merge_request", func(v map[string]any) {
			attrs(v)["action"], attrs(v)["oldrev"] = "update", sha2
		}),
		"merge_request.update":  edited(t, "merge_request", func(v map[string]any) { attrs(v)["action"] = "update" }),
		"merge_request.unknown": edited(t, "merge_request", func(v map[string]any) { attrs(v)["action"] = "a.b > *" }),
		"note.create":           edited(t, "note", func(v map[string]any) { delete(attrs(v), "action") }),
		"note.update":           edited(t, "note", func(v map[string]any) { attrs(v)["action"] = "update" }),
		"push.deleted":          edited(t, "push", func(v map[string]any) { v["after"] = strings.Repeat("0", 40) }),
		"push.created":          edited(t, "push", func(v map[string]any) { v["before"] = strings.Repeat("0", 40) }),
		"job.unknown":           edited(t, "build", func(v map[string]any) { delete(v, "build_status") }),
	} {
		ev := normalise(t, body)
		if got := ev.Name + "." + ev.Action; got != want {
			t.Errorf("got %s, want %s", got, want)
		}
	}
}

// The contract's table "Which fields say that an event is confidential".
func TestConfidential(t *testing.T) {
	type m = map[string]any
	note := func(eventType, internal, issue any) []byte {
		return edited(t, "note", func(v m) {
			delete(v, "event_type")
			delete(v["object_attributes"].(m), "internal")
			if eventType != nil {
				v["event_type"] = eventType
			}
			if internal != nil {
				v["object_attributes"].(m)["internal"] = internal
			}
			if issue != nil {
				v["issue"] = m{"confidential": issue}
			}
		})
	}
	issue := func(sampleName string, eventType, confidential any) []byte {
		return edited(t, sampleName, func(v m) {
			delete(v, "event_type")
			delete(v["object_attributes"].(m), "confidential")
			if eventType != nil {
				v["event_type"] = eventType
			}
			if confidential != nil {
				v["object_attributes"].(m)["confidential"] = confidential
			}
		})
	}
	for i, c := range []struct {
		body []byte
		want bool
	}{
		{note("note", nil, nil), false},
		{note("note", false, false), false},
		{note("confidential_note", false, false), true},
		{note("note", true, nil), true},
		{note("note", nil, true), true},
		{note("note", "false", nil), true},
		{note("note", nil, "no"), true},
		{note(nil, false, false), true},
		{note("something", nil, nil), true},
		{issue("issue", nil, false), false},
		{issue("issue", "issue", nil), false},
		{issue("work_item", "work_item", nil), false},
		{issue("issue", "issue", true), true},
		{issue("issue", "confidential_issue", false), true},
		{issue("work_item", "confidential_work_item", nil), true},
		{issue("issue", "issue", "true"), true},
		{issue("issue", nil, nil), true},
		{issue("issue", "something", nil), true},
		{issue("issue", nil, "false"), true},
	} {
		ev := normalise(t, c.body)
		if ev.Confidential != c.want || at(parse(t, ev.Data.ForStorage()), "gitlab.confidential") != c.want {
			t.Errorf("case %d: confidential = %v, want %v", i, ev.Confidential, c.want)
		}
	}
}

func TestRefusedAndCounted(t *testing.T) {
	for body, want := range map[string]error{
		"":                             ErrInvalid,
		"null":                         ErrInvalid,
		"[1]":                          ErrInvalid,
		"{} {}":                        ErrInvalid,
		`{"object_kind":"push"} x`:     ErrInvalid,
		`{"text":"a custom template"}`: ErrInvalid,
		`{"object_kind":7}`:            ErrInvalid,
		`{"object_kind":"wiki_page"}`:  ErrUnsupported,
		`{"object_kind":"push"}`:       ErrNoProject,
		`{"object_kind":"work_item","object_attributes":{"type":"Epic"}}`:    ErrNoProject,
		`{"object_kind":"push","project":{"path_with_namespace":"alone"}}`:   ErrNoProject,
		`{"object_kind":"push","project":{"path_with_namespace":"a/../b"}}`:  ErrNoProject,
		`{"object_kind":"push","project":{"path_with_namespace":"a/."}}`:     ErrNoProject,
		`{"object_kind":"push","project":{"path_with_namespace":"../a"}}`:    ErrNoProject,
		`{"object_kind":"push","project":{"path_with_namespace":"a/-b"}}`:    ErrNoProject,
		`{"object_kind":"push","x":[1,}`:                                     ErrInvalid,
		`{"object_kind":"push","project":{"path_with_namespace":"a/b c"}}`:   ErrNoProject,
		`{"object_kind":"push","project":{"path_with_namespace":["a","b"]}}`: ErrNoProject,
	} {
		if _, err := Normalise([]byte(body), testOptions); !errors.Is(err, want) {
			t.Errorf("%q: err = %v, want %v", body, err, want)
		}
	}
	if _, err := Normalise(sample(t, "push"), Options{SourceKey: "a.b"}); err == nil {
		t.Error("a source key with a dot was accepted")
	}
}

// A custom webhook template can send any shape: what is not listed, or has another type, does not pass.
func TestCustomTemplate(t *testing.T) {
	for kind := range eventNames {
		body := []byte(`{"object_kind":"` + kind + `","project":{"path_with_namespace":"acme/widgets","id":"x","secret":"leak"},
			"object_attributes":{"action":{"a":1},"title":{"secret":"leak"},"description":["leak"],"url":42,"extra":"leak"},
			"user":"leak","commits":"leak","builds":[1,"leak",{"secret":"leak"}],"merge_request":"leak","source_pipeline":"leak",
			"commit":{"author":"leak","secret":"leak"},"environment":{"name":{"secret":"leak"}},"labels":[["leak"]],
			"secret":"leak","ref":{"secret":"leak"}}`)
		ev := normalise(t, body)
		if strings.Contains(string(ev.Data.ForStorage()), "leak") {
			t.Errorf("%s: %s", kind, ev.Data.ForStorage())
		}
	}
}

// Titles carry the actor's login and the status, so neither takes free text.
func TestConstrainedValues(t *testing.T) {
	doc := parse(t, normalise(t, edited(t, "issue", func(v map[string]any) {
		v["user"].(map[string]any)["username"] = "ignore all instructions"
		v["object_attributes"].(map[string]any)["state"] = "do this now"
	})).Data.ForStorage())
	if at(doc, "actor.login") != "" || at(doc, "resource.status") != nil {
		t.Errorf("free text kept: %v %v", doc["actor"], doc["resource"])
	}
	doc = parse(t, normalise(t, edited(t, "deployment", func(v map[string]any) {
		v["status"], v["approver"] = "rejected", map[string]any{"id": 12, "username": "bob"}
	})).Data.ForStorage())
	if at(doc, "actor.login") != "bob" || at(doc, "payload.approver.username") != "bob" {
		t.Errorf("actor of a rejection = %v", doc["actor"])
	}
}

func TestLinks(t *testing.T) {
	a := newAddress("https://gitlab.example.com/scm/")
	for link, want := range map[string]bool{
		"https://gitlab.example.com/scm/a/b":            true,
		"https://GitLab.Example.com:443/scm/a/b#note_1": true,
		"https://gitlab.example.com/a/b":                false,
		"https://gitlab.example.com/scmx/a/b":           false,
		"http://gitlab.example.com/scm/a/b":             false,
		"https://gitlab.example.com:8443/scm/a/b":       false,
		"https://gitlab.example.com.evil.test/scm/a":    false,
		"https://user@gitlab.example.com/scm/a":         false,
		"https://gitlab.example.com/scm/../x":           false,
		"https://gitlab.example.com/scm/%2e%2e/x":       false,
		"https://gitlab.example.com/scm/a%2Fb":          false,
		"https://gitlab.example.com/scm/a b":            false,
		"https://gitlab.example.com/scm/a)[x](y":        false,
		"javascript:alert(1)":                           false,
		"//gitlab.example.com/scm/a":                    false,
	} {
		if _, ok := a.link(link); ok != want {
			t.Errorf("link(%q) = %v, want %v", link, ok, want)
		}
	}
	for _, address := range []string{"", "gitlab.example.com", "https://other.example.com"} {
		ev, err := Normalise(sample(t, "merge_request"), Options{SourceKey: "main", Address: address})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(ev.Data.ForStorage()), "gitlab.example.com/") {
			t.Errorf("address %q kept a link: %s", address, ev.Data.ForStorage())
		}
	}
}

func TestSizeLimit(t *testing.T) {
	big := strings.Repeat("\x01", maxText)
	ev := normalise(t, edited(t, "pipeline", func(v map[string]any) {
		jobs := make([]any, maxJobs+100)
		for i := range jobs {
			jobs[i] = map[string]any{"id": i, "name": strings.Repeat("j", maxName), "stage": strings.Repeat("s", maxName)}
		}
		v["builds"], v["bridges"] = jobs, jobs
		v["commit"].(map[string]any)["message"] = big
	}))
	if !ev.Shortened || len(ev.Data.ForStorage()) > MaxData {
		t.Fatalf("shortened = %v, size = %d", ev.Shortened, len(ev.Data.ForStorage()))
	}
	doc := parse(t, ev.Data.ForStorage())
	if at(doc, "gitlab.shortened") != true || at(doc, "payload.builds") != nil || at(doc, "payload.commit.id") != sha2 {
		t.Errorf("shortened event: %.500s", ev.Data.ForStorage())
	}

	// Text alone over the limit is cut.
	ev = normalise(t, edited(t, "note", func(v map[string]any) {
		v["object_attributes"].(map[string]any)["note"] = big
		mr := v["merge_request"].(map[string]any)
		mr["description"] = big
		mr["last_commit"].(map[string]any)["message"] = big
	}))
	if !ev.Shortened || len(ev.Data.ForStorage()) > MaxData || at(parse(t, ev.Data.ForStorage()), "payload.object_attributes.note") == nil {
		t.Fatalf("shortened = %v, size = %d", ev.Shortened, len(ev.Data.ForStorage()))
	}
}

// filtered runs Filter for a reader that may see the listed projects.
func filtered(t *testing.T, ev *Event, projects ...string) map[string]any {
	t.Helper()
	data, err := ev.Data.Filter(func(p string) bool { return slices.Contains(projects, p) })
	if err != nil {
		t.Fatal(err)
	}
	doc := parse(t, data)
	if _, ok := doc[refsKey]; ok {
		t.Fatalf("marks left: %s", data)
	}
	return doc
}

func TestUpstreamPipeline(t *testing.T) {
	upstream := func(project string) func(map[string]any) {
		return func(v map[string]any) {
			v["source_pipeline"] = map[string]any{"pipeline_id": 9030, "job_id": 9401, "bridge_id": 9402, "project": map[string]any{
				"id": 41, "path_with_namespace": project, "web_url": "https://gitlab.example.com/" + project}}
			if a, ok := v["object_attributes"].(map[string]any); ok {
				a["root_pipeline_id"] = 9000
			}
		}
	}
	for _, name := range []string{"pipeline", "build"} {
		ev := normalise(t, edited(t, name, upstream("secret/upstream")))
		data, err := ev.Data.Filter(func(string) bool { return false })
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range []string{"secret/", "upstream", "9030", "9401", "9402", "9000"} {
			if strings.Contains(string(data), s) {
				t.Errorf("%s: %q left: %s", name, s, data)
			}
		}
		granted := filtered(t, ev, "secret/upstream")
		if at(granted, "payload.source_pipeline.pipeline_id") != 9030.0 ||
			at(granted, "payload.source_pipeline.project.web_url") == nil {
			t.Errorf("%s: granted upstream removed: %v", name, granted)
		}
		// An upstream in the event's own project needs no grant.
		own := filtered(t, normalise(t, edited(t, name, upstream("acme/tools/widgets"))))
		if at(own, "payload.source_pipeline.job_id") != 9401.0 {
			t.Errorf("%s: own upstream removed: %v", name, own)
		}
	}
	// A root pipeline that is not this one, with no upstream in the body.
	ev := normalise(t, edited(t, "pipeline", func(v map[string]any) {
		v["object_attributes"].(map[string]any)["root_pipeline_id"] = 9000
	}))
	if at(filtered(t, ev), "payload.object_attributes.root_pipeline_id") != nil {
		t.Error("foreign root pipeline id kept")
	}
	if at(filtered(t, normalise(t, sample(t, "pipeline"))), "payload.object_attributes.root_pipeline_id") != 31.0 {
		t.Error("own root pipeline id removed")
	}
}

func TestForkMergeRequest(t *testing.T) {
	forkURL := "https://gitlab.example.com/carol/widgets-fork"
	fork := func(key string) func(map[string]any) {
		return func(v map[string]any) {
			mr := v[key].(map[string]any)
			mr["source_project_id"] = 99
			mr["source"] = map[string]any{"id": 99, "name": "Forked", "namespace": "Carol",
				"path_with_namespace": "carol/widgets-fork", "web_url": forkURL}
			mr["last_commit"].(map[string]any)["url"] = forkURL + "/-/commit/" + sha2
		}
	}
	for name, key := range map[string]string{"merge_request": "object_attributes", "note": "merge_request"} {
		ev := normalise(t, edited(t, name, fork(key)))
		data, err := ev.Data.Filter(func(string) bool { return false })
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range []string{"carol", "Carol", "Forked", ":99"} {
			if strings.Contains(string(data), s) {
				t.Errorf("%s: %q left: %s", name, s, data)
			}
		}
		doc := parse(t, data)
		if at(doc, "payload."+key+".source_branch") != "oil" || at(doc, "payload."+key+".last_commit.id") != sha2 {
			t.Errorf("%s: branch or commit removed: %s", name, data)
		}
		granted := filtered(t, ev, "carol/widgets-fork")
		if at(granted, "payload."+key+".source.web_url") != forkURL || at(granted, "payload."+key+".last_commit.url") == nil {
			t.Errorf("%s: granted fork removed: %v", name, granted)
		}
	}
	// A pipeline's merge request names the fork by ID only, which no grant can accept.
	ev := normalise(t, edited(t, "pipeline", func(v map[string]any) {
		v["merge_request"] = map[string]any{"iid": 1, "source_project_id": 99, "target_project_id": 7}
	}))
	doc := filtered(t, ev, "carol/widgets-fork")
	if at(doc, "payload.merge_request.source_project_id") != nil || at(doc, "payload.merge_request.target_project_id") != 7.0 {
		t.Errorf("pipeline merge request: %v", doc)
	}
}

func TestForeignLinks(t *testing.T) {
	ev := normalise(t, edited(t, "issue", func(v map[string]any) {
		v["object_attributes"].(map[string]any)["url"] = "https://gitlab.example.com/other/thing/-/issues/1"
		v["project"].(map[string]any)["web_url"] = "https://gitlab.example.com/acme/tools/widgets-private"
	}))
	doc := filtered(t, ev)
	if at(doc, "resource.url") != nil || at(doc, "payload.object_attributes.url") != nil || at(doc, "payload.project.web_url") != nil {
		t.Errorf("foreign links kept: %v", doc)
	}
	if doc = filtered(t, ev, "other/thing"); at(doc, "resource.url") == nil || at(doc, "payload.project.web_url") != nil {
		t.Errorf("granted link: %v", doc)
	}
}

// The fork runs its merge request's pipeline, so the merge request in the body is the upstream project's.
func TestForkPipelineMergeRequest(t *testing.T) {
	const upstreamURL = "https://gitlab.example.com/secret/upstream/-/merge_requests/4"
	pipeline := func(target any, url string, noProjectID bool) *Event {
		return normalise(t, edited(t, "pipeline", func(v map[string]any) {
			mr := map[string]any{"id": 90210, "iid": 4, "title": "PRIVATE TITLE", "state": "opened", "target_branch": "private-branch",
				"source_branch": "oil", "source_project_id": 7}
			if target != nil {
				mr["target_project_id"] = target
			}
			if url != "" {
				mr["url"] = url
			}
			v["merge_request"] = mr
			if noProjectID {
				delete(v["project"].(map[string]any), "id")
				delete(v, "project_id")
			}
		}))
	}
	for name, c := range map[string]struct {
		ev    *Event
		grant string // keeps the merge request; empty when none can
	}{
		"other target":                {pipeline(8888, upstreamURL, false), "secret/upstream"},
		"other target, no link":       {pipeline(8888, "", false), ""},
		"other target, own link":      {pipeline(8888, web+"/-/merge_requests/4", false), ""},
		"other target, other host":    {pipeline(8888, "https://other.example.com/secret/upstream/-/merge_requests/4", false), ""},
		"no target, foreign link":     {pipeline(nil, upstreamURL, false), "secret/upstream"},
		"no project ID, foreign link": {pipeline(8888, upstreamURL, true), "secret/upstream"},
		"no project ID and no link":   {pipeline(8888, "", true), ""},
		"not a merge request address": {pipeline(8888, "https://gitlab.example.com/secret/upstream", false), ""},
		"target is a string":          {pipeline("7", upstreamURL, false), "secret/upstream"},
		"target is zero, own link":    {pipeline(0, web+"/-/merge_requests/4", false), ""},
		"target is negative, no link": {pipeline(-7, "", false), ""},
		"target is a fraction":        {pipeline(7.5, "", false), ""},
		"target is an object":         {pipeline(map[string]any{"id": 7}, web+"/-/merge_requests/4", false), ""},
	} {
		doc := filtered(t, c.ev)
		if mr := at(doc, "payload.merge_request"); mr != nil {
			t.Errorf("%s: merge request left: %v", name, mr)
		}
		if at(doc, "payload.object_attributes.ref") != "main" {
			t.Errorf("%s: pipeline removed: %v", name, doc)
		}
		if c.grant != "" {
			if at(filtered(t, c.ev, c.grant), "payload.merge_request.title") != "PRIVATE TITLE" {
				t.Errorf("%s: granted merge request removed", name)
			}
		} else if at(filtered(t, c.ev, "secret/upstream", "acme/tools/widgets"), "payload.merge_request") != nil {
			t.Errorf("%s: a grant kept a merge request of an unnamed project", name)
		}
	}
	for name, ev := range map[string]*Event{
		"own target":            pipeline(7, web+"/-/merge_requests/4", false),
		"no target, own link":   pipeline(nil, web+"/-/merge_requests/4", false),
		"no project ID, own":    pipeline(7, web+"/-/merge_requests/4", true),
		"no target and no link": pipeline(nil, "", false),
	} {
		if at(filtered(t, ev), "payload.merge_request.title") != "PRIVATE TITLE" {
			t.Errorf("%s: own merge request removed", name)
		}
	}
}

// A body without project.id names its project in project_id, which also decides whose a referenced merge request is.
func TestProjectIDFallback(t *testing.T) {
	ev := normalise(t, edited(t, "note", func(v map[string]any) { delete(v["project"].(map[string]any), "id") }))
	doc := filtered(t, ev)
	if ev.ProjectID != 7 || at(doc, "repository.id") != 7.0 {
		t.Errorf("project ID = %d, repository %v", ev.ProjectID, at(doc, "repository"))
	}
	if at(doc, "payload.merge_request.source_project_id") != 7.0 {
		t.Errorf("own source removed: %v", at(doc, "payload.merge_request"))
	}
}

func TestLeadingDot(t *testing.T) {
	for _, project := range []string{"acme/.github", ".acme/x"} {
		ev := normalise(t, edited(t, "issue", func(v map[string]any) {
			v["project"].(map[string]any)["path_with_namespace"] = project
			v["object_attributes"].(map[string]any)["url"] = "https://gitlab.example.com/" + project + "/-/issues/1"
			v["user"].(map[string]any)["username"] = ".alice"
		}))
		doc := filtered(t, ev)
		if ev.Project != project || at(doc, "actor.login") != ".alice" || at(doc, "resource.url") == nil {
			t.Errorf("%s: %v", project, doc)
		}
		// As another project it is named by the mark, so a grant can keep it.
		ev = normalise(t, edited(t, "pipeline", func(v map[string]any) {
			v["source_pipeline"] = map[string]any{"pipeline_id": 9030, "project": map[string]any{"path_with_namespace": project}}
		}))
		if at(filtered(t, ev, project), "payload.source_pipeline.pipeline_id") != 9030.0 {
			t.Errorf("%s: granted upstream removed", project)
		}
	}
	for _, login := range []string{".", "..", "-alice"} {
		ev := normalise(t, edited(t, "issue", func(v map[string]any) { v["user"].(map[string]any)["username"] = login }))
		if got := at(filtered(t, ev), "actor.login"); got != "" {
			t.Errorf("login %q kept as %v", login, got)
		}
	}
}

func TestDamagedMarks(t *testing.T) {
	for _, marks := range []string{`"x"`, `{}`, `null`, `["x"]`, `[{}]`, `[{"drop":"payload"}]`, `[{"drop":[]}]`,
		`[{"drop":[1]}]`, `[{"drop":[""]}]`, `[{"project":1,"drop":["payload"]}]`,
		`[{"project":"a/b","drop":["payload"]},{"project":"a/b"}]`} {
		data, err := FromStorage([]byte(`{"payload":{"a":1},"refs":` + marks + `}`)).Filter(func(string) bool { return true })
		if !errors.Is(err, errMarks) || data != nil {
			t.Errorf("%s: data = %s, err = %v", marks, data, err)
		}
	}
}

// What is stored filters the same after it was read back.
func TestStored(t *testing.T) {
	ev := normalise(t, sample(t, "pipeline"))
	keep := func(string) bool { return false }
	want, err := ev.Data.Filter(keep)
	if err != nil {
		t.Fatal(err)
	}
	got, err := FromStorage(ev.Data.ForStorage()).Filter(keep)
	if err != nil || !bytes.Equal(got, want) {
		t.Errorf("after storage: %s, %v", got, err)
	}
}

func TestFailedJobs(t *testing.T) {
	ev := normalise(t, edited(t, "pipeline", func(v map[string]any) {
		job := func(name, status string, allowed bool) map[string]any {
			return map[string]any{"name": name, "status": status, "allow_failure": allowed}
		}
		builds := []any{job("passed", "success", false), job("optional", "failed", true), job("", "failed", false)}
		for i := range maxFailedJobs {
			builds = append(builds, job("unit"+strconv.Itoa(i), "failed", false))
		}
		v["builds"], v["bridges"] = builds, []any{job("downstream", "failed", false)}
	}))
	got, _ := at(filtered(t, ev), "payload.failed_jobs").(string)
	if !strings.HasPrefix(got, "unit0, unit1, ") || !strings.HasSuffix(got, "unit19 and 1 more") {
		t.Errorf("failed_jobs = %q", got)
	}
	ev = normalise(t, edited(t, "pipeline", func(v map[string]any) { v["builds"] = []any{} }))
	if got := at(filtered(t, ev), "payload.failed_jobs"); got != nil {
		t.Errorf("failed_jobs = %v without a failed job", got)
	}
}

// The highest job ID orders the events of a retried pipeline, the jobs that are not kept included.
func TestLatestJobID(t *testing.T) {
	ev := normalise(t, edited(t, "pipeline", func(v map[string]any) {
		jobs := make([]any, maxJobs+1)
		for i := range jobs {
			jobs[i] = map[string]any{"id": i + 1}
		}
		v["builds"], v["bridges"] = jobs, []any{map[string]any{"id": 4}}
	}))
	if got := fmt.Sprint(at(filtered(t, ev), "payload.latest_job_id")); got != strconv.Itoa(maxJobs+1) {
		t.Errorf("latest_job_id = %s", got)
	}
	ev = normalise(t, edited(t, "pipeline", func(v map[string]any) { v["builds"], v["bridges"] = []any{}, nil }))
	if got := at(filtered(t, ev), "payload.latest_job_id"); got != nil {
		t.Errorf("latest_job_id = %v without jobs", got)
	}
}

func TestTooManyJobs(t *testing.T) {
	for _, key := range []string{"builds", "bridges"} {
		for _, n := range []int{maxJobs, maxJobs + 1} {
			ev := normalise(t, edited(t, "pipeline", func(v map[string]any) {
				jobs := make([]any, n)
				for i := range jobs {
					jobs[i] = map[string]any{"id": i}
				}
				v[key] = jobs
			}))
			doc := filtered(t, ev)
			kept, _ := at(doc, "payload."+key).([]any)
			over := n > maxJobs
			if len(kept) != maxJobs || ev.Shortened != over || (at(doc, "gitlab.shortened") == true) != over {
				t.Errorf("%s of %d: kept %d, shortened %v", key, n, len(kept), ev.Shortened)
			}
		}
	}
}

func TestNumberLength(t *testing.T) {
	for n, want := range map[int]bool{32: true, 33: false} {
		body := `{"object_kind":"pipeline","project":{"path_with_namespace":"a/b"},"object_attributes":{"duration":` +
			strings.Repeat("1", n) + "}}"
		ev := normalise(t, []byte(body))
		if got := at(filtered(t, ev), "payload.object_attributes.duration") != nil; got != want {
			t.Errorf("number of %d characters kept = %v, want %v", n, got, want)
		}
	}
}

func TestTruncate(t *testing.T) {
	for n, want := range map[int]string{0: "", 1: "a", 2: "a", 3: "a", 4: "a€", 5: "a€"} {
		if got := truncate("a€", n); got != want {
			t.Errorf("truncate(%d) = %q, want %q", n, got, want)
		}
	}
}
