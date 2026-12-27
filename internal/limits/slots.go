package limits

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/obs/metrics"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// Fair sharing of a node's worker slots (ADR-0131). A launch by control or of a parked run that finds no slot is
// recorded as its space's slot request. Whenever a slot may have come free, dealSlots says whose turn it is; that space
// gets a hold: its parked run is resumed, or its control is told, and the space's next launch uses it. A launch asks the
// same function in its own transaction, so it never takes a slot that is somebody else's turn.

const (
	// slotHoldFor is how long a free slot is held for the space whose turn it is.
	slotHoldFor = 5 * time.Minute
	// slotRequestMax ends a request nothing came of.
	slotRequestMax = 24 * time.Hour
	// slotPass repairs a lost wake while spaces wait.
	slotPass = time.Minute
	// slotsUncapped stands for the capacity of a node without a known one: everybody who waits there can start.
	slotsUncapped = 1 << 30
)

// slotJob is the node_slots job's in-memory state.
type slotJob struct {
	mu sync.Mutex
	// due asks for a pass now; last is when the latest one ran, moveEnds when the earliest claim of a move it saw ends.
	due            bool
	last, moveEnds time.Time
	// renewed is set once the holds that were open when central started have their full time again.
	renewed bool
}

// WakeSlots asks for a pass of the node_slots job: something changed that can free a slot or let a waiting space launch.
// It never blocks and costs nothing while no space waits.
func (svc *Service) WakeSlots() {
	svc.slots.mu.Lock()
	svc.slots.due = true
	svc.slots.mu.Unlock()
	if svc.OnChange != nil {
		svc.OnChange()
	}
}

// NextSlots is when the node_slots job is next due: zero while no space waits for a slot.
func (svc *Service) NextSlots(ctx context.Context) (time.Time, error) {
	r, err := svc.s.R().NextNodeSlotRequest(ctx)
	if err == nil {
		svc.Metrics.NodeSlotRequests(r.Requests)
	}
	if err != nil || r.Requests == 0 {
		return time.Time{}, err
	}
	svc.slots.mu.Lock()
	defer svc.slots.mu.Unlock()
	now := svc.clock.Now()
	if svc.slots.due || svc.slots.last.IsZero() {
		return now, nil
	}
	next := svc.slots.last.Add(slotPass)
	for _, at := range []time.Time{fromMicros(r.HoldUntil), fromMicros(r.Since).Add(slotRequestMax), svc.slots.moveEnds} {
		if at.After(svc.slots.last) && at.Before(next) {
			next = at
		}
	}
	return next, nil
}

// SlotsDue is the node_slots job: it ends holds and requests whose time is over and gives free slots to the spaces
// whose turn it is, one transaction per node with a waiting space. It returns how many requests changed.
func (svc *Service) SlotsDue(ctx context.Context) (int, error) {
	next, err := svc.NextSlots(ctx)
	if err != nil || next.IsZero() || next.After(svc.clock.Now()) {
		return 0, err
	}
	nodes, err := svc.s.R().ListNodesWithSlotRequests(ctx)
	if err != nil {
		return 0, err
	}
	// Cleared before anything is read: a wake from now on gets its own pass.
	svc.slots.mu.Lock()
	svc.slots.due, svc.slots.last, svc.slots.moveEnds = false, svc.clock.Now(), time.Time{}
	svc.slots.mu.Unlock()
	changed := 0
	var errs []error
	for _, id := range nodes {
		n := 0
		err := svc.s.W().TxNamed(ctx, "limits.node_slots", func(tx *store.Tx) error {
			n = 0
			ns, err := svc.loadSlots(ctx, tx, id)
			if err != nil {
				return err
			}
			if err := ns.endOver(ctx, slotCaller{}); err != nil {
				return err
			}
			if _, err := ns.deal(ctx, slotCaller{}); err != nil {
				return err
			}
			n = ns.changed
			return nil
		})
		changed += n
		if err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		svc.slots.mu.Lock()
		svc.slots.due = true
		svc.slots.mu.Unlock()
	}
	return changed, errors.Join(errs...)
}

// nodeSlots are the worker slots of one node as one write transaction sees them.
type nodeSlots struct {
	svc *Service
	// tx is the write transaction; nil for a view, which only reads.
	tx       *store.Tx
	q        *db.Queries
	now      time.Time
	nodeID   string
	capacity int64 // 0: the node has no known capacity, so nothing is dealt
	draining bool
	runs     []db.ListLiveWorkRunsOnNodeRow
	moves    []slotClaim
	reserved map[string]int
	requests []*db.ListNodeSlotRequestsRow
	// parked are the waits of the parked runs that wait for a slot, per space, the longest wait first.
	parked  map[string][]string
	changed int
	// seen is who fits, per space, as a view has found it; a view changes nothing, so it is read once.
	seen map[string]bool
}

// slotCaller is the launch that asks for a slot. The zero value is the job.
type slotCaller struct {
	space string
	// waitID is the wait of the parked run being resumed ("": another launch).
	waitID string
	// control is a launch by the space's control.
	control bool
}

func (svc *Service) loadSlots(ctx context.Context, tx *store.Tx, nodeID string) (*nodeSlots, error) {
	// Nobody could use a hold while central was down: the ones open at its start get their full time again.
	svc.slots.mu.Lock()
	renewed := svc.slots.renewed
	svc.slots.mu.Unlock()
	if !renewed {
		if _, err := tx.Q.RenewNodeSlotHolds(ctx, micros(tx.Now.Add(slotHoldFor))); err != nil {
			return nil, err
		}
		tx.AfterCommit(func() {
			svc.slots.mu.Lock()
			svc.slots.renewed = true
			svc.slots.mu.Unlock()
		})
	}
	n, err := svc.readSlots(ctx, tx.Q, tx.Now, nodeID)
	if err != nil {
		return nil, err
	}
	n.tx = tx
	svc.slots.mu.Lock()
	defer svc.slots.mu.Unlock()
	for _, m := range n.moves {
		if ends := fromMicros(m.Since).Add(fleet.MoveKeepsSlot); svc.slots.moveEnds.IsZero() || ends.Before(svc.slots.moveEnds) {
			svc.slots.moveEnds = ends
		}
	}
	return n, nil
}

// readSlots reads what the deal of one node depends on. It writes nothing.
func (svc *Service) readSlots(ctx context.Context, q *db.Queries, now time.Time, nodeID string) (*nodeSlots, error) {
	n := &nodeSlots{svc: svc, q: q, now: now, nodeID: nodeID, reserved: map[string]int{}, parked: map[string][]string{}}
	node, err := q.GetNode(ctx, nodeID)
	if errors.Is(err, sql.ErrNoRows) {
		return n, nil
	} else if err != nil {
		return nil, err
	}
	n.draining = node.DrainMode != ""
	n.capacity = node.Capacity
	if node.CapacityOverride.Valid {
		n.capacity = node.CapacityOverride.Int64
	}
	if n.runs, err = q.ListLiveWorkRunsOnNode(ctx, nodeID); err != nil {
		return nil, err
	}
	rows, err := q.ListNodeSlotRequests(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	for i := range rows {
		n.requests = append(n.requests, &rows[i])
	}
	moves, err := q.ListNodeSlotMoves(ctx, db.ListNodeSlotMovesParams{NodeID: nodeID, After: now.Add(-fleet.MoveKeepsSlot).UnixMicro()})
	if err != nil {
		return nil, err
	}
	for _, m := range moves {
		n.moves = append(n.moves, slotClaim{ID: m.ID, Space: m.SpaceID, Since: m.Since})
	}
	waits, err := q.ListNodeFullWaits(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	for _, w := range waits {
		n.parked[w.SpaceID] = append(n.parked[w.SpaceID], w.ID)
	}
	res, err := q.ListNodeSlotReservations(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	for _, r := range res {
		n.reserved[r.SpaceID] = int(r.Slots)
	}
	return n, nil
}

func (n *nodeSlots) request(space string) *db.ListNodeSlotRequestsRow {
	for _, r := range n.requests {
		if r.SpaceID == space {
			return r
		}
	}
	return nil
}

// moving counts the space's moves with an open claim. They count against the space's own limit (decision 3): the runs
// are about to be live again.
func (n *nodeSlots) moving(space string) int {
	c := 0
	for _, m := range n.moves {
		if m.Space == space {
			c++
		}
	}
	return c
}

func (n *nodeSlots) isMove(waitID string) bool {
	return waitID != "" && slices.ContainsFunc(n.moves, func(m slotClaim) bool { return m.ID == waitID })
}

func (n *nodeSlots) save(ctx context.Context, r *db.ListNodeSlotRequestsRow) error {
	n.changed++
	return n.tx.Q.UpdateNodeSlotRequest(ctx, db.UpdateNodeSlotRequestParams{Since: r.Since, ControlAsked: r.ControlAsked, Holds: r.Holds,
		HoldUntil: r.HoldUntil, HoldWaitID: r.HoldWaitID, SpaceID: r.SpaceID})
}

func (n *nodeSlots) end(ctx context.Context, r *db.ListNodeSlotRequestsRow, outcome metrics.SlotOutcome) error {
	n.changed++
	n.tx.AfterCommit(func() { n.svc.Metrics.NodeSlotRequestEnded(outcome) })
	n.requests = slices.DeleteFunc(n.requests, func(o *db.ListNodeSlotRequestsRow) bool { return o.SpaceID == r.SpaceID })
	return n.tx.Q.DeleteNodeSlotRequest(ctx, r.SpaceID)
}

// over says whether a request's time is over, with the outcome it is counted by ("": it isn't) and what control is told.
func (n *nodeSlots) over(r *db.ListNodeSlotRequestsRow) (outcome metrics.SlotOutcome, why string) {
	now := n.now.UnixMicro()
	switch {
	case r.SpaceState == "archived" || r.ControlAsked == 0 && len(n.parked[r.SpaceID]) == 0:
		return metrics.SlotRemoved, ""
	case r.HoldUntil.Valid && r.HoldUntil.Int64 <= now:
		return metrics.SlotMissed, fmt.Sprintf("The worker slot held for this space until %s was not used and went on.", slotTime(r.HoldUntil.Int64))
	case !r.HoldUntil.Valid && r.Since+slotRequestMax.Microseconds() <= now:
		return metrics.SlotExpired, "No worker slot came free for this space in 24 hours."
	}
	return "", ""
}

// countUnused counts how long the request's open hold has kept a slot that nobody used, once the change commits.
func (n *nodeSlots) countUnused(r *db.ListNodeSlotRequestsRow) {
	held := min(max(n.now.Sub(fromMicros(r.HoldUntil.Int64).Add(-slotHoldFor)), 0), slotHoldFor)
	n.tx.AfterCommit(func() { n.svc.Metrics.NodeSlotUnusedHold(held) })
}

// endOver ends the requests whose time is over: nobody of the space waits any more, its hold ran out unused (one miss
// ends the request, decision 4), or no slot came free in 24 hours. Control is told when it had asked itself, unless it is
// the caller, which learns the outcome from its launch. A parked run that missed its hold asks again at its next retry.
func (n *nodeSlots) endOver(ctx context.Context, c slotCaller) error {
	for _, r := range slices.Clone(n.requests) {
		outcome, why := n.over(r)
		if outcome == "" {
			continue
		}
		if r.HoldUntil.Valid {
			n.countUnused(r)
		}
		if err := n.end(ctx, r, outcome); err != nil {
			return err
		}
		if why == "" || r.ControlAsked == 0 || c.control && c.space == r.SpaceID {
			continue
		}
		if err := n.tell(ctx, r, "ended", "Your place for a worker slot has ended",
			why+" Your place has ended. If you still have work, launch the worker again: it starts, or your new place is recorded."); err != nil {
			return err
		}
	}
	return nil
}

func (n *nodeSlots) tell(ctx context.Context, r *db.ListNodeSlotRequestsRow, what, subject, body string) error {
	if n.svc.NotifyControlTx == nil {
		return nil
	}
	_, err := n.svc.NotifyControlTx(ctx, n.tx, r.SpaceID, fmt.Sprintf("node-slot:%s:%d:%s", r.ID, r.Holds, what), subject, body)
	return err
}

// deal deals the node's free slots with the caller among the waiting and stores what that changes for the other
// spaces' holds. The caller's own request is left to it: it knows whether its launch starts.
func (n *nodeSlots) deal(ctx context.Context, c slotCaller) (slotDeal, error) {
	// A move's resume takes its own slot and never the hold of its space (decision 4).
	caller := c.space
	if n.isMove(c.waitID) {
		caller = ""
	}
	d, err := n.plan(ctx, caller, true)
	if err != nil {
		return d, err
	}
	for _, r := range n.requests {
		if r.SpaceID == caller {
			continue
		}
		switch held := r.HoldUntil.Valid; {
		case d.Holds[r.SpaceID] && !held:
			err = n.hold(ctx, r)
		case d.Holds[r.SpaceID]:
			err = n.passOn(ctx, r)
		case held:
			err = n.takeBack(ctx, r)
		}
		if err != nil {
			return d, err
		}
	}
	return d, nil
}

// plan is the deal as things stand, with caller (a space, or "") among the waiting; it stores nothing. waiting false
// leaves the waiting spaces out: what the moves, the open holds and the reservations keep.
func (n *nodeSlots) plan(ctx context.Context, caller string, waiting bool) (slotDeal, error) {
	st := slotState{Capacity: int(n.capacity), Live: map[string]int{}, Moves: n.moves, Reserved: n.reserved}
	if n.capacity <= 0 {
		st.Capacity = slotsUncapped
	}
	for _, r := range n.runs {
		st.Live[r.SpaceID]++
	}
	// Whether a space with a request can launch now, its budget apart; read once per space.
	fits := map[string]bool{}
	canFit := func(space string) (bool, error) {
		ok, known := fits[space]
		if known {
			return ok, nil
		}
		ok, err := n.canFit(ctx, n.request(space))
		fits[space] = ok
		return ok, err
	}
	for _, r := range n.requests {
		claim := slotClaim{ID: r.ID, Space: r.SpaceID, Since: r.Since}
		if !r.HoldUntil.Valid {
			st.Waiting = append(st.Waiting, claim)
			continue
		}
		if r.SpaceID != caller {
			if ok, err := canFit(r.SpaceID); err != nil {
				return slotDeal{}, err
			} else if !ok {
				continue // it can't come: the hold is taken back below, the place kept
			}
		}
		claim.Since = r.HoldUntil.Int64
		st.Holds = append(st.Holds, claim)
	}
	if !waiting {
		st.Waiting = nil
	} else if caller != "" && n.request(caller) == nil {
		st.Waiting = append(st.Waiting, slotClaim{Space: caller, Since: n.now.UnixMicro()})
	}
	return dealSlots(st, func(space string) (bool, error) {
		if space == caller {
			return true, nil // checked before
		}
		if ok, err := canFit(space); err != nil || !ok {
			return false, err
		}
		// Reading a budget means reading 24 hours of usage, so it comes last, for the space about to get the slot only.
		v, err := n.svc.For(ctx, n.q, space)
		if err != nil {
			return false, err
		}
		b, err := n.svc.budget(ctx, n.q, space, v)
		return err == nil && b.State != BudgetExceeded, err
	})
}

// fits reports whether a waiting space can launch now (decision 3), its budget apart.
func (n *nodeSlots) fits(ctx context.Context, r *db.ListNodeSlotRequestsRow) (bool, error) {
	if n.draining || r.SpaceState != "active" || r.Relocating != 0 {
		return false, nil
	}
	lease, err := n.q.GetLease(ctx, r.SpaceID)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (lease.State != "active" || !n.now.Before(fromMicros(lease.ExpiresAt)) || lease.NodeID != n.nodeID) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	v, err := n.svc.For(ctx, n.q, r.SpaceID)
	if err != nil {
		return false, err
	}
	live, err := n.q.ListLiveWorkRunsInSpace(ctx, r.SpaceID)
	if err != nil {
		return false, err
	}
	if int64(len(live)+n.moving(r.SpaceID)) >= v.Get(ConcurrentRuns) {
		return false, nil
	}
	if len(n.parked[r.SpaceID]) > 0 {
		return true, nil
	}
	return n.controlCanUse(ctx, r)
}

// canFit is fits, remembered by a view: each waiting space's place reads who else fits.
func (n *nodeSlots) canFit(ctx context.Context, r *db.ListNodeSlotRequestsRow) (bool, error) {
	if n.tx != nil {
		return n.fits(ctx, r)
	}
	ok, known := n.seen[r.SpaceID]
	if known {
		return ok, nil
	}
	ok, err := n.fits(ctx, r)
	if err != nil {
		return false, err
	}
	if n.seen == nil {
		n.seen = map[string]bool{}
	}
	n.seen[r.SpaceID] = ok
	return ok, nil
}

// controlCanUse reports whether the space's control waits for a slot and would react to a message: while it is parked
// or live at a usage limit it wouldn't.
func (n *nodeSlots) controlCanUse(ctx context.Context, r *db.ListNodeSlotRequestsRow) (bool, error) {
	if r.ControlAsked == 0 {
		return false, nil
	}
	at, err := fleet.ControlAtLimit(ctx, n.q, r.SpaceID)
	return err == nil && !at, err
}

// hold gives the space a hold: its parked run that has waited longest is resumed, or, with none, control is told.
func (n *nodeSlots) hold(ctx context.Context, r *db.ListNodeSlotRequestsRow) error {
	r.Holds++
	r.HoldUntil, r.HoldWaitID = micros(n.tx.Now.Add(slotHoldFor)), ""
	if waits := n.parked[r.SpaceID]; len(waits) > 0 {
		r.HoldWaitID = waits[0]
	}
	if err := n.save(ctx, r); err != nil {
		return err
	}
	svc, space, wait := n.svc, r.SpaceID, r.HoldWaitID
	n.tx.AfterCommit(func() {
		svc.log.Info("worker slot held", slog.String("space.id", space), slog.String("node.id", n.nodeID), slog.String("limit_wait.id", wait))
		if svc.OnChange != nil {
			svc.OnChange()
		}
	})
	if wait == "" {
		return n.tell(ctx, r, "held", "A worker slot is held for this space", fmt.Sprintf("A worker slot is held for this space until %s. Launch the "+
			"worker you want with spaceman_worker_launch; it can be another task than before. If you don't, the slot goes to the next space and your "+
			"place ends. If you have more ready tasks, launch the next one right after it; if it is refused, your new place is recorded.",
			slotTime(r.HoldUntil.Int64)))
	}
	w, err := n.tx.Q.GetLimitWait(ctx, wait)
	if err != nil {
		return err
	}
	// A wait whose resume is under way isn't due: its refusal, if it is one, finds the hold (fleet, slotWaitTx).
	if k, err := n.tx.Q.WakeNodeFullWait(ctx, db.WakeNodeFullWaitParams{Now: n.tx.NowMicros(), ID: wait}); err != nil || k == 0 {
		return err
	}
	return svc.changes.Record(ctx, n.tx, space, "limit_wait", wait, "updated", w.Version+1)
}

// passOn gives an open hold to somebody else of the same space when the one it was given to no longer waits for it: a
// parked run whose resume was refused for another reason, or a control that is at its usage limit now.
func (n *nodeSlots) passOn(ctx context.Context, r *db.ListNodeSlotRequestsRow) error {
	waits := n.parked[r.SpaceID]
	if r.HoldWaitID != "" {
		if slices.Contains(waits, r.HoldWaitID) {
			return nil
		}
		return n.hold(ctx, r)
	}
	if len(waits) == 0 {
		return nil
	}
	if ok, err := n.controlCanUse(ctx, r); err != nil || ok {
		return err
	}
	return n.hold(ctx, r)
}

// takeBack ends a hold the space can't use now. Its place is kept: that is no miss.
func (n *nodeSlots) takeBack(ctx context.Context, r *db.ListNodeSlotRequestsRow) error {
	if !r.HoldUntil.Valid {
		return nil
	}
	n.countUnused(r)
	r.HoldUntil, r.HoldWaitID = sql.NullInt64{}, ""
	return n.save(ctx, r)
}

// used ends the caller's request: its launch starts. When somebody else of the space still waits (control beside a
// parked run, a second parked run), the request stays, dated from this launch.
func (n *nodeSlots) used(ctx context.Context, c slotCaller) error {
	r := n.request(c.space)
	if r == nil {
		return nil
	}
	if c.control {
		r.ControlAsked = 0
	}
	others := slices.ContainsFunc(n.parked[c.space], func(id string) bool { return id != c.waitID })
	waited := n.now.Sub(fromMicros(r.Since))
	// What stays of the request may get the next free slot at once, so the job looks now.
	n.tx.AfterCommit(func() {
		n.svc.Metrics.NodeSlotWaited(waited)
		n.svc.WakeSlots()
	})
	if r.ControlAsked == 0 && !others {
		return n.end(ctx, r, metrics.SlotUsed)
	}
	r.Since, r.HoldUntil, r.HoldWaitID = n.tx.NowMicros(), sql.NullInt64{}, ""
	return n.save(ctx, r)
}

// refused records the place of a refused launch by control or of a parked run. Asking again changes nothing. It
// returns since when the space waits.
func (n *nodeSlots) refused(ctx context.Context, c slotCaller) (int64, error) {
	if c.waitID != "" && !slices.Contains(n.parked[c.space], c.waitID) {
		if err := n.tx.Q.MarkLimitWaitNodeFull(ctx, db.MarkLimitWaitNodeFullParams{Now: n.tx.NowMicros(), ID: c.waitID}); err != nil {
			return 0, err
		}
	}
	asked := int64(0)
	if c.control {
		asked = 1
	}
	r := n.request(c.space)
	if r == nil {
		n.changed++
		since := n.tx.NowMicros()
		return since, n.tx.Q.InsertNodeSlotRequest(ctx, db.InsertNodeSlotRequestParams{SpaceID: c.space, ID: ids.New(ids.SlotRequest), Since: since,
			ControlAsked: asked})
	}
	// A hold that got no slot (the capacity went down) is taken back. A refused move leaves its space's hold to the deal.
	if r.ControlAsked < asked || r.HoldUntil.Valid && !n.isMove(c.waitID) {
		r.ControlAsked = max(r.ControlAsked, asked)
		if r.HoldUntil.Valid && !n.isMove(c.waitID) {
			n.countUnused(r)
		}
		r.HoldUntil, r.HoldWaitID = sql.NullInt64{}, ""
		return r.Since, n.save(ctx, r)
	}
	return r.Since, nil
}

// takeSlot admits a worker or diagnostic launch the space's own limit and budget allow, or refuses it because the node
// has no slot for the space now. The refusal of control or of a parked run commits (fleet.KeepOnRefusal): it has
// recorded the space's place. Any other refusal changes nothing.
func (n *nodeSlots) takeSlot(ctx context.Context, c slotCaller) error {
	if n.capacity <= 0 {
		return n.used(ctx, c) // no capacity, no order: only a request from before is over
	}
	if err := n.endOver(ctx, c); err != nil {
		return err
	}
	d, err := n.deal(ctx, c)
	if err != nil {
		return err
	}
	switch {
	case n.isMove(c.waitID):
		if d.Moves[c.waitID] {
			return nil
		}
	case d.Holds[c.space]:
		return n.used(ctx, c)
	}
	own, others := []countedRun(nil), 0
	for _, r := range n.runs {
		if r.SpaceID != c.space {
			others++ // only counted, never named: this space's caller may not see them
			continue
		}
		own = append(own, countedRun{r.ID, r.Kind, r.Role, r.Observed})
	}
	refusal := func(next string) error {
		return fleet.NodeFull(apperr.New(apperr.CodeRateLimited, "%s: the space's node has no free worker slot for this space now (capacity %d: %d used by other "+
			"spaces, %d by this space, %d held, reserved or kept for restarting runs). This space's runs: %s. %s. %s", fleet.WaitNodeFull, n.capacity, others,
			len(own), max(n.capacity-int64(len(n.runs)), 0), describeRuns(own), notCounted, next))
	}
	if !c.control && c.waitID == "" {
		return refusal("Nothing was recorded; try again later")
	}
	since, err := n.refused(ctx, c)
	if err != nil {
		return err
	}
	if n.changed > 0 {
		n.tx.AfterCommit(n.svc.WakeSlots)
	}
	ahead, err := n.ahead(ctx, c.space, since)
	if err != nil {
		return err
	}
	kept := n.keptFrom(c.space, d.Kept)
	if c.waitID != "" {
		return fleet.KeepOnRefusal(refusal("SpaceMan resumes the parked run when a slot is held for it; " + turn(ahead, kept, "it")))
	}
	return fleet.KeepOnRefusal(refusal(fmt.Sprintf("Your request is recorded since %s; %s. Don't ask again and don't wait in a loop: go on with "+
		"other work or end your turn, and SpaceMan messages you when a slot is held for you", slotTime(since), turn(ahead, kept, "you"))))
}

// turn says who goes before the refused (whom: "you" or "it"), and what reservations keep from it (keptFrom).
func turn(ahead int64, kept, whom string) string {
	before := fmt.Sprintf("%d spaces go before %s", ahead, whom)
	switch ahead {
	case 0:
		before = "no space goes before " + whom
	case 1:
		before = "1 space goes before " + whom
	}
	switch {
	case kept == keptAll:
		return "all of the node's slots are reserved for other spaces, so none is held for " + whom + " until a reservation changes"
	case kept == keptFree && ahead == 0:
		return "the free slots are reserved for other spaces, and " + before
	}
	return before
}

// overBudget takes the open hold of a space back whose launch its budget refuses, so that the hold doesn't run out as a
// miss: the space keeps its place, and its budget is checked again before the next hold.
func (n *nodeSlots) overBudget(ctx context.Context, c slotCaller, refusal error) error {
	r := n.request(c.space)
	if n.isMove(c.waitID) || r == nil || !r.HoldUntil.Valid || r.HoldUntil.Int64 <= n.tx.NowMicros() {
		return refusal
	}
	if err := n.takeBack(ctx, r); err != nil {
		return err
	}
	n.tx.AfterCommit(n.svc.WakeSlots)
	return fleet.KeepOnRefusal(refusal)
}

func callerOf(a fleet.Admission) slotCaller {
	return slotCaller{space: a.SpaceID, waitID: a.LimitWaitID, control: a.LimitWaitID == "" && a.Actor.Type == audit.ActorAgent}
}

func slotTime(us int64) string { return fromMicros(us).Format("15:04 UTC") }

func micros(t time.Time) sql.NullInt64 { return sql.NullInt64{Int64: t.UnixMicro(), Valid: true} }
