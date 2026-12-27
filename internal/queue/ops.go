package queue

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/outbox"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// mutate runs fn on a fresh snapshot inside a write transaction, checking the task's version when version > 0.
func (svc *Service) mutate(ctx context.Context, name, spaceID, id string, version int64, fn func(tx *store.Tx, sn *snapshot, t *Task) error) (*Task, error) {
	err := svc.s.W().TxNamed(ctx, name, func(tx *store.Tx) error {
		sn, err := svc.load(ctx, tx.Q, spaceID)
		if err != nil {
			return err
		}
		t := sn.byID[id]
		if t == nil {
			return errNotFound
		}
		if version > 0 && t.Version != version {
			return apperr.New(apperr.CodePrecondition, "the task changed since version %d (now %d)", version, t.Version)
		}
		return fn(tx, sn, t)
	})
	if err != nil {
		return nil, err
	}
	return svc.Get(ctx, spaceID, id)
}

// MoveInput places a task: before or after a sibling, or at the top or bottom of its siblings.
type MoveInput struct {
	BeforeID string
	AfterID  string
	To       string // "top" or "bottom"
}

// Move places a task by an operator. The placement is authoritative: it marks the task manual, so policy and duplicate
// triggers never move it again, and reordering never stops work (SM-QUEUE-001/002/009). A version above zero is the
// card's expected version: a task that changed since is a precondition failure; zero places it regardless.
func (svc *Service) Move(ctx context.Context, actor audit.Actor, spaceID, id string, version int64, in MoveInput) (*Task, error) {
	return svc.mutate(ctx, "queue.move", spaceID, id, version, func(tx *store.Tx, sn *snapshot, t *Task) error {
		var others []db.Task
		for _, s := range sn.siblings(t.ParentID) {
			if s.ID != t.ID {
				others = append(others, s)
			}
		}
		idx := -1
		switch {
		case in.To == "top":
			idx = 0
		case in.To == "bottom":
			idx = len(others)
		case in.BeforeID != "" || in.AfterID != "":
			ref := in.BeforeID
			if ref == "" {
				ref = in.AfterID
			}
			for i, s := range others {
				if s.ID == ref {
					idx = i
					if in.AfterID != "" {
						idx = i + 1
					}
				}
			}
			if idx < 0 {
				return apperr.New(apperr.CodeInvalid, "%q is not a sibling of this task", ref)
			}
		default:
			return apperr.New(apperr.CodeInvalid, "give before_id, after_id or to (top or bottom)")
		}
		rank, err := rankAt(ctx, tx, others, idx)
		if err != nil {
			return err
		}
		if err := tx.Q.SetTaskRank(ctx, db.SetTaskRankParams{Rank: rank, ManualPosition: 1, Bump: 1, Now: tx.NowMicros(), ID: t.ID}); err != nil {
			return err
		}
		if err := svc.changes.Record(ctx, tx, spaceID, "task", t.ID, "updated", t.Version+1); err != nil {
			return err
		}
		_, err = svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: "task.moved", Target: audit.Target{Type: "task", ID: t.ID},
			Details: map[string]any{"space_id": spaceID, "from": t.Position, "to": idx + 1, "status": t.Status}})
		return err
	})
}

// Escalate raises a task to urgent. It moves the task to the top only when the space's policy allows escalation to
// reorder (SM-QUEUE-002: escalation changes placement only through explicit policy).
func (svc *Service) Escalate(ctx context.Context, actor audit.Actor, spaceID, id, reason string) (*Task, error) {
	return svc.mutate(ctx, "queue.escalate", spaceID, id, 0, func(tx *store.Tx, sn *snapshot, t *Task) error {
		ex, _ := json.Marshal(t.Exclusions)
		if _, err := tx.Q.UpdateTaskFields(ctx, db.UpdateTaskFieldsParams{Title: t.Title, Objective: t.Objective, Acceptance: t.Acceptance, Priority: "urgent",
			ExclusionsJson: string(ex), AssigneeRole: t.AssigneeRole, AssigneeRun: t.AssigneeRun, Workspace: t.Workspace, Now: tx.NowMicros(), ID: t.ID, Version: t.Version}); err != nil {
			return err
		}
		moved := false
		if sn.policy.EscalationReorders {
			var others []db.Task
			for _, s := range sn.siblings(t.ParentID) {
				if s.ID != t.ID {
					others = append(others, s)
				}
			}
			rank, err := rankAt(ctx, tx, others, 0)
			if err != nil {
				return err
			}
			if err := tx.Q.SetTaskRank(ctx, db.SetTaskRankParams{Rank: rank, ManualPosition: 0, Bump: 0, Now: tx.NowMicros(), ID: t.ID}); err != nil {
				return err
			}
			moved = true
		}
		if err := svc.changes.Record(ctx, tx, spaceID, "task", t.ID, "updated", t.Version+1); err != nil {
			return err
		}
		_, err := svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: "task.escalated", Target: audit.Target{Type: "task", ID: t.ID},
			Details: map[string]any{"space_id": spaceID, "reason": reason, "moved_to_top": moved}})
		return err
	})
}

// UpdateInput edits a task's description and assignment.
type UpdateInput struct {
	Title, Objective, Acceptance, Priority string
	Exclusions                             []string
	AssigneeRole, AssigneeRun, Workspace   string
}

// Update edits a task (optimistic on version).
func (svc *Service) Update(ctx context.Context, actor audit.Actor, spaceID, id string, version int64, in UpdateInput) (*Task, error) {
	c := CreateInput{Title: in.Title, Objective: in.Objective, Acceptance: in.Acceptance, Priority: in.Priority, Exclusions: in.Exclusions}
	if err := c.validate(); err != nil {
		return nil, err
	}
	if in.Exclusions == nil {
		in.Exclusions = []string{}
	}
	return svc.mutate(ctx, "queue.update", spaceID, id, version, func(tx *store.Tx, _ *snapshot, t *Task) error {
		// SM-CTRL-004: a reassignment never points a task at another space's run. (An ID no run has is kept as given.)
		if in.AssigneeRun != "" && in.AssigneeRun != t.AssigneeRun {
			r, err := tx.Q.GetRun(ctx, in.AssigneeRun)
			if err == nil && r.SpaceID != spaceID {
				return apperr.New(apperr.CodeInvalid, "assignee run %q is not a run of this space", in.AssigneeRun)
			} else if err == nil && r.Kind == proto.KindInquiry {
				return apperr.New(apperr.CodeForbidden, "run %q is an inquiry run, which takes no tasks", in.AssigneeRun)
			} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		ex, _ := json.Marshal(in.Exclusions)
		if _, err := tx.Q.UpdateTaskFields(ctx, db.UpdateTaskFieldsParams{Title: c.Title, Objective: in.Objective, Acceptance: in.Acceptance, Priority: c.Priority,
			ExclusionsJson: string(ex), AssigneeRole: in.AssigneeRole, AssigneeRun: in.AssigneeRun, Workspace: in.Workspace, Now: tx.NowMicros(), ID: t.ID,
			Version: version}); err != nil {
			return err
		}
		if err := svc.changes.Record(ctx, tx, spaceID, "task", t.ID, "updated", version+1); err != nil {
			return err
		}
		// A run parked at a usage limit on this task no longer comes back for it once the task is given to another run.
		if in.AssigneeRun != t.AssigneeRun {
			if err := svc.settleLimitWaitsTx(ctx, tx, actor, t.ID, t.Status, in.AssigneeRun); err != nil {
				return err
			}
		}
		details := map[string]any{"space_id": spaceID, "priority": c.Priority}
		if in.AssigneeRole != t.AssigneeRole || in.AssigneeRun != t.AssigneeRun {
			details["assignee_role"], details["assignee_run"] = in.AssigneeRole, in.AssigneeRun
			details["previous_assignee_role"], details["previous_assignee_run"] = t.AssigneeRole, t.AssigneeRun
		}
		_, err := svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: "task.updated", Target: audit.Target{Type: "task", ID: t.ID},
			Details: details})
		return err
	})
}

// StatusInput changes a task's state.
type StatusInput struct {
	Status string
	Reason string
	Result string
	// ControlDone lets control close a task that never had a worker (backlog or ready, never started, never
	// preempted) as done: control did the work itself. Only control's tool sets it; a result is required.
	ControlDone bool
}

// SetStatus moves a task between states (SM-QUEUE-008). Starting a task requires it to be eligible; running → ready is
// recorded as a preemption, not a failure.
func (svc *Service) SetStatus(ctx context.Context, actor audit.Actor, spaceID, id string, version int64, in StatusInput) (*Task, error) {
	if _, ok := transitions[in.Status]; !ok {
		return nil, apperr.New(apperr.CodeInvalid, "unknown status %q", in.Status)
	}
	if len(in.Reason) > 2000 || len(in.Result) > 100_000 {
		return nil, apperr.New(apperr.CodeInvalid, "reason or result too long")
	}
	from := ""
	var fx *effects
	t, err := svc.mutate(ctx, "queue.status", spaceID, id, version, func(tx *store.Tx, sn *snapshot, t *Task) error {
		from, fx = t.Status, &effects{}
		// A preempted task whose workers were let finish may still be reported for review (SM-QUEUE-009).
		finishing := from == Ready && in.Status == Review && t.PreemptedBy != ""
		// Control did the work itself: only backlog/ready → done, only for a task that never ran, only with a result.
		direct := in.ControlDone && in.Status == Done && (from == Backlog || from == Ready)
		if direct {
			if strings.TrimSpace(in.Result) == "" {
				return apperr.New(apperr.CodeInvalid, "closing a task that never ran as done needs a result saying what was done")
			}
			if t.StartedAt != nil || t.Preemptions > 0 || t.PreemptedBy != "" || t.AssigneeRun != "" || t.Kind == KindIncident {
				return apperr.New(apperr.CodePrecondition, "only an ordinary task that never had a worker run can be closed as done from %s", from)
			}
			// Work that is not yet startable is not finished either: unmet dependencies or an open human action that
			// blocks the task (control may not skip them by closing it).
			if why := sn.waitingOn(t); len(why) > 0 {
				return apperr.New(apperr.CodePrecondition, "the task cannot be closed as done: %s", why[0])
			}
		}
		if !slices.Contains(transitions[from], in.Status) && !finishing && !direct {
			return apperr.New(apperr.CodePrecondition, "a %s task cannot become %s", from, in.Status)
		}
		if in.Status == Running {
			if why := sn.why(t); len(why) > 0 {
				return apperr.New(apperr.CodePrecondition, "the task cannot start: %s", why[0])
			}
		}
		preempted := int64(0)
		if from == Running && in.Status == Ready {
			preempted = 1
		}
		result := t.Result
		if in.Result != "" {
			result = in.Result
		}
		if _, err := tx.Q.SetTaskStatus(ctx, db.SetTaskStatusParams{Status: in.Status, StatusReason: in.Reason, Result: result, Preempted: preempted,
			Now: tx.NowMicros(), MarkFinished: b2i(terminal(in.Status)), ID: t.ID, Version: t.Version}); err != nil {
			return err
		}
		if err := svc.changes.Record(ctx, tx, spaceID, "task", t.ID, "updated", t.Version+1); err != nil {
			return err
		}
		// Nor once the task is finished or back in the queue.
		if err := svc.settleLimitWaitsTx(ctx, tx, actor, t.ID, in.Status, t.AssigneeRun); err != nil {
			return err
		}
		if _, err := svc.Outbox.Enqueue(ctx, tx, outbox.Event{Depth: t.AutomationDepth, Payload: outbox.TaskStatusChanged{Task: eventTask(t), From: from, To: in.Status,
			Preempted: preempted == 1}, Correlation: t.ID}); err != nil {
			return err
		}
		if _, err := svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: "task.status", Target: audit.Target{Type: "task", ID: t.ID},
			Details: map[string]any{"space_id": spaceID, "from": from, "to": in.Status, "reason": in.Reason, "preempted": preempted == 1, "direct": direct}}); err != nil {
			return err
		}
		t.Status, t.Version = in.Status, t.Version+1
		// A preempted task that someone starts, finishes or moves elsewhere leaves its preemption: starting it resumes
		// its paused workers (SM-QUEUE-009).
		if t.PreemptedBy != "" && in.Status != Ready {
			if _, err := svc.resumeTx(ctx, tx, actor, sn, t, fx); err != nil {
				return err
			}
		}
		if t.Kind == KindIncident && terminal(in.Status) && !terminal(from) {
			return svc.incidentEndedTx(ctx, tx, actor, sn, t, fx)
		}
		return nil
	})
	if err == nil {
		svc.after(ctx, actor, fx)
	}
	if err == nil && svc.OnStatus != nil {
		svc.OnStatus(actor, t, from)
	}
	return t, err
}

func b2i(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// SetDependencies replaces a task's dependencies, rejecting cycles (SM-QUEUE-004).
func (svc *Service) SetDependencies(ctx context.Context, actor audit.Actor, spaceID, id string, dependsOn []string) (*Task, error) {
	if len(dependsOn) > 50 {
		return nil, apperr.New(apperr.CodeInvalid, "at most 50 dependencies")
	}
	return svc.mutate(ctx, "queue.dependencies", spaceID, id, 0, func(tx *store.Tx, sn *snapshot, t *Task) error {
		next := map[string][]string{}
		for k, v := range sn.deps {
			next[k] = v
		}
		next[id] = nil
		for _, d := range dependsOn {
			if sn.byID[d] == nil {
				return apperr.New(apperr.CodeInvalid, "dependency %q is not a task of this space", d)
			}
			if d == id {
				return apperr.New(apperr.CodeInvalid, "a task cannot depend on itself")
			}
			if !slices.Contains(next[id], d) {
				next[id] = append(next[id], d)
			}
		}
		if cycle := findCycle(next, id); cycle != nil {
			titles := make([]string, len(cycle))
			for i, c := range cycle {
				titles[i] = fmt.Sprintf("%q", sn.byID[c].Title)
			}
			return apperr.New(apperr.CodeInvalid, "dependency cycle: %v", titles)
		}
		if err := tx.Q.DeleteTaskDependencies(ctx, id); err != nil {
			return err
		}
		for _, d := range next[id] {
			if err := tx.Q.InsertTaskDependency(ctx, db.InsertTaskDependencyParams{TaskID: id, DependsOn: d}); err != nil {
				return err
			}
		}
		if err := svc.changes.Record(ctx, tx, spaceID, "task", id, "updated", t.Version); err != nil {
			return err
		}
		_, err := svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: "task.dependencies", Target: audit.Target{Type: "task", ID: id},
			Details: map[string]any{"space_id": spaceID, "depends_on": next[id]}})
		return err
	})
}

// findCycle returns a dependency cycle through start, or nil.
func findCycle(deps map[string][]string, start string) []string {
	var path []string
	seen := map[string]bool{}
	var visit func(n string) bool
	visit = func(n string) bool {
		path = append(path, n)
		for _, d := range deps[n] {
			if d == start {
				return true
			}
			if !seen[d] {
				seen[d] = true
				if visit(d) {
					return true
				}
			}
		}
		path = path[:len(path)-1]
		return false
	}
	if visit(start) {
		return path
	}
	return nil
}

// AddBlocker records an explicit blocker; the task is skipped (with the reason) while it is open.
func (svc *Service) AddBlocker(ctx context.Context, actor audit.Actor, spaceID, id, kind, refID, note string) (*Task, error) {
	if kind != "human_action" && kind != "external" {
		return nil, apperr.New(apperr.CodeInvalid, "kind must be human_action or external")
	}
	if kind == "human_action" && refID == "" {
		return nil, apperr.New(apperr.CodeInvalid, "a human_action blocker needs ref_id")
	}
	return svc.mutate(ctx, "queue.blocker", spaceID, id, 0, func(tx *store.Tx, _ *snapshot, t *Task) error {
		if err := tx.Q.InsertTaskBlocker(ctx, db.InsertTaskBlockerParams{ID: ids.New("blk"), TaskID: id, Kind: kind, RefID: refID, Note: note,
			CreatedAt: tx.NowMicros(), CreatedBy: actor.ID}); err != nil {
			return err
		}
		if err := svc.changes.Record(ctx, tx, spaceID, "task", id, "updated", t.Version); err != nil {
			return err
		}
		_, err := svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: "task.blocked", Target: audit.Target{Type: "task", ID: id},
			Details: map[string]any{"space_id": spaceID, "kind": kind, "ref_id": refID}})
		return err
	})
}

// ResolveBlocker closes a blocker.
func (svc *Service) ResolveBlocker(ctx context.Context, actor audit.Actor, spaceID, id, blockerID string) (*Task, error) {
	return svc.mutate(ctx, "queue.unblock", spaceID, id, 0, func(tx *store.Tx, _ *snapshot, t *Task) error {
		n, err := tx.Q.ResolveTaskBlocker(ctx, db.ResolveTaskBlockerParams{Now: sql.NullInt64{Int64: tx.NowMicros(), Valid: true}, By: actor.ID, ID: blockerID, TaskID: id})
		if err != nil {
			return err
		}
		if n == 0 {
			return apperr.New(apperr.CodeNotFound, "open blocker not found")
		}
		if err := svc.changes.Record(ctx, tx, spaceID, "task", id, "updated", t.Version); err != nil {
			return err
		}
		_, err = svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: "task.unblocked", Target: audit.Target{Type: "task", ID: id},
			Details: map[string]any{"space_id": spaceID, "blocker_id": blockerID}})
		return err
	})
}

// ResolveBlockersByRef closes every open blocker on a reference (a human action that was answered), inside the
// caller's transaction. The tasks stay in their state: control decides what happens next (SM-QUEUE-010).
func ResolveBlockersByRef(ctx context.Context, tx *store.Tx, kind, refID, by string) ([]string, error) {
	return tx.Q.ResolveBlockersByRef(ctx, db.ResolveBlockersByRefParams{Now: sql.NullInt64{Int64: tx.NowMicros(), Valid: true}, By: by, Kind: kind, RefID: refID})
}

// Next selects the highest-ordered eligible ready task and lists why higher tasks were skipped (SM-QUEUE-005). With
// record set, the decision is stored for inspection.
func (svc *Service) Next(ctx context.Context, actor audit.Actor, spaceID string, record bool) (*Selection, error) {
	sn, err := svc.load(ctx, svc.s.R(), spaceID)
	if err != nil {
		return nil, err
	}
	sel := &Selection{Skipped: []Skip{}}
	for _, t := range sn.order {
		if t.Status != Ready {
			continue
		}
		if len(t.Waiting) > 0 {
			sel.Skipped = append(sel.Skipped, Skip{TaskID: t.ID, Title: t.Title, Reason: t.Waiting[0]})
			continue
		}
		sel.Selected = t
		break
	}
	if record {
		sk, _ := json.Marshal(sel.Skipped)
		selected := ""
		if sel.Selected != nil {
			selected = sel.Selected.ID
		}
		if err := svc.s.W().TxNamed(ctx, "queue.decision", func(tx *store.Tx) error {
			return tx.Q.InsertQueueDecision(ctx, db.InsertQueueDecisionParams{SpaceID: spaceID, SelectedID: selected, SkippedJson: string(sk), At: tx.NowMicros(), By: actor.ID})
		}); err != nil {
			return nil, err
		}
	}
	return sel, nil
}

// Decision is a recorded selection.
type Decision struct {
	SelectedID string    `json:"selected_id,omitempty"`
	Skipped    []Skip    `json:"skipped"`
	At         time.Time `json:"at"`
	By         string    `json:"by"`
}

// Decisions returns recent recorded selections.
func (svc *Service) Decisions(ctx context.Context, spaceID string, limit int) ([]Decision, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := svc.s.R().ListQueueDecisions(ctx, db.ListQueueDecisionsParams{SpaceID: spaceID, Limit: int64(limit)})
	if err != nil {
		return nil, err
	}
	out := make([]Decision, 0, len(rows))
	for _, r := range rows {
		d := Decision{SelectedID: r.SelectedID, At: time.UnixMicro(r.At).UTC(), By: r.By, Skipped: []Skip{}}
		_ = json.Unmarshal([]byte(r.SkippedJson), &d.Skipped)
		out = append(out, d)
	}
	return out, nil
}

// SetPolicy replaces a space's queue policy. Omitted incident fields take their defaults (ADR-0050).
func (svc *Service) SetPolicy(ctx context.Context, actor audit.Actor, spaceID string, p Policy) (Policy, error) {
	if err := normalizePolicy(&p); err != nil {
		return Policy{}, err
	}
	triggers, _ := json.Marshal(p.IncidentTriggers)
	var fx effects
	err := svc.s.W().TxNamed(ctx, "queue.policy", func(tx *store.Tx) error {
		fx = effects{}
		if _, err := tx.Q.GetSpace(ctx, spaceID); errors.Is(err, sql.ErrNoRows) {
			return apperr.New(apperr.CodeNotFound, "space not found")
		}
		old := svc.defaultPolicy()
		if row, err := tx.Q.GetQueuePolicy(ctx, spaceID); err == nil {
			old = policyFromRow(row)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err := tx.Q.UpsertQueuePolicy(ctx, db.UpsertQueuePolicyParams{SpaceID: spaceID, MaxActive: int64(p.MaxActive), IncidentInsertion: p.IncidentInsertion,
			IncidentPreempts: b2i(p.IncidentPreempts), EscalationReorders: b2i(p.EscalationReorders), IncidentTriggersJson: string(triggers),
			IncidentUntrusted: p.IncidentUntrusted, IncidentWorkers: p.IncidentWorkers, IncidentCapacity: int64(p.IncidentCapacity),
			IncidentResume: p.IncidentResume, UpdatedAt: tx.NowMicros(), UpdatedBy: actor.ID}); err != nil {
			return err
		}
		if err := svc.changes.Record(ctx, tx, spaceID, "space", spaceID, "updated", 0); err != nil {
			return err
		}
		auditID, err := svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: "queue.policy_updated", Target: audit.Target{Type: "space", ID: spaceID},
			Details: map[string]any{"max_active": p.MaxActive, "incident_insertion": p.IncidentInsertion, "incident_preempts": p.IncidentPreempts,
				"escalation_reorders": p.EscalationReorders, "incident_triggers": p.IncidentTriggers, "incident_untrusted": p.IncidentUntrusted,
				"incident_workers": p.IncidentWorkers, "incident_capacity": p.IncidentCapacity, "incident_resume": p.IncidentResume}})
		if err != nil {
			return err
		}
		if changes := policyChanges(old, p); len(changes) > 0 {
			fx.note(spaceID, "queue-policy:"+auditID, "Queue policy changed: "+strings.Join(changes, ", "),
				"The queue policy changed ("+strings.Join(changes, "; ")+"). Work that is now eligible can be launched; see spaceman_queue_next. Audit event "+auditID+".")
		}
		return nil
	})
	if err != nil {
		return Policy{}, err
	}
	svc.after(ctx, actor, &fx)
	_, pol, err := svc.List(ctx, spaceID)
	return pol, err
}

// policyFromRow converts a stored queue policy.
func policyFromRow(p db.QueuePolicy) Policy {
	out := Policy{MaxActive: int(p.MaxActive), IncidentInsertion: p.IncidentInsertion, IncidentPreempts: p.IncidentPreempts == 1,
		EscalationReorders: p.EscalationReorders == 1, IncidentTriggers: []string{}, IncidentUntrusted: p.IncidentUntrusted,
		IncidentWorkers: p.IncidentWorkers, IncidentCapacity: int(p.IncidentCapacity), IncidentResume: p.IncidentResume, Version: p.Version}
	_ = json.Unmarshal([]byte(p.IncidentTriggersJson), &out.IncidentTriggers)
	slices.Sort(out.IncidentTriggers)
	return out
}

// policyChanges describes the fields that differ between two policies as "field old → new" (field names and values
// only, nothing else). normalizePolicy has already sorted the new triggers.
func policyChanges(o, n Policy) []string {
	var out []string
	o.IncidentTriggers = slices.Sorted(slices.Values(o.IncidentTriggers))
	add := func(name string, a, b any) {
		if a != b {
			out = append(out, fmt.Sprintf("%s %v → %v", name, a, b))
		}
	}
	add("max_active", o.MaxActive, n.MaxActive)
	add("incident_insertion", o.IncidentInsertion, n.IncidentInsertion)
	add("incident_preempts", o.IncidentPreempts, n.IncidentPreempts)
	add("escalation_reorders", o.EscalationReorders, n.EscalationReorders)
	if !slices.Equal(o.IncidentTriggers, n.IncidentTriggers) {
		out = append(out, fmt.Sprintf("incident_triggers [%s] → [%s]", strings.Join(o.IncidentTriggers, ","), strings.Join(n.IncidentTriggers, ",")))
	}
	add("incident_untrusted", o.IncidentUntrusted, n.IncidentUntrusted)
	add("incident_workers", o.IncidentWorkers, n.IncidentWorkers)
	add("incident_capacity", o.IncidentCapacity, n.IncidentCapacity)
	add("incident_resume", o.IncidentResume, n.IncidentResume)
	return out
}
