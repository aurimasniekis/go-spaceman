package limits

import (
	"context"
	"slices"

	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// NodeFree returns how many worker and diagnostic runs a space could start on the node now, by the order in which the
// spaces of a full node share it (ADR-0131): a slot held or reserved for another space is not free for this one. Its own
// limit is not counted here. capped is false for a node without a capacity. A draining node (ADR-0127) takes none, with
// or without a capacity: free is 0 and capped true.
func (svc *Service) NodeFree(ctx context.Context, spaceID, nodeID string) (free int64, capped bool, err error) {
	n, err := svc.readSlots(ctx, svc.s.R(), svc.clock.Now(), nodeID)
	switch {
	case err != nil:
		return 0, false, err
	case n.draining:
		return 0, true, nil
	case n.capacity <= 0:
		return 0, false, nil
	}
	n.dropOver()
	d, err := n.plan(ctx, spaceID, true)
	if err != nil || !d.Holds[spaceID] {
		return 0, true, err
	}
	// The slot it is dealt now, what nobody else is dealt, and what is still reserved for it.
	return int64(1 + d.Open + d.Kept[spaceID]), true, nil
}

// dropOver leaves out of a view the requests whose time is over, which the next pass of the job ends.
func (n *nodeSlots) dropOver() {
	n.requests = slices.DeleteFunc(n.requests, func(r *db.ListNodeSlotRequestsRow) bool {
		outcome, _ := n.over(r)
		return outcome != ""
	})
}
