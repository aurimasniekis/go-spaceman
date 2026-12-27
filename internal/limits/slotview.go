package limits

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// What people read and set about the sharing of a node's worker slots (ADR-0131, SM-LIMIT-007, SM-LIMIT-011).

// MaxReservedSlots is the most worker slots one space can have reserved on a node, the largest capacity there is.
const MaxReservedSlots = 256

// NodeSlots are a node's worker slots: what they are used for and which spaces have, reserve or wait for them.
type NodeSlots struct {
	NodeID   string `json:"node_id"`
	Version  int64  `json:"version" doc:"The node's version, the If-Match of a change to a reservation"`
	Capacity int64  `json:"capacity" doc:"Effective capacity; 0: not known, so nothing is shared"`
	Used     int64  `json:"used" doc:"Live worker and diagnostic runs"`
	Moving   int64  `json:"moving" doc:"Slots kept for runs SpaceMan is restarting or moving"`
	Held     int64  `json:"held" doc:"Slots held for a space whose turn it is"`
	Reserved int64  `json:"reserved" doc:"Unused reserved slots, which stay empty"`
	Free     int64  `json:"free" doc:"Slots the next launch can take"`
	// ReservedTotal can exceed Capacity when the capacity was lowered after the reservations were set.
	ReservedTotal int64           `json:"reserved_total" doc:"Sum of the reservations that count now"`
	Spaces        []NodeSlotSpace `json:"spaces" doc:"Spaces with slots in use, a reservation or a request"`
}

// NodeSlotSpace is one space's part of a node's worker slots.
type NodeSlotSpace struct {
	SpaceID       string `json:"space_id"`
	Name          string `json:"name"`
	Slug          string `json:"slug"`
	InUse         int64  `json:"in_use" doc:"Slots in use, those kept for its restarting runs included"`
	ReservedSlots int64  `json:"reserved_slots"`
	// Counts is false for the reservation of a space that is archived or has moved to another node.
	Counts       bool       `json:"reservation_counts" doc:"Whether the reservation counts now: the space is active and on this node"`
	WaitingSince *time.Time `json:"waiting_since,omitempty"`
	SpacesAhead  *int64     `json:"spaces_ahead,omitempty" doc:"Waiting spaces that go before this one"`
	HoldUntil    *time.Time `json:"hold_until,omitempty" doc:"A slot is held for the space until then"`
	// ReservedForOthers is set for a waiting space only.
	ReservedForOthers string `json:"reserved_for_others,omitempty" enum:"free,all" doc:"What other spaces' reservations keep from this waiting space: the slots free now, or all slots until a reservation changes"`
}

// SpaceSlots is what a space sees of its node's worker slots: its own part, and only a count of the others.
type SpaceSlots struct {
	InUse        int64      `json:"in_use" doc:"The node's slots this space has in use"`
	Reserved     int64      `json:"reserved" doc:"Slots reserved for this space on its node"`
	WaitingSince *time.Time `json:"waiting_since,omitempty"`
	SpacesAhead  *int64     `json:"spaces_ahead,omitempty" doc:"Waiting spaces that go before this one"`
	HoldUntil    *time.Time `json:"hold_until,omitempty"`
	// ReservedForOthers is set for a waiting space only.
	ReservedForOthers string `json:"reserved_for_others,omitempty" enum:"free,all" doc:"What other spaces' reservations keep from this waiting space: the slots free now, or all slots until a reservation changes"`
}

// The values of ReservedForOthers.
const (
	keptFree = "free"
	keptAll  = "all"
)

// keptFrom says what the reservations of other spaces keep from space, which has no slot held: all of the node's slots,
// the ones free now (when the deal leaves none open: a slot the deal leaves open is one nobody keeps, so the space is
// passed over for a reason of its own), or nothing ("").
func (n *nodeSlots) keptFrom(space string, d slotDeal) string {
	used, others := n.moving(space), 0
	for _, r := range n.runs {
		if r.SpaceID == space {
			used++
		}
	}
	for s, k := range n.reserved {
		if s != space {
			others += k
		}
	}
	// A space below its own reservation is dealt before the others' unused slots are kept.
	if used >= n.reserved[space] && int64(others) >= n.capacity {
		return keptAll
	}
	if d.Open == 0 {
		for s, k := range d.Kept {
			if s != space && k > 0 {
				return keptFree
			}
		}
	}
	return ""
}

// view reads a node's slots as the next pass of the node_slots job would find them.
func (svc *Service) view(ctx context.Context, nodeID string) (*nodeSlots, error) {
	n, err := svc.readSlots(ctx, svc.s.R(), svc.clock.Now(), nodeID)
	if err != nil {
		return nil, err
	}
	n.dropOver()
	return n, nil
}

// slotPlace is where a space that waits for a slot stands.
type slotPlace struct {
	since, hold *time.Time
	ahead       *int64
	reserved    string
}

// spaceView fills in the space's place: since when it waits, how many go before it, until when a slot is held and what
// reservations keep from it (d is the deal).
func (n *nodeSlots) spaceView(ctx context.Context, space string, d slotDeal) (p slotPlace, err error) {
	r := n.request(space)
	if r == nil || n.capacity <= 0 {
		return p, nil
	}
	k, err := n.ahead(ctx, space, r.Since)
	if err != nil {
		return p, err
	}
	at := fromMicros(r.Since).UTC()
	p.since, p.ahead = &at, &k
	if r.HoldUntil.Valid {
		until := fromMicros(r.HoldUntil.Int64).UTC()
		p.hold = &until
	} else if from := n.keptFrom(space, d); from == keptAll || k == 0 {
		p.reserved = from
	}
	return p, nil
}

// ahead counts the waiting spaces that go before space, whose request is from since: none once a slot is held for it,
// else those with a hold, and those before it in the order of the deal that can launch now. Budgets are not read for it.
func (n *nodeSlots) ahead(ctx context.Context, space string, since int64) (int64, error) {
	if r := n.request(space); r != nil && r.HoldUntil.Valid && r.HoldUntil.Int64 > n.now.UnixMicro() {
		return 0, nil
	}
	used := map[string]int{}
	for _, r := range n.runs {
		used[r.SpaceID]++
	}
	for _, m := range n.moves {
		used[m.Space]++
	}
	// A space that waits for its own reserved slot goes before the others.
	reservedLeft := func(s string) bool { return used[s] < n.reserved[s] }
	me, count := slotClaim{Space: space, Since: since}, int64(0)
	for _, r := range n.requests {
		if r.SpaceID == space {
			continue
		}
		if !r.HoldUntil.Valid {
			mine, theirs := reservedLeft(space), reservedLeft(r.SpaceID)
			if mine && !theirs || mine == theirs && compareWaiting(used, slotClaim{Space: r.SpaceID, Since: r.Since}, me) > 0 {
				continue
			}
		}
		if ok, err := n.canFit(ctx, r); err != nil {
			return 0, err
		} else if ok {
			count++
		}
	}
	return count, nil
}

// NodeSlots returns a node's worker slots.
func (svc *Service) NodeSlots(ctx context.Context, nodeID string) (*NodeSlots, error) {
	node, err := svc.s.R().GetNode(ctx, nodeID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, apperr.New(apperr.CodeNotFound, "node not found")
	} else if err != nil {
		return nil, err
	}
	n, err := svc.view(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	d, err := n.plan(ctx, "", false)
	if err != nil {
		return nil, err
	}
	out := &NodeSlots{NodeID: nodeID, Version: node.Version, Capacity: max(n.capacity, 0), Used: int64(len(n.runs)), Spaces: []NodeSlotSpace{}}
	if n.capacity > 0 {
		out.Moving, out.Held, out.Free = int64(len(d.Moves)), int64(len(d.Holds)), int64(d.Open)
		for _, k := range d.Kept {
			out.Reserved += int64(k)
		}
	}
	reservations, err := svc.s.R().ListNodeReservationRows(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	rows := map[string]*NodeSlotSpace{}
	row := func(id string) *NodeSlotSpace {
		if rows[id] == nil {
			rows[id] = &NodeSlotSpace{SpaceID: id}
		}
		return rows[id]
	}
	for _, r := range n.runs {
		row(r.SpaceID).InUse++
	}
	for _, m := range n.moves {
		row(m.Space).InUse++
	}
	for _, r := range n.requests {
		row(r.SpaceID)
	}
	for _, r := range reservations {
		x := row(r.SpaceID)
		x.ReservedSlots, x.Counts, x.Name, x.Slug = r.Slots, r.Counts != 0, r.Name, r.Slug
		if x.Counts {
			out.ReservedTotal += r.Slots
		}
	}
	for id, x := range rows {
		if x.Name == "" {
			// A run can still be on the node when its space has just left it.
			sp, err := svc.s.R().GetSpace(ctx, id)
			if err != nil {
				return nil, err
			}
			x.Name, x.Slug = sp.Name, sp.Slug
		}
		p, err := n.spaceView(ctx, id, d)
		if err != nil {
			return nil, err
		}
		x.WaitingSince, x.SpacesAhead, x.HoldUntil, x.ReservedForOthers = p.since, p.ahead, p.hold, p.reserved
		out.Spaces = append(out.Spaces, *x)
	}
	slices.SortFunc(out.Spaces, func(a, b NodeSlotSpace) int { return strings.Compare(a.Slug, b.Slug) })
	return out, nil
}

// spaceSlots is the space's own part of its node's slots; nil when the node has no known capacity, so nothing is shared.
func (svc *Service) spaceSlots(ctx context.Context, spaceID, nodeID string) (*SpaceSlots, error) {
	n, err := svc.view(ctx, nodeID)
	if err != nil || n.capacity <= 0 {
		return nil, err
	}
	out := &SpaceSlots{InUse: int64(n.moving(spaceID)), Reserved: int64(n.reserved[spaceID])}
	for _, r := range n.runs {
		if r.SpaceID == spaceID {
			out.InUse++
		}
	}
	d, err := n.plan(ctx, "", false)
	if err != nil {
		return nil, err
	}
	p, err := n.spaceView(ctx, spaceID, d)
	if err != nil {
		return nil, err
	}
	out.WaitingSince, out.SpacesAhead, out.HoldUntil, out.ReservedForOthers = p.since, p.ahead, p.hold, p.reserved
	return out, nil
}

// SetReservation keeps slots worker slots of a node for a space (0 removes the reservation). version is the node's. A
// reservation can't be raised so that the node's reservations, those of paused spaces included, exceed its capacity;
// setting one stops nothing.
func (svc *Service) SetReservation(ctx context.Context, actor audit.Actor, nodeID, spaceID string, version, slots int64) (*NodeSlots, error) {
	if slots < 0 || slots > MaxReservedSlots {
		return nil, apperr.New(apperr.CodeInvalid, "reserved_slots must be within 0..%d", MaxReservedSlots)
	}
	err := svc.s.W().TxNamed(ctx, "limits.set_reservation", func(tx *store.Tx) error {
		node, err := tx.Q.GetNode(ctx, nodeID)
		if errors.Is(err, sql.ErrNoRows) {
			return apperr.New(apperr.CodeNotFound, "node not found")
		} else if err != nil {
			return err
		}
		if version != node.Version {
			return apperr.New(apperr.CodeConflict, "the node changed (version %d, you sent %d); reload and retry", node.Version, version)
		}
		sp, err := tx.Q.GetSpace(ctx, spaceID)
		if errors.Is(err, sql.ErrNoRows) {
			return apperr.New(apperr.CodeNotFound, "space not found")
		} else if err != nil {
			return err
		}
		rows, err := tx.Q.ListNodeReservationRows(ctx, nodeID)
		if err != nil {
			return err
		}
		previous, others := int64(0), int64(0)
		for _, r := range rows {
			switch {
			case r.SpaceID == spaceID:
				previous = r.Slots
			case r.InSum != 0:
				others += r.Slots
			}
		}
		if slots == previous {
			return nil
		}
		// Removing and lowering are always possible, also for a space that has left the node.
		if slots > previous {
			if sp.NodeID != nodeID || sp.State == "archived" {
				return apperr.New(apperr.CodePrecondition, "only an active space on this node can have slots reserved here")
			}
			capacity := node.Capacity
			if node.CapacityOverride.Valid {
				capacity = node.CapacityOverride.Int64
			}
			if capacity > 0 && others+slots > capacity {
				return apperr.New(apperr.CodeInvalid, "the node's reservations would be %d, above its capacity of %d: %d are reserved for other spaces",
					others+slots, capacity, others)
			}
		}
		if slots == 0 {
			err = tx.Q.DeleteNodeSlotReservation(ctx, db.DeleteNodeSlotReservationParams{NodeID: nodeID, SpaceID: spaceID})
		} else {
			err = tx.Q.SetNodeSlotReservation(ctx, db.SetNodeSlotReservationParams{NodeID: nodeID, SpaceID: spaceID, Slots: slots,
				Now: tx.NowMicros(), By: actorRef(actor)})
		}
		if err != nil {
			return err
		}
		if _, err := tx.Q.TouchNodeVersion(ctx, db.TouchNodeVersionParams{UpdatedAt: tx.NowMicros(), ID: nodeID, Version: version}); err != nil {
			return err
		}
		if err := svc.changes.Record(ctx, tx, "", "node", nodeID, "updated", version+1); err != nil {
			return err
		}
		tx.AfterCommit(svc.WakeSlots)
		_, err = svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: "node.slots_reserved", Target: audit.Target{Type: "node", ID: nodeID},
			Details: map[string]any{"space_id": spaceID, "reserved_slots": slots, "previous": previous}})
		return err
	})
	if err != nil {
		return nil, err
	}
	return svc.NodeSlots(ctx, nodeID)
}
