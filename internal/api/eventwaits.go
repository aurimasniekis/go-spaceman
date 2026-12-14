package api

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/aurimasniekis/go-spaceman/internal/authz"
	"github.com/aurimasniekis/go-spaceman/internal/eventwaits"
)

// EventWaitRules are the authorization rules of event waits (ADR-0123 §10): reading is run:read, cancelling is run:control.
var EventWaitRules = map[string]Rule{
	"list-event-waits":  InSpace(authz.RunRead),
	"get-event-wait":    InSpace(authz.RunRead),
	"cancel-event-wait": InSpace(authz.RunControl),
}

// EventWaitPath identifies an event wait of a space.
type EventWaitPath struct {
	SpaceID string `path:"space_id" pattern:"^spc_[0-9a-z]{26}$"`
	WaitID  string `path:"wait_id" pattern:"^ewt_[0-9a-z]{26}$"`
}

type eventWaitOut struct {
	ETag string `header:"ETag"`
	Body *eventwaits.Wait
}

// RegisterEventWaits registers the event wait operations.
func RegisterEventWaits(svc *eventwaits.Service) func(api huma.API, d *Deps) {
	return func(api huma.API, d *Deps) {
		tags := []string{"event-waits"}
		huma.Register(api, huma.Operation{OperationID: "list-event-waits", Method: http.MethodGet, Path: "/spaces/{space_id}/event-waits",
			Summary: "The space's event waits (open, and resolved ones for 30 days), newest first",
			Description: "An event wait is an agent's request to be woken when a CI result, pull request event or subscribed event arrives " +
				"(ADR-0123). Filter by the run that created the wait and by state.", Tags: tags},
			func(ctx context.Context, in *struct {
				SpacePath
				RunID string `query:"run_id" maxLength:"64" doc:"Only waits this run created"`
				State string `query:"state" enum:"open,matched,timed_out,uncovered,cancelled,error" doc:"Only waits in this state"`
			}) (*struct {
				Body struct {
					Items []*eventwaits.Wait `json:"items"`
				}
			}, error) {
				ws, err := svc.List(ctx, in.SpaceID, eventwaits.ListOptions{RunID: in.RunID, OpenOnly: in.State == eventwaits.StateOpen})
				if err != nil {
					return nil, d.fail(ctx, "eventwaits.list", err)
				}
				out := &struct {
					Body struct {
						Items []*eventwaits.Wait `json:"items"`
					}
				}{}
				out.Body.Items = make([]*eventwaits.Wait, 0, len(ws))
				for _, w := range ws {
					if in.State == "" || w.State == in.State {
						out.Body.Items = append(out.Body.Items, w)
					}
				}
				return out, nil
			})
		huma.Register(api, huma.Operation{OperationID: "get-event-wait", Method: http.MethodGet, Path: "/spaces/{space_id}/event-waits/{wait_id}",
			Summary: "One event wait with its progress and outcome", Tags: tags},
			func(ctx context.Context, in *EventWaitPath) (*eventWaitOut, error) {
				w, err := svc.Get(ctx, in.SpaceID, in.WaitID)
				if err != nil {
					return nil, d.fail(ctx, "eventwaits.get", err)
				}
				return &eventWaitOut{ETag: ETag(w.Version), Body: w}, nil
			})
		huma.Register(api, huma.Operation{OperationID: "cancel-event-wait", Method: http.MethodPost, Path: "/spaces/{space_id}/event-waits/{wait_id}/cancel",
			Summary: "Cancel an open event wait",
			Description: "The agent gets no result message. A wait that is no longer open answers 412. With If-Match the cancel applies only " +
				"to that version of the wait.", Tags: tags},
			func(ctx context.Context, in *struct {
				EventWaitPath
				OptionalIfMatch
			}) (*eventWaitOut, error) {
				v, err := optionalVersion(in.OptionalIfMatch)
				if err != nil {
					return nil, d.fail(ctx, "eventwaits.cancel", err)
				}
				w, err := svc.Cancel(ctx, Actor(ctx), in.SpaceID, in.WaitID, eventwaits.CancelOptions{Version: v, Reason: "operator"})
				if err != nil {
					return nil, d.fail(ctx, "eventwaits.cancel", err)
				}
				return &eventWaitOut{ETag: ETag(w.Version), Body: w}, nil
			})
	}
}
