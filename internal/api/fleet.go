package api

import (
	"context"
	"net/http"
	"slices"

	"github.com/danielgtaylor/huma/v2"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/authz"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/gateway"
)

// FleetRules are the authorization rules of the node, space and run operations.
var FleetRules = map[string]Rule{
	"list-nodes":         Global(authz.NodeRead),
	"get-node":           Global(authz.NodeRead),
	"create-node":        StepUp(authz.NodeEnroll),
	"reissue-enrollment": StepUp(authz.NodeEnroll),
	"set-node-state":     StepUp(authz.NodeWrite),
	"drain-node":         StepUp(authz.NodeWrite),
	"lift-node-drain":    StepUp(authz.NodeWrite),
	"update-node":        Global(authz.NodeWrite),
	"set-node-capacity":  Global(authz.NodeWrite),

	"list-spaces":     FilteredRead(),
	"create-space":    Global(authz.SpaceCreate),
	"get-space":       InSpace(authz.SpaceRead),
	"update-space":    InSpace(authz.SpaceWrite),
	"set-space-state": InSpace(authz.SpaceWrite),
	"purge-space":     {Perm: authz.SpacePurge, Reauth: true, MFA: true},

	"list-runs":          InSpace(authz.RunRead),
	"get-run":            InSpace(authz.RunRead),
	"list-run-dialogs":   InSpace(authz.RunRead),
	"launch-run":         InSpace(authz.RunControl), // and run:diagnose for a diagnostic launch (checked once the kind is resolved)
	"stop-run":           InSpace(authz.RunControl),
	"restart-run":        InSpace(authz.RunControl),
	"cancel-run-restart": InSpace(authz.RunControl),
	"send-input":         InSpace(authz.RunControl),

	// Usage limits (ADR-0079). A space's holds include other spaces' open holds on its accounts, redacted to what the
	// space may know (the account and the window); the account view names every space and needs account:read.
	"list-space-usage-limits":     InSpace(authz.RunRead),
	"list-space-limit-waits":      InSpace(authz.RunRead),
	"list-space-account-switches": InSpace(authz.RunRead),
	"list-account-usage-limits":   Global(authz.AccountRead),
	// "Clear now" (decision 7): a space's own hold with the permission that launches runs there; every space's holds
	// on an account with the permission that manages accounts (accounts are global).
	"clear-space-usage-limit":    InSpace(authz.RunControl),
	"clear-account-usage-limits": Global(authz.AccountWrite),
	// A parked run's wait (decisions 5 and 6): resume it now, or give it up and its task back to the queue, with the
	// permission that launches and stops runs in the space.
	"resume-limit-wait":  InSpace(authz.RunControl),
	"release-limit-wait": InSpace(authz.RunControl),

	// Terminal takeover (takeover.go).
	"start-takeover": TakeoverRules["start-takeover"],
	"renew-takeover": TakeoverRules["renew-takeover"],
	"takeover-input": TakeoverRules["takeover-input"],
	"end-takeover":   TakeoverRules["end-takeover"],

	// Run terminal size (takeover.go, ADR-0075).
	"set-terminal-size":   TakeoverRules["set-terminal-size"],
	"clear-terminal-size": TakeoverRules["clear-terminal-size"],
}

type spaceOut struct {
	ETag string `header:"ETag"`
	Body *fleet.Space
}

func spaceResult(s *fleet.Space) *spaceOut { return &spaceOut{ETag: ETag(s.Version), Body: s} }

// SpacePath is the {space_id} parameter (exported: huma sets embedded parameter structs only when exported).
type SpacePath struct {
	SpaceID string `path:"space_id" pattern:"^spc_[0-9a-z]{26}$"`
}

// NodePath is the {node_id} parameter.
type NodePath struct {
	NodeID string `path:"node_id" pattern:"^nod_[0-9a-z]{26}$"`
}

// RunPath is the {run_id} parameter within a space.
type RunPath struct {
	SpaceID string `path:"space_id" pattern:"^spc_[0-9a-z]{26}$"`
	RunID   string `path:"run_id" pattern:"^run_[0-9a-z]{26}$"`
}

// RegisterFleet registers node, space and run operations.
func RegisterFleet(f *fleet.Service) func(api huma.API, d *Deps) {
	return func(api huma.API, d *Deps) {
		tags := []string{"nodes"}
		huma.Register(api, huma.Operation{OperationID: "list-nodes", Method: http.MethodGet, Path: "/nodes", Summary: "List nodes", Tags: tags},
			func(ctx context.Context, _ *struct{}) (*struct {
				Body struct {
					Items []*fleet.Node `json:"items"`
				}
			}, error) {
				ns, err := f.ListNodes(ctx)
				if err != nil {
					return nil, d.fail(ctx, "nodes.list", err)
				}
				out := &struct {
					Body struct {
						Items []*fleet.Node `json:"items"`
					}
				}{}
				out.Body.Items = append([]*fleet.Node{}, ns...)
				return out, nil
			})
		huma.Register(api, huma.Operation{OperationID: "get-node", Method: http.MethodGet, Path: "/nodes/{node_id}", Summary: "Get a node", Tags: tags},
			func(ctx context.Context, in *NodePath) (*struct{ Body *fleet.Node }, error) {
				n, err := f.GetNode(ctx, in.NodeID)
				if err != nil {
					return nil, d.fail(ctx, "nodes.get", err)
				}
				return &struct{ Body *fleet.Node }{Body: n}, nil
			})
		huma.Register(api, huma.Operation{OperationID: "create-node", Method: http.MethodPost, Path: "/nodes", Summary: "Register a node and issue its enrollment token",
			Tags: tags, DefaultStatus: http.StatusCreated},
			func(ctx context.Context, in *struct {
				IdempotencyKey
				Body fleet.CreateNodeInput
			}) (*struct{ Body *fleet.NodeEnrollment }, error) {
				e, _, err := Idempotent(ctx, d, "create-node", in.IdempotencyKey, in.Body, true, func() (*fleet.NodeEnrollment, error) {
					return f.CreateNode(ctx, Actor(ctx), in.Body)
				})
				if err != nil {
					return nil, d.fail(ctx, "nodes.create", err)
				}
				return &struct{ Body *fleet.NodeEnrollment }{Body: e}, nil
			})
		huma.Register(api, huma.Operation{OperationID: "update-node", Method: http.MethodPut, Path: "/nodes/{node_id}",
			Summary: "Edit a node's name, description and labels", Tags: tags},
			func(ctx context.Context, in *struct {
				NodePath
				IfMatch
				Body fleet.UpdateNodeInput
			}) (*struct{ Body *fleet.Node }, error) {
				v, err := in.Version()
				if err != nil {
					return nil, d.fail(ctx, "nodes.update", err)
				}
				n, err := f.UpdateNode(ctx, Actor(ctx), in.NodeID, v, in.Body)
				if err != nil {
					return nil, d.fail(ctx, "nodes.update", err)
				}
				return &struct{ Body *fleet.Node }{Body: n}, nil
			})
		huma.Register(api, huma.Operation{OperationID: "set-node-capacity", Method: http.MethodPut, Path: "/nodes/{node_id}/capacity",
			Summary: "Set or clear a node's capacity override",
			Description: "capacity_override replaces the capacity the node's agent reports, for every new launch; null clears it. Running " +
				"runs are never stopped. Audited.", Tags: tags},
			func(ctx context.Context, in *struct {
				NodePath
				IfMatch
				Body struct {
					CapacityOverride *int64 `json:"capacity_override" required:"true" nullable:"true" minimum:"1" maximum:"256"`
				}
			}) (*struct{ Body *fleet.Node }, error) {
				v, err := in.Version()
				if err != nil {
					return nil, d.fail(ctx, "nodes.set_capacity", err)
				}
				n, err := f.SetNodeCapacity(ctx, Actor(ctx), in.NodeID, v, in.Body.CapacityOverride)
				if err != nil {
					return nil, d.fail(ctx, "nodes.set_capacity", err)
				}
				return &struct{ Body *fleet.Node }{Body: n}, nil
			})
		huma.Register(api, huma.Operation{OperationID: "reissue-enrollment", Method: http.MethodPost, Path: "/nodes/{node_id}/enrollment",
			Summary: "Issue a new enrollment token (re-enrollment replaces the node's credentials)", Tags: tags},
			func(ctx context.Context, in *NodePath) (*struct{ Body *fleet.NodeEnrollment }, error) {
				e, err := f.ReissueEnrollment(ctx, Actor(ctx), in.NodeID)
				if err != nil {
					return nil, d.fail(ctx, "nodes.reissue", err)
				}
				return &struct{ Body *fleet.NodeEnrollment }{Body: e}, nil
			})
		huma.Register(api, huma.Operation{OperationID: "set-node-state", Method: http.MethodPost, Path: "/nodes/{node_id}/state",
			Summary: "Enable, disable or revoke a node (disable and revoke close its connection)", Tags: tags},
			func(ctx context.Context, in *struct {
				NodePath
				Body struct {
					State string `json:"state" enum:"active,disabled,revoked"`
				}
			}) (*struct{ Body *fleet.Node }, error) {
				n, err := f.SetNodeState(ctx, Actor(ctx), in.NodeID, in.Body.State)
				if err != nil {
					return nil, d.fail(ctx, "nodes.set_state", err)
				}
				return &struct{ Body *fleet.Node }{Body: n}, nil
			})
		huma.Register(api, huma.Operation{OperationID: "drain-node", Method: http.MethodPost, Path: "/nodes/{node_id}/drain",
			Summary: "Drain a node: no new runs, and its live runs go on, are parked or are stopped",
			Description: "Refuses every new launch on the node until the drain is lifted. With wait, live runs go on until they end. With park, they are " +
				"parked at their next idle point, or interrupted after 10 minutes without one, and resume with their session, worktree and task when " +
				"the drain is lifted. With stop, they are stopped and not resumed. park leaves alone, and live_runs keeps counting: knowledge-base and " +
				"dreamer runs, runs whose task is finished, runs whose terminal is taken over and runs of a relocating space. Another mode changes a " +
				"drain under way; runs already parked still resume when it is lifted. The node can be restarted when live_runs is 0. Audited.", Tags: tags},
			func(ctx context.Context, in *struct {
				NodePath
				Body struct {
					Mode   string `json:"mode" enum:"wait,park,stop"`
					Reason string `json:"reason,omitempty" maxLength:"500" doc:"Why, for the audit log"`
				}
			}) (*struct{ Body *fleet.Node }, error) {
				n, err := f.DrainNode(ctx, Actor(ctx), in.NodeID, in.Body.Mode, in.Body.Reason)
				if err != nil {
					return nil, d.fail(ctx, "nodes.drain", err)
				}
				return &struct{ Body *fleet.Node }{Body: n}, nil
			})
		huma.Register(api, huma.Operation{OperationID: "lift-node-drain", Method: http.MethodPost, Path: "/nodes/{node_id}/drain/lift",
			Summary: "Lift a node's drain: launches are admitted again and parked runs resume",
			Description: "Parked runs resume a few at a time, through every launch check. Runs the drain had not parked or stopped yet go on. " +
				"Lifting no drain changes nothing. Audited.", Tags: tags},
			func(ctx context.Context, in *NodePath) (*struct{ Body *fleet.Node }, error) {
				n, err := f.LiftNodeDrain(ctx, Actor(ctx), in.NodeID)
				if err != nil {
					return nil, d.fail(ctx, "nodes.drain_lift", err)
				}
				return &struct{ Body *fleet.Node }{Body: n}, nil
			})

		tags = []string{"spaces"}
		huma.Register(api, huma.Operation{OperationID: "list-spaces", Method: http.MethodGet, Path: "/spaces", Summary: "Spaces you can see", Tags: tags},
			func(ctx context.Context, _ *struct{}) (*struct {
				Body struct {
					Items []*fleet.Space `json:"items"`
				}
			}, error) {
				p := PrincipalFrom(ctx)
				ss, err := f.ListSpaces(ctx, func(id string) bool { return d.Authz.AllowedAll(p.Subjects(), id, authz.SpaceRead) })
				if err != nil {
					return nil, d.fail(ctx, "spaces.list", err)
				}
				out := &struct {
					Body struct {
						Items []*fleet.Space `json:"items"`
					}
				}{}
				out.Body.Items = ss
				return out, nil
			})
		huma.Register(api, huma.Operation{OperationID: "create-space", Method: http.MethodPost, Path: "/spaces", Summary: "Create a space pinned to a node",
			Tags: tags, DefaultStatus: http.StatusCreated},
			func(ctx context.Context, in *struct {
				IdempotencyKey
				Body fleet.CreateSpaceInput
			}) (*spaceOut, error) {
				s, _, err := Idempotent(ctx, d, "create-space", in.IdempotencyKey, in.Body, false, func() (*fleet.Space, error) {
					return f.CreateSpace(ctx, Actor(ctx), in.Body)
				})
				if err != nil {
					return nil, d.fail(ctx, "spaces.create", err)
				}
				return spaceResult(s), nil
			})
		huma.Register(api, huma.Operation{OperationID: "get-space", Method: http.MethodGet, Path: "/spaces/{space_id}", Summary: "Get a space", Tags: tags},
			func(ctx context.Context, in *SpacePath) (*spaceOut, error) {
				s, err := f.GetSpace(ctx, in.SpaceID)
				if err != nil {
					return nil, d.fail(ctx, "spaces.get", err)
				}
				return spaceResult(s), nil
			})
		huma.Register(api, huma.Operation{OperationID: "update-space", Method: http.MethodPut, Path: "/spaces/{space_id}", Summary: "Edit a space's profile",
			Tags: tags},
			func(ctx context.Context, in *struct {
				SpacePath
				IfMatch
				Body fleet.UpdateSpaceInput
			}) (*spaceOut, error) {
				v, err := in.Version()
				if err != nil {
					return nil, d.fail(ctx, "spaces.update", err)
				}
				s, err := f.UpdateSpace(ctx, Actor(ctx), in.SpaceID, v, in.Body)
				if err != nil {
					return nil, d.fail(ctx, "spaces.update", err)
				}
				return spaceResult(s), nil
			})
		huma.Register(api, huma.Operation{OperationID: "set-space-state", Method: http.MethodPost, Path: "/spaces/{space_id}/state",
			Summary:     "Pause (hold, interrupt, emergency), resume, archive or restore a space",
			Description: "hold admits no new work; interrupt also stops active runs politely; emergency kills them. Archiving needs no active runs.",
			Tags:        tags},
			func(ctx context.Context, in *struct {
				SpacePath
				IfMatch
				Body struct {
					State string `json:"state" enum:"active,paused,archived"`
					Mode  string `json:"mode,omitempty" enum:"hold,interrupt,emergency"`
				}
			}) (*spaceOut, error) {
				v, err := in.Version()
				if err != nil {
					return nil, d.fail(ctx, "spaces.state", err)
				}
				s, err := f.SetSpaceState(ctx, Actor(ctx), in.SpaceID, v, in.Body.State, in.Body.Mode)
				if err != nil {
					return nil, d.fail(ctx, "spaces.state", err)
				}
				return spaceResult(s), nil
			})
		huma.Register(api, huma.Operation{OperationID: "purge-space", Method: http.MethodDelete, Path: "/spaces/{space_id}",
			Summary: "Permanently delete an archived space's records (never upstream repositories)", Tags: tags, DefaultStatus: http.StatusNoContent},
			func(ctx context.Context, in *SpacePath) (*struct{}, error) {
				if err := f.PurgeSpace(ctx, Actor(ctx), in.SpaceID); err != nil {
					return nil, d.fail(ctx, "spaces.purge", err)
				}
				return &struct{}{}, nil
			})

		tags = []string{"runs"}
		huma.Register(api, huma.Operation{OperationID: "list-runs", Method: http.MethodGet, Path: "/spaces/{space_id}/runs", Summary: "A space's runs, newest first",
			Description: "Without a cursor: the newest limit runs, and every older live run on top. While there are older runs the response " +
				"holds next_cursor: pass it as cursor for the next page, which holds at most limit older runs and none the walk has returned " +
				"before. Runs launched during a walk are not part of it.",
			Tags: tags},
			func(ctx context.Context, in *struct {
				SpacePath
				Cursor  string   `query:"cursor" doc:"Opaque cursor from a previous response's next_cursor"`
				Limit   int      `query:"limit" minimum:"1" maximum:"500" default:"100" doc:"How many runs a page holds; the first page (no cursor) has every live run on top"`
				Include []string `query:"include" enum:"manifest,prompt" doc:"What lists leave out by default (GET the run for it): manifest, each run's manifest; prompt, its launch prompt and system text"`
			}) (*struct{ Body runPage }, error) {
				if in.Limit == 0 {
					in.Limit = 100
				}
				after, err := decodeRunCursor(in.Cursor)
				if err != nil {
					return nil, d.fail(ctx, "runs.list", err)
				}
				rs, next, err := f.ListRunsPage(ctx, in.SpaceID, in.Limit, after)
				if err != nil {
					return nil, d.fail(ctx, "runs.list", err)
				}
				if err := f.AttachRestartNeeded(ctx, rs...); err != nil {
					return nil, d.fail(ctx, "runs.list", err)
				}
				// A run's manifest and launch prompt and system text hold its resolved prompts: a list of hundreds of them is
				// megabytes, and the UI refetches lists on every run change.
				manifest, prompt := slices.Contains(in.Include, "manifest"), slices.Contains(in.Include, "prompt")
				for _, r := range rs {
					if !manifest {
						r.Manifest = nil
					}
					if !prompt {
						r.Launch.Prompt, r.Launch.SystemText = "", ""
					}
				}
				return &struct{ Body runPage }{Body: runPage{Items: rs, NextCursor: encodeRunCursor(next)}}, nil
			})
		huma.Register(api, huma.Operation{OperationID: "list-space-usage-limits", Method: http.MethodGet, Path: "/spaces/{space_id}/usage-limits",
			Summary: "A space's usage-limit holds",
			Description: "The holds the space's runs opened when they reached a usage limit (newest first, cleared ones included), then the open holds " +
				"other spaces opened on the accounts this space binds or the gateway it routes through: those hold this space too, and are marked " +
				"shared, without the other space's identifiers.", Tags: tags},
			func(ctx context.Context, in *SpacePath) (*struct {
				Body struct {
					Items []fleet.UsageLimit `json:"items"`
				}
			}, error) {
				ls, err := f.UsageLimits(ctx, in.SpaceID)
				if err != nil {
					return nil, d.fail(ctx, "usage_limits.list", err)
				}
				out := &struct {
					Body struct {
						Items []fleet.UsageLimit `json:"items"`
					}
				}{}
				out.Body.Items = ls
				return out, nil
			})
		huma.Register(api, huma.Operation{OperationID: "list-space-limit-waits", Method: http.MethodGet, Path: "/spaces/{space_id}/limit-waits",
			Summary: "A space's runs parked at a usage limit, waiting to resume", Tags: tags},
			func(ctx context.Context, in *SpacePath) (*struct {
				Body struct {
					Items []fleet.LimitWait `json:"items"`
				}
			}, error) {
				ws, err := f.LimitWaits(ctx, in.SpaceID)
				if err != nil {
					return nil, d.fail(ctx, "limit_waits.list", err)
				}
				out := &struct {
					Body struct {
						Items []fleet.LimitWait `json:"items"`
					}
				}{}
				out.Body.Items = ws
				return out, nil
			})
		huma.Register(api, huma.Operation{OperationID: "list-space-account-switches", Method: http.MethodGet, Path: "/spaces/{space_id}/account-switches",
			Summary: "A space's account switches",
			Description: "The runs moved to another account of their pool at a usage limit (ADR-0090), newest first, with their state and the " +
				"fixed reason of one that fell back or failed. Identifiers, kinds and times only.", Tags: tags},
			func(ctx context.Context, in *SpacePath) (*struct {
				Body struct {
					Items []fleet.AccountSwitch `json:"items"`
				}
			}, error) {
				ss, err := f.AccountSwitches(ctx, in.SpaceID)
				if err != nil {
					return nil, d.fail(ctx, "account_switches.list", err)
				}
				out := &struct {
					Body struct {
						Items []fleet.AccountSwitch `json:"items"`
					}
				}{}
				out.Body.Items = ss
				return out, nil
			})
		huma.Register(api, huma.Operation{OperationID: "resume-limit-wait", Method: http.MethodPost, Path: "/spaces/{space_id}/limit-waits/{wait_id}/resume",
			Summary: "Resume a run parked at a usage limit now",
			Description: "Resumes the parked run now, whatever its resume time, as a new run of the same instance (with its session when the space is " +
				"still on the same node); its task points at the new run. The usual checks apply: a held account (429), a full space, a paused space " +
				"or a node that isn't connected refuses it, and the wait keeps waiting. Audited.", Tags: tags},
			func(ctx context.Context, in *struct {
				SpacePath
				WaitID string `path:"wait_id" maxLength:"64"`
			}) (*struct{ Body *fleet.LimitWait }, error) {
				w, err := f.ResumeLimitWait(ctx, Actor(ctx), in.SpaceID, in.WaitID)
				if err != nil {
					return nil, d.fail(ctx, "limit_waits.resume", err)
				}
				return &struct{ Body *fleet.LimitWait }{Body: w}, nil
			})
		huma.Register(api, huma.Operation{OperationID: "release-limit-wait", Method: http.MethodPost, Path: "/spaces/{space_id}/limit-waits/{wait_id}/release",
			Summary: "Give up on a run parked at a usage limit",
			Description: "Ends the wait without resuming the run. Its task, if it is still the parked run's, goes back to the queue, ready and " +
				"unassigned, and control is told. A planned restart whose run is still alive (last_error waiting_for_idle) is refused: use " +
				"cancel-run-restart. Audited.", Tags: tags},
			func(ctx context.Context, in *struct {
				SpacePath
				WaitID string `path:"wait_id" maxLength:"64"`
			}) (*struct{ Body *fleet.LimitWait }, error) {
				w, err := f.ReleaseLimitWait(ctx, Actor(ctx), in.SpaceID, in.WaitID)
				if err != nil {
					return nil, d.fail(ctx, "limit_waits.release", err)
				}
				return &struct{ Body *fleet.LimitWait }{Body: w}, nil
			})
		huma.Register(api, huma.Operation{OperationID: "list-account-usage-limits", Method: http.MethodGet, Path: "/accounts/{account_id}/usage-limits",
			Summary: "An account's open usage-limit holds in every space", Tags: []string{"accounts"}},
			func(ctx context.Context, in *AccountPath) (*struct {
				Body struct {
					Items []fleet.UsageLimit `json:"items"`
				}
			}, error) {
				ls, err := f.AccountUsageLimits(ctx, in.AccountID)
				if err != nil {
					return nil, d.fail(ctx, "usage_limits.list", err)
				}
				out := &struct {
					Body struct {
						Items []fleet.UsageLimit `json:"items"`
					}
				}{}
				out.Body.Items = ls
				return out, nil
			})
		huma.Register(api, huma.Operation{OperationID: "clear-space-usage-limit", Method: http.MethodPost, Path: "/spaces/{space_id}/usage-limits/{limit_id}/clear",
			Summary: "Clear one of the space's usage-limit holds now",
			Description: "Clears this space's own hold (audited); its control is told. Other spaces' holds on the same account are not touched, so " +
				"launches here may still be refused: held_elsewhere says so. Clearing every space's hold on an account needs account:write " +
				"(clear-account-usage-limits).", Tags: tags},
			func(ctx context.Context, in *struct {
				SpacePath
				LimitID string `path:"limit_id" maxLength:"64"`
			}) (*struct{ Body *fleet.UsageLimitClear }, error) {
				res, err := f.ClearSpaceUsageLimit(ctx, Actor(ctx), in.SpaceID, in.LimitID)
				if err != nil {
					return nil, d.fail(ctx, "usage_limits.clear", err)
				}
				return &struct{ Body *fleet.UsageLimitClear }{Body: res}, nil
			})
		huma.Register(api, huma.Operation{OperationID: "clear-account-usage-limits", Method: http.MethodPost, Path: "/accounts/{account_id}/usage-limits/clear",
			Summary: "Clear an account's usage-limit holds in every space now",
			Description: "Clears every space's open hold on the account, of one kind or (without kind) of every kind, audited once. Each space whose " +
				"hold was cleared has its control told once.", Tags: []string{"accounts"}},
			func(ctx context.Context, in *struct {
				AccountPath
				Body struct {
					Kind string `json:"kind,omitempty" enum:"five_hour,seven_day,seven_day_opus,seven_day_sonnet,seven_day_overage_included,overage,unknown,authentication_failed,oauth_org_not_allowed,account_on_hold,billing_error" doc:"Only holds of this kind; every kind when absent"`
				} `required:"false"`
			}) (*struct{ Body *fleet.UsageLimitClear }, error) {
				res, err := f.ClearAccountUsageLimits(ctx, Actor(ctx), in.AccountID, in.Body.Kind)
				if err != nil {
					return nil, d.fail(ctx, "usage_limits.clear", err)
				}
				return &struct{ Body *fleet.UsageLimitClear }{Body: res}, nil
			})
		huma.Register(api, huma.Operation{OperationID: "get-run", Method: http.MethodGet, Path: "/spaces/{space_id}/runs/{run_id}", Summary: "Get a run", Tags: tags},
			func(ctx context.Context, in *RunPath) (*struct{ Body *fleet.Run }, error) {
				r, err := d.spaceRun(ctx, f, in.SpaceID, in.RunID)
				if err != nil {
					return nil, err
				}
				if err := f.AttachRestartNeeded(ctx, r); err != nil {
					return nil, d.fail(ctx, "runs.get", err)
				}
				return &struct{ Body *fleet.Run }{Body: r}, nil
			})
		huma.Register(api, huma.Operation{OperationID: "list-run-dialogs", Method: http.MethodGet, Path: "/spaces/{space_id}/runs/{run_id}/dialogs",
			Summary: "A run's terminal dialogs, newest first",
			Description: "The interactive dialogs the node recognised on the run's terminal (ADR-0102): the ones SpaceMan answered, and the " +
				"ones it flagged (blocked_on_dialog) with when each was cleared. The screen excerpt is not included.", Tags: tags},
			func(ctx context.Context, in *struct {
				RunPath
				Limit int `query:"limit" minimum:"1" maximum:"200" default:"50" doc:"How many of the newest dialogs to list"`
			}) (*struct {
				Body struct {
					Items []fleet.RunDialog `json:"items"`
				}
			}, error) {
				if _, err := d.spaceRun(ctx, f, in.SpaceID, in.RunID); err != nil {
					return nil, err
				}
				if in.Limit == 0 {
					in.Limit = 50
				}
				ds, err := f.RunDialogs(ctx, in.RunID, in.Limit)
				if err != nil {
					return nil, d.fail(ctx, "runs.dialogs", err)
				}
				for i := range ds {
					ds[i].Excerpt = "" // terminal text stays out of the API (it is on the notice sent to the operators)
				}
				out := struct {
					Items []fleet.RunDialog `json:"items"`
				}{Items: ds}
				return &struct {
					Body struct {
						Items []fleet.RunDialog `json:"items"`
					}
				}{Body: out}, nil
			})
		huma.Register(api, huma.Operation{OperationID: "launch-run", Method: http.MethodPost, Path: "/spaces/{space_id}/runs", Summary: "Launch a run on the space's node",
			Tags: tags, DefaultStatus: http.StatusCreated},
			func(ctx context.Context, in *struct {
				SpacePath
				IdempotencyKey
				Body fleet.LaunchInput
			}) (*struct{ Body *fleet.Run }, error) {
				r, _, err := Idempotent(ctx, d, "launch-run:"+in.SpaceID, in.IdempotencyKey, in.Body, false, func() (*fleet.Run, error) {
					li := in.Body
					li.AuthorizeKind = func(kind string) error { return d.authorizeLaunchKind(ctx, in.SpaceID, kind) }
					return f.LaunchRun(ctx, Actor(ctx), in.SpaceID, li)
				})
				if err != nil {
					return nil, d.fail(ctx, "runs.launch", err)
				}
				return &struct{ Body *fleet.Run }{Body: r}, nil
			})
		huma.Register(api, huma.Operation{OperationID: "stop-run", Method: http.MethodPost, Path: "/spaces/{space_id}/runs/{run_id}/stop", Summary: "Stop a run",
			Tags: tags},
			func(ctx context.Context, in *struct {
				RunPath
				Body struct {
					Mode   string `json:"mode,omitempty" enum:"interrupt,kill"`
					Reason string `json:"reason,omitempty" maxLength:"500"`
				}
			}) (*struct{ Body *fleet.Run }, error) {
				if _, err := d.spaceRun(ctx, f, in.SpaceID, in.RunID); err != nil {
					return nil, err
				}
				r, err := f.StopRun(ctx, Actor(ctx), in.RunID, in.Body.Mode, in.Body.Reason)
				if err != nil {
					return nil, d.fail(ctx, "runs.stop", err)
				}
				return &struct{ Body *fleet.Run }{Body: r}, nil
			})
		huma.Register(api, huma.Operation{OperationID: "restart-run", Method: http.MethodPost, Path: "/spaces/{space_id}/runs/{run_id}/restart", Summary: "Restart a run",
			Description: "Stops a live run and starts it again as a new run of the same instance, with its session (or, when it has not finished a turn, " +
				"its original prompt), worktree and task, through every launch check. With when idle (the default) the run is stopped at its next idle " +
				"point and interrupted after 10 minutes without one; with now it is interrupted at once. Returns the wait that brings the run back: " +
				"follow it to new_run_id. While its last_error is waiting_for_idle the run is still alive, and cancel-run-restart calls the restart " +
				"off. Such a restart does not stop the run while the space is paused or relocating, its node is not connected or its terminal is " +
				"taken over; its deadline moves on. now does not wait for a takeover. Repeating the request changes nothing, except that now ends " +
				"the wait for the idle point. A run whose task finishes while its restart waits is left running and not restarted: the wait ends " +
				"cancelled with task_moved. Knowledge-base and dreamer runs, and a run whose task is already finished, are refused. Audited.", Tags: tags, DefaultStatus: http.StatusAccepted},
			func(ctx context.Context, in *struct {
				RunPath
				Body struct {
					When   string `json:"when,omitempty" enum:"idle,now" doc:"idle (default) or now"`
					Reason string `json:"reason,omitempty" maxLength:"500" doc:"Why, for the audit log"`
				}
			}) (*struct{ Body *fleet.LimitWait }, error) {
				if _, err := d.spaceRun(ctx, f, in.SpaceID, in.RunID); err != nil {
					return nil, err
				}
				w, err := f.RestartRun(ctx, Actor(ctx), in.RunID, in.Body.When, in.Body.Reason)
				if err != nil {
					return nil, d.fail(ctx, "runs.restart", err)
				}
				return &struct{ Body *fleet.LimitWait }{Body: w}, nil
			})
		huma.Register(api, huma.Operation{OperationID: "cancel-run-restart", Method: http.MethodPost, Path: "/spaces/{space_id}/runs/{run_id}/restart/cancel",
			Summary: "Cancel a run's waiting restart",
			Description: "Calls off a restart that still waits for the run's idle point: the run and its task go on. It never gives a run up: once " +
				"the run is being stopped or has restarted, or when no restart is waiting, it is refused with a precondition error and nothing " +
				"changes. Returns the cancelled wait. Audited.", Tags: tags},
			func(ctx context.Context, in *RunPath) (*struct{ Body *fleet.LimitWait }, error) {
				if _, err := d.spaceRun(ctx, f, in.SpaceID, in.RunID); err != nil {
					return nil, err
				}
				w, err := f.CancelRestart(ctx, Actor(ctx), in.RunID)
				if err != nil {
					return nil, d.fail(ctx, "runs.restart_cancel", err)
				}
				return &struct{ Body *fleet.LimitWait }{Body: w}, nil
			})
		huma.Register(api, huma.Operation{OperationID: "send-input", Method: http.MethodPost, Path: "/spaces/{space_id}/runs/{run_id}/input",
			Summary: "Send safe input to a run (delivered only while the program reports idle, unless forced)", Tags: tags, DefaultStatus: http.StatusAccepted},
			func(ctx context.Context, in *struct {
				RunPath
				Body struct {
					Text  string `json:"text" minLength:"1" maxLength:"65536"`
					Force bool   `json:"force,omitempty"`
				}
			}) (*struct{}, error) {
				if _, err := d.spaceRun(ctx, f, in.SpaceID, in.RunID); err != nil {
					return nil, err
				}
				if err := f.SendInput(ctx, Actor(ctx), in.RunID, in.Body.Text, in.Body.Force); err != nil {
					return nil, d.fail(ctx, "runs.input", err)
				}
				return &struct{}{}, nil
			})
		registerTakeover(api, d, f)
	}
}

// spaceRun returns a run only when it belongs to the space in the path (authorization is per space).
func (d *Deps) spaceRun(ctx context.Context, f *fleet.Service, spaceID, runID string) (*fleet.Run, error) {
	r, err := f.GetRun(ctx, runID)
	if err != nil || r.SpaceID != spaceID {
		return nil, newProblem(http.StatusNotFound, "not_found", "run not found", nil)
	}
	return r, nil
}

// authorizeLaunchKind checks the caller may launch a run of the resolved kind. launch-run needs run:control; a
// diagnostic launch (the kind may come from the space role) also needs run:diagnose (SM-CTRL-004, ADR-0050). An
// agent's SpaceMan MCP call (an internal principal), or a call through the external MCP endpoint, launches a diagnostic
// run only when that call was approved as dangerous (gateway.WithApprovedCall, set by the gateway or the endpoint): both
// class a call by its arguments, and this checks the kind as resolved, so a space role of diagnostic kind can't slip
// past the approval (ADR-0063).
func (d *Deps) authorizeLaunchKind(ctx context.Context, spaceID, kind string) error {
	if kind != "diagnostic" {
		return nil
	}
	p := PrincipalFrom(ctx)
	if d.Authz == nil || p == nil || !d.Authz.AllowedAll(p.Subjects(), spaceID, authz.RunDiag) {
		return apperr.New(apperr.CodeForbidden, "diagnostic launches need run:diagnose")
	}
	if p.ViaMCP() && gateway.ApprovedCall(ctx) != "launch-run" {
		return apperr.New(apperr.CodeForbidden,
			"a diagnostic launch through SpaceMan MCP needs a person's approval: call launch_run with kind \"diagnostic\" so it is gated")
	}
	return nil
}
