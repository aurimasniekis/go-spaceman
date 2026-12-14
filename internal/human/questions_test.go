package human

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
)

const questionsReq = `{"questions":[
 {"id":"db","prompt":"Which database?","options":["sqlite","postgres"],"required":true},
 {"id":"tags","prompt":"Which extras?","options":["a","b","c"],"multi":true,"default":["a"]},
 {"id":"other","prompt":"Pick or type","options":["x","y"],"allow_text":true},
 {"id":"why","prompt":"Why?"}]}`

func TestQuestionsRequestValidation(t *testing.T) {
	t.Parallel()
	many := make([]string, 51)
	for i := range many {
		many[i] = fmt.Sprintf(`{"id":"q%d","prompt":"p"}`, i)
	}
	cases := map[string]string{
		"empty":            `{"questions":[]}`,
		"none":             `{}`,
		"too many":         `{"questions":[` + strings.Join(many, ",") + `]}`,
		"no id":            `{"questions":[{"prompt":"p"}]}`,
		"bad id":           `{"questions":[{"id":"a b","prompt":"p"}]}`,
		"duplicate id":     `{"questions":[{"id":"a","prompt":"p"},{"id":"a","prompt":"q"}]}`,
		"no prompt":        `{"questions":[{"id":"a","prompt":" "}]}`,
		"multi no options": `{"questions":[{"id":"a","prompt":"p","multi":true}]}`,
		"duplicate option": `{"questions":[{"id":"a","prompt":"p","options":["x","x"]}]}`,
		"default unknown":  `{"questions":[{"id":"a","prompt":"p","options":["x","y"],"default":["z"]}]}`,
		"two defaults":     `{"questions":[{"id":"a","prompt":"p","options":["x","y"],"default":["x","y"]}]}`,
		"long default":     `{"questions":[{"id":"a","prompt":"p","default":["` + strings.Repeat("x", 2001) + `"]}]}`,
		"unknown field":    `{"questions":[{"id":"a","prompt":"p","bogus":1}]}`,
		"other type field": `{"options":["x"]}`,
	}
	for name, raw := range cases {
		if _, _, err := validateRequest(TypeQuestions, json.RawMessage(raw)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	out, blocking, err := validateRequest(TypeQuestions, json.RawMessage(questionsReq))
	if err != nil || !blocking {
		t.Fatalf("valid request: %v %v", err, blocking)
	}
	var r QuestionsRequest
	_ = json.Unmarshal(out, &r)
	if !r.Questions[3].AllowText || r.Questions[0].AllowText {
		t.Fatalf("a question without options is free text: %+v", r.Questions)
	}
}

func TestQuestionsResponse(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	a := f.create(CreateInput{Type: TypeQuestions, Title: "Design", Request: json.RawMessage(questionsReq)})
	bad := []map[string]QuestionAnswer{
		nil, // nothing answered
		{"db": {Choices: []string{"sqlite"}}, "nope": {Text: "x"}},                   // unknown id
		{"db": {Choices: []string{"mysql"}}},                                         // not an option
		{"db": {Choices: []string{"sqlite", "postgres"}}},                            // single choice only
		{"db": {Choices: []string{"sqlite"}, Text: "free"}},                          // no typed text allowed
		{"tags": {Choices: []string{"a"}}},                                           // required db missing
		{"db": {Choices: []string{"sqlite"}}, "tags": {Choices: []string{"a", "a"}}}, // twice
		{"db": {Choices: []string{"sqlite"}}, "why": {Choices: []string{"q"}}},       // choices on free text
	}
	for i, ans := range bad {
		_, err := f.svc.Respond(f.ctx, op, "spc_a", a.ID, a.Version, RespondInput{Outcome: "answered", Response: Response{Answers: ans}})
		if apperr.CodeOf(err) != apperr.CodeInvalid {
			t.Errorf("bad answer %d: got %v", i, err)
		}
	}
	_, err := f.svc.Respond(f.ctx, op, "spc_a", a.ID, a.Version, RespondInput{Outcome: "answered", Response: Response{Answer: "text", Answers: map[string]QuestionAnswer{"db": {Choices: []string{"sqlite"}}}}})
	code(t, err, apperr.CodeInvalid)
	got, err := f.svc.Respond(f.ctx, op, "spc_a", a.ID, a.Version, RespondInput{Outcome: "answered", Response: Response{Answers: map[string]QuestionAnswer{
		"db":    {Choices: []string{"postgres"}},
		"tags":  {Choices: []string{"a", "c"}},
		"other": {Text: "  custom  "},
		"why":   {},
	}}})
	must(t, err)
	var resp Response
	must(t, json.Unmarshal(got.Response, &resp))
	if got.Status != Resolved || len(resp.Answers) != 3 || resp.Answers["other"].Text != "custom" || len(resp.Answers["tags"].Choices) != 2 {
		t.Fatalf("answered: %s", got.Response)
	}
	// Other types take no answers.
	q := f.create(CreateInput{Type: TypeQuestion, Title: "x"})
	_, err = f.svc.Respond(f.ctx, op, "spc_a", q.ID, q.Version, RespondInput{Outcome: "answered", Response: Response{Answer: "a", Answers: map[string]QuestionAnswer{"x": {Text: "y"}}}})
	code(t, err, apperr.CodeInvalid)
}
