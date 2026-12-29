package api

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/aurimasniekis/go-spaceman/internal/authz"
	"github.com/aurimasniekis/go-spaceman/internal/requesterfiles"
)

// RequesterFileRules are the authorization rules of the files handed to requesters (ADR-0132). Agents hand files over; the
// lists are part of the inbox item and the task.
var RequesterFileRules = map[string]Rule{
	"take-back-requester-file": InSpace(authz.QueueWrite),
}

// RegisterRequesterFiles registers taking a hand-over back.
func RegisterRequesterFiles(svc *requesterfiles.Service) func(api huma.API, d *Deps) {
	return func(api huma.API, d *Deps) {
		huma.Register(api, huma.Operation{OperationID: "take-back-requester-file", Method: http.MethodDelete,
			Path:    "/spaces/{space_id}/tasks/{task_id}/requester-files/{attachment_id}",
			Summary: "Take back a file handed to the requester",
			Description: "The file leaves the task's and its inbox items' requester_files, and API tokens with attachment:read_own can no longer read it. " +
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
