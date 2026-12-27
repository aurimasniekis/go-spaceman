package limits

import (
	"cmp"
	"maps"
	"slices"
)

// slotClaim is one claim on a worker slot of a node: a move, an open hold or a waiting space.
type slotClaim struct {
	ID    string // the move's or request's ID
	Space string
	Since int64
}

// slotState is what the deal of a node's free worker slots depends on (ADR-0131 decision 6).
type slotState struct {
	Capacity int
	// Live counts the live worker and diagnostic runs per space.
	Live map[string]int
	// Moves are the runs SpaceMan moves or restarts itself, Holds the open holds, Waiting the spaces with a request and
	// no hold (a space with a hold is in Holds only).
	Moves, Holds, Waiting []slotClaim
	// Reserved are the slots an administrator keeps per space.
	Reserved map[string]int
}

// slotDeal is who gets the free slots.
type slotDeal struct {
	// Moves are the IDs of the moves that keep their slot, Holds the spaces that have a hold after the deal.
	Moves, Holds map[string]bool
	// Kept are the unused reserved slots that stay empty, per space.
	Kept map[string]int
	// Open slots go to whoever launches next.
	Open int
}

// dealSlots deals a node's free worker slots one at a time (ADR-0131 decision 6), in this order: moves, open holds,
// waiting spaces with an unused reserved slot, unused reserved slots (which stay empty), the other waiting spaces. Moves
// and holds go oldest first, waiting spaces by the slots they have in use, then by the oldest request, then by ID. A
// slot dealt to a space counts as in use by it from then on.
//
// It is the one rule both a launch and a hold follow. canLaunch says whether a waiting space can use a slot now. It is
// asked only about the space whose turn it is, once, because the answer can be expensive; a space that can't is passed
// over. The deal itself reads nothing.
func dealSlots(st slotState, canLaunch func(space string) (bool, error)) (slotDeal, error) {
	d := slotDeal{Moves: map[string]bool{}, Holds: map[string]bool{}, Kept: map[string]int{}}
	used := maps.Clone(st.Live)
	if used == nil {
		used = map[string]int{}
	}
	free := st.Capacity
	for _, n := range st.Live {
		free -= n
	}
	free = max(free, 0)
	for _, m := range oldestFirst(st.Moves) {
		if free == 0 {
			break
		}
		d.Moves[m.ID] = true
		used[m.Space]++
		free--
	}
	for _, h := range oldestFirst(st.Holds) {
		if free == 0 {
			break
		}
		d.Holds[h.Space] = true
		used[h.Space]++
		free--
	}
	// Only the turn of a space itself changes what it has in use, so the order holds for both rounds.
	waiting := slices.SortedFunc(slices.Values(st.Waiting), func(a, b slotClaim) int { return compareWaiting(used, a, b) })
	unused := func(space string) int { return max(st.Reserved[space]-used[space], 0) }
	passed := map[string]bool{}
	hold := func(want func(space string) bool) error {
		for _, w := range waiting {
			if free == 0 {
				return nil
			}
			if d.Holds[w.Space] || passed[w.Space] || !want(w.Space) {
				continue
			}
			ok, err := canLaunch(w.Space)
			if err != nil {
				return err
			}
			if !ok {
				passed[w.Space] = true
				continue
			}
			d.Holds[w.Space] = true
			used[w.Space]++
			free--
		}
		return nil
	}
	if err := hold(func(space string) bool { return unused(space) > 0 }); err != nil {
		return d, err
	}
	for _, space := range slices.Sorted(maps.Keys(st.Reserved)) {
		if n := min(unused(space), free); n > 0 {
			d.Kept[space] = n
			free -= n
		}
	}
	if err := hold(func(string) bool { return true }); err != nil {
		return d, err
	}
	d.Open = free
	return d, nil
}

// compareWaiting is the order of the waiting spaces: the fewest slots in use, then the oldest request, then the ID.
func compareWaiting(used map[string]int, a, b slotClaim) int {
	return cmp.Or(cmp.Compare(used[a.Space], used[b.Space]), cmp.Compare(a.Since, b.Since), cmp.Compare(a.Space, b.Space))
}

func oldestFirst(cs []slotClaim) []slotClaim {
	return slices.SortedFunc(slices.Values(cs), func(a, b slotClaim) int {
		return cmp.Or(cmp.Compare(a.Since, b.Since), cmp.Compare(a.ID, b.ID))
	})
}
