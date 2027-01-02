package api

import (
	"context"
	"net/http"
	"reflect"

	"github.com/danielgtaylor/huma/v2"

	"github.com/aurimasniekis/go-spaceman/internal/authz"
	"github.com/aurimasniekis/go-spaceman/internal/inbox"
	"github.com/aurimasniekis/go-spaceman/internal/queue"
	"github.com/aurimasniekis/go-spaceman/internal/requesterfiles"
)

// RequesterFileRules are the authorization rules of the files handed to requesters (ADR-0132). Agents hand files over; the
// lists are part of the inbox item and the task.
var RequesterFileRules = map[string]Rule{
	"take-back-requester-file": InSpace(authz.QueueWrite),
}

// hideHandlers leaves handed_over_by out of every answer that carries a task or an inbox item, unless the caller has full
// read of it (queue:read, inbox:read). It is the one place that does, for reads and writes alike: a write permission needs
// no read permission. A new answer type that carries either belongs here (TestEveryRequesterFileAnswerIsHandled).
func (d *Deps) hideHandlers(ctx huma.Context, _ string, v any) (any, error) {
	var tasks []*queue.Task
	var items []*inbox.Item
	// A handler may answer with a struct or with a pointer to it; the cases below name the pointer. The files are pointers,
	// so hiding in this copy hides in the answer.
	body := v
	if rv := reflect.ValueOf(v); rv.Kind() == reflect.Struct {
		p := reflect.New(rv.Type())
		p.Elem().Set(rv)
		body = p.Interface()
	}
	switch b := body.(type) {
	case *queue.Task:
		tasks = []*queue.Task{b}
	case *QueueOut:
		tasks = b.Tasks
	case *ResumeOut:
		tasks = []*queue.Task{b.Task}
	case *inbox.Item:
		items = []*inbox.Item{b}
	case *InboxPage:
		items = b.Items
	default:
		return v, nil
	}
	p := PrincipalFrom(ctx.Context())
	full := func(perm authz.Permission) bool {
		return d.Authz != nil && p != nil && d.Authz.AllowedAll(p.Subjects(), ctx.Param("space_id"), perm)
	}
	if len(tasks) > 0 && !full(authz.QueueRead) {
		for _, t := range tasks {
			requesterfiles.HideHandlers(t.RequesterFiles)
		}
	}
	if len(items) > 0 && !full(authz.InboxRead) {
		for _, it := range items {
			requesterfiles.HideHandlers(it.RequesterFiles)
		}
	}
	return v, nil
}

// RegisterRequesterFiles registers taking a hand-over back.
func RegisterRequesterFiles(svc *requesterfiles.Service) func(api huma.API, d *Deps) {
	return func(api huma.API, d *Deps) {
		huma.Register(api, huma.Operation{OperationID: "take-back-requester-file", Method: http.MethodDelete,
			Path:    "/spaces/{space_id}/tasks/{task_id}/requester-files/{attachment_id}",
			Summary: "Take back a file handed to the requester",
			Description: "The file leaves the task's and its inbox items' requester_files, the items list it in requester_files_taken_back, " +
				"and API tokens with attachment:read_own can no longer read it. " +
				"The attachment stays in the space, and what was downloaded stays downloaded. Only control can hand the same file over for the task again.",
			Tags: []string{"queue"}},
			func(ctx context.Context, in *struct {
				TaskPath
				AttachmentID string `path:"attachment_id" maxLength:"64"`
			}) (*struct{}, error) {
				if err := svc.TakeBack(ctx, Actor(ctx), in.SpaceID, in.TaskID, in.AttachmentID); err != nil {
					return nil, d.fail(ctx, "requester_files.take_back", err)
				}
				return nil, nil
			})
	}
}
