package limits

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
)

// claims returns one claim per space, the oldest first.
func claims(spaces ...string) []slotClaim {
	var out []slotClaim
	for i, s := range spaces {
		out = append(out, slotClaim{ID: "q" + s, Space: s, Since: int64(100 + i)})
	}
	return out
}

func anyone(string) (bool, error) { return true, nil }

// result renders a deal: the moves with a slot, the holds, the kept and the open slots.
func (d slotDeal) result() string {
	var out []string
	for _, id := range slices.Sorted(maps.Keys(d.Moves)) {
		out = append(out, "move "+id)
	}
	for _, s := range slices.Sorted(maps.Keys(d.Holds)) {
		out = append(out, "hold "+s)
	}
	for _, s := range slices.Sorted(maps.Keys(d.Kept)) {
		out = append(out, fmt.Sprintf("kept %s %d", s, d.Kept[s]))
	}
	if d.Open > 0 {
		out = append(out, fmt.Sprintf("open %d", d.Open))
	}
	return strings.Join(out, ", ")
}

// SM-LIMIT-004, SM-LIMIT-007, SM-LIMIT-008, SM-LIMIT-012: the worked examples of ADR-0131 decision 6 (numbered as
// there), then further cases of the rule.
func TestDealSlots(t *testing.T) {
	type counts = map[string]int
	not := func(spaces ...string) func(string) (bool, error) {
		return func(s string) (bool, error) { return !slices.Contains(spaces, s), nil }
	}
	for _, c := range []struct {
		name string
		st   slotState
		can  func(string) (bool, error)
		want string
	}{
		{"1: a run of A ended, A asked first", slotState{Capacity: 4, Live: counts{"A": 3}, Waiting: claims("A", "B")}, nil, "hold B"},
		{"2: one busy space", slotState{Capacity: 4, Live: counts{"A": 3}, Waiting: claims("A")}, nil, "hold A"},
		{"3: nobody waits", slotState{Capacity: 4, Live: counts{"A": 3}}, nil, "open 1"},
		{"4: equal number of slots", slotState{Capacity: 4, Live: counts{"A": 1, "B": 1, "D": 1}, Waiting: claims("B", "A")}, nil, "hold B"},
		{"5: A missed its turn and asked again", slotState{Capacity: 10, Live: counts{"B": 5, "C": 4}, Waiting: claims("C", "B", "A")}, nil, "hold A"},
		{"6: two reservations, one slot free", slotState{Capacity: 4, Live: counts{"D": 3}, Reserved: counts{"A": 2, "B": 2}, Waiting: claims("A", "B")}, nil, "hold A"},
		{"7: two reservations, two slots free", slotState{Capacity: 4, Live: counts{"D": 2}, Reserved: counts{"A": 2, "B": 2}, Waiting: claims("A", "B")}, nil,
			"hold A, hold B"},
		{"8: the free slot is the space's own move", slotState{Capacity: 4, Live: counts{"S": 2, "D": 1}, Moves: []slotClaim{{ID: "m", Space: "S"}},
			Waiting: claims("S")}, nil, "move m"},
		{"9: several ready tasks, the second launch", slotState{Capacity: 10, Live: counts{"A": 1, "B": 5, "C": 3}, Waiting: claims("B", "C", "A")}, nil, "hold A"},
		{"10: reserved, but no work", slotState{Capacity: 4, Live: counts{"A": 3}, Reserved: counts{"B": 1}, Waiting: claims("A")}, nil, "kept B 1"},
		{"11: capacity lowered below the reservations", slotState{Capacity: 2, Reserved: counts{"A": 2, "B": 2}, Waiting: claims("B")}, nil, "hold B, kept A 1"},
		{"12: a hold is open, a space with fewer slots asks", slotState{Capacity: 4, Live: counts{"A": 1, "D": 2}, Holds: claims("A"), Waiting: claims("B")}, nil,
			"hold A"},
		{"13: capacity lowered while a hold is open", slotState{Capacity: 3, Live: counts{"A": 1, "D": 2}, Holds: claims("A")}, nil, ""},
		{"14: reservation made while a hold is open", slotState{Capacity: 4, Live: counts{"D": 3}, Holds: claims("A"), Reserved: counts{"B": 1},
			Waiting: claims("B")}, nil, "hold A"},
		{"15: a move fills a reservation", slotState{Capacity: 4, Live: counts{"A": 1, "D": 1}, Moves: []slotClaim{{ID: "m", Space: "A"}},
			Reserved: counts{"A": 2}, Waiting: claims("D")}, nil, "move m, hold D"},
		{"16: capacity lowered below the live runs", slotState{Capacity: 3, Live: counts{"A": 2, "D": 2}, Waiting: claims("B")}, nil, ""},

		{"one that can't launch is passed over", slotState{Capacity: 4, Live: counts{"D": 3}, Waiting: claims("A", "B")}, not("A"), "hold B"},
		{"nobody can launch: the slot is open", slotState{Capacity: 4, Live: counts{"D": 3}, Waiting: claims("A", "B")}, not("A", "B"), "open 1"},
		{"a reserved slot stays empty for a space that can't launch", slotState{Capacity: 4, Live: counts{"D": 3}, Reserved: counts{"A": 1},
			Waiting: claims("A", "B")}, not("A"), "kept A 1"},
		{"same slots, same time: the space ID", slotState{Capacity: 4, Live: counts{"D": 3}, Waiting: []slotClaim{{Space: "B", Since: 5}, {Space: "A", Since: 5}}},
			nil, "hold A"},
		{"moves, the oldest first", slotState{Capacity: 4, Live: counts{"D": 2}, Moves: []slotClaim{{"m3", "A", 9}, {"m1", "B", 7}, {"m2", "A", 8}},
			Waiting: claims("C")}, nil, "move m1, move m2"},
		{"moves of the same time: the ID", slotState{Capacity: 3, Live: counts{"D": 2}, Moves: []slotClaim{{"m2", "A", 7}, {"m1", "B", 7}}}, nil, "move m1"},
		{"holds, the oldest first", slotState{Capacity: 3, Live: counts{"D": 2}, Holds: []slotClaim{{"qA", "A", 9}, {"qB", "B", 7}}}, nil, "hold B"},
		{"holds of the same time: the ID", slotState{Capacity: 3, Live: counts{"D": 2}, Holds: []slotClaim{{"q2", "A", 7}, {"q1", "B", 7}}}, nil, "hold B"},
		{"a move goes before a hold", slotState{Capacity: 3, Live: counts{"D": 2}, Moves: []slotClaim{{"m", "C", 9}}, Holds: claims("A")}, nil, "move m"},
		{"a hold fills a reservation", slotState{Capacity: 3, Live: counts{"D": 1}, Holds: claims("A"), Reserved: counts{"A": 1}, Waiting: claims("B")}, nil,
			"hold A, hold B"},
		{"beyond its reservation a space competes like any other", slotState{Capacity: 4, Live: counts{"A": 2, "D": 1}, Reserved: counts{"A": 2},
			Waiting: claims("A", "B")}, nil, "hold B"},
		{"a space gets one hold, the rest is open", slotState{Capacity: 4, Live: counts{"D": 1}, Waiting: claims("A")}, nil, "hold A, open 2"},
	} {
		can := c.can
		if can == nil {
			can = anyone
		}
		d, err := dealSlots(c.st, can)
		if err != nil || d.result() != c.want {
			t.Errorf("%s: got %q, want %q (%v)", c.name, d.result(), c.want, err)
		}
	}
}

// The promises of the rule over random states: slots are never dealt twice or beyond the capacity, every free slot is
// dealt, kept or open, none is open or kept wrongly while a space that could use it waits without a hold, a space with no
// slot goes first, and the check of a space is made at most once and only while a slot is left.
func TestDealSlotsProperties(t *testing.T) {
	rnd := rand.New(rand.NewPCG(131, 1))
	names := []string{"A", "B", "C", "D", "E", "F"}
	for i := range 20000 {
		st := slotState{Capacity: rnd.IntN(12), Live: map[string]int{}, Reserved: map[string]int{}}
		cannot := map[string]bool{}
		live := 0
		for _, s := range names {
			if n := rnd.IntN(4); n > 0 && rnd.IntN(2) == 0 {
				st.Live[s] = n
				live += n
			}
			if rnd.IntN(4) == 0 {
				st.Reserved[s] = 1 + rnd.IntN(3)
			}
			for m := range rnd.IntN(6) - 3 {
				st.Moves = append(st.Moves, slotClaim{fmt.Sprintf("m%s%d", s, m), s, int64(rnd.IntN(5))})
			}
			c := slotClaim{"q" + s, s, int64(rnd.IntN(5))}
			switch rnd.IntN(4) {
			case 0:
				st.Holds = append(st.Holds, c)
			case 1, 2:
				st.Waiting = append(st.Waiting, c)
				cannot[s] = rnd.IntN(4) == 0
			}
		}
		asked := map[string]int{}
		d, err := dealSlots(st, func(s string) (bool, error) { asked[s]++; return !cannot[s], nil })
		if err != nil {
			t.Fatal(err)
		}
		fail := func(why string) {
			t.Fatalf("state %d: %s\n%+v\ncannot %v\ndeal %s", i, why, st, cannot, d.result())
		}
		kept := 0
		for _, n := range d.Kept {
			kept += n
		}
		free := max(st.Capacity-live, 0)
		if len(d.Moves)+len(d.Holds)+kept+d.Open != free {
			fail(fmt.Sprintf("%d free slots", free))
		}
		if len(d.Moves) < min(free, len(st.Moves)) {
			fail("a move without a slot while one was free")
		}
		used := maps.Clone(st.Live)
		for _, m := range st.Moves {
			if d.Moves[m.ID] {
				used[m.Space]++
			}
		}
		for _, h := range st.Holds {
			if d.Holds[h.Space] {
				used[h.Space]++
			} else if len(d.Moves)+len(st.Holds) <= free {
				fail("a hold was taken back without need")
			}
		}
		given := 0
		for _, w := range st.Waiting {
			if d.Holds[w.Space] {
				given++
			}
		}
		for s, n := range asked {
			if n > 1 {
				fail(s + " was checked twice")
			}
			if !cannot[s] && !d.Holds[s] {
				fail(s + " was checked without getting the slot")
			}
		}
		if free == 0 && len(asked) > 0 || len(asked) < given {
			fail("wrong spaces checked")
		}
		for _, w := range st.Waiting {
			if cannot[w.Space] {
				if d.Holds[w.Space] {
					fail(w.Space + " can't launch and has a hold")
				}
				continue
			}
			if d.Holds[w.Space] {
				continue
			}
			if d.Open > 0 {
				fail("a slot is open while " + w.Space + " waits without a hold")
			}
			if kept > 0 && st.Reserved[w.Space] > used[w.Space] {
				fail("a slot is kept while " + w.Space + " waits for its own reserved slot")
			}
			for _, o := range st.Waiting {
				if d.Holds[o.Space] && used[o.Space] > used[w.Space] && st.Reserved[o.Space] <= used[o.Space] {
					fail(o.Space + " has more slots and went before " + w.Space)
				}
			}
		}
	}
}

// slotSim plays a node over time with the pure rule: every space always has work, asks every minute while it's there
// and launches on its hold; one missed hold ends its request.
type slotSim struct {
	capacity int
	runs     map[string][]int // the minutes the runs end
	since    map[string]int64
	holds    map[string]int64 // until
	served   map[string]int   // slot-minutes
	away     func(space string, minute int) bool
	first    map[string]int
}

func (s *slotSim) state(caller string, now int) slotState {
	st := slotState{Capacity: s.capacity, Live: map[string]int{}}
	for sp, ends := range s.runs {
		st.Live[sp] = len(ends)
	}
	for sp, at := range s.since {
		if until, ok := s.holds[sp]; ok {
			st.Holds = append(st.Holds, slotClaim{sp, sp, until})
		} else {
			st.Waiting = append(st.Waiting, slotClaim{sp, sp, at})
		}
	}
	if _, ok := s.since[caller]; caller != "" && !ok {
		st.Waiting = append(st.Waiting, slotClaim{Space: caller, Since: int64(now)})
	}
	return st
}

func (s *slotSim) deal(t *testing.T, caller string, now int) bool {
	t.Helper()
	d, err := dealSlots(s.state(caller, now), anyone)
	if err != nil {
		t.Fatal(err)
	}
	for sp := range s.since {
		if _, held := s.holds[sp]; sp != caller && d.Holds[sp] && !held {
			s.holds[sp] = int64(now + 5)
		}
	}
	return d.Holds[caller]
}

func (s *slotSim) minute(t *testing.T, now int, spaces []string) {
	t.Helper()
	for sp := range s.runs {
		s.runs[sp] = slices.DeleteFunc(s.runs[sp], func(end int) bool { return end <= now })
	}
	for sp, until := range s.holds {
		if until <= int64(now) {
			delete(s.holds, sp)
			delete(s.since, sp)
		}
	}
	s.deal(t, "", now)
	for _, sp := range spaces {
		for !s.away(sp, now) {
			if !s.deal(t, sp, now) {
				if _, ok := s.since[sp]; !ok {
					s.since[sp] = int64(now)
				}
				break
			}
			delete(s.holds, sp)
			delete(s.since, sp)
			if _, ok := s.first[sp]; !ok {
				s.first[sp] = now
			}
			s.runs[sp] = append(s.runs[sp], now+60)
		}
	}
	live := 0
	for sp, ends := range s.runs {
		s.served[sp] += len(ends)
		live += len(ends)
	}
	if live > s.capacity {
		t.Fatalf("minute %d: %d live", now, live)
	}
}

// SM-LIMIT-012, over 24 hours: B and C fill the node and ask every minute; A asks, is away when its first hold comes and
// asks again when it is back. It gets its first slot within minutes, and in the end each space had about a third.
func TestDealSlotsOverTime(t *testing.T) {
	s := &slotSim{capacity: 10, runs: map[string][]int{}, since: map[string]int64{"A": 0}, holds: map[string]int64{}, served: map[string]int{},
		first: map[string]int{}, away: func(sp string, m int) bool { return sp == "A" && m < 26 }}
	for i := range 5 {
		s.runs["B"] = append(s.runs["B"], 6+12*i)
		s.runs["C"] = append(s.runs["C"], 12+12*i)
	}
	for m := 1; m <= 24*60; m++ {
		s.minute(t, m, []string{"B", "C", "A"})
	}
	if at := s.first["A"]; at < 26 || at > 36 {
		t.Errorf("A got its first slot in minute %d, it was back in minute 26", at)
	}
	for _, sp := range []string{"A", "B", "C"} {
		if share := float64(s.served[sp]) / (10 * 24 * 60); share < 0.27 || share > 0.39 {
			t.Errorf("%s had %.2f of the slots: %v", sp, share, s.served)
		}
	}
}

// Several absent spaces cost what the ADR says: with k of them ahead, one slot stays empty for 5·k minutes, and each miss
// ends a request, so it happens once.
func TestDealSlotsAbsentSpaces(t *testing.T) {
	s := &slotSim{capacity: 1, runs: map[string][]int{"B": {1}}, since: map[string]int64{"X": -3, "Y": -2, "Z": -1}, holds: map[string]int64{},
		served: map[string]int{}, first: map[string]int{}, away: func(sp string, _ int) bool { return sp != "B" }}
	for m := 1; m <= 300; m++ {
		s.minute(t, m, []string{"B"})
	}
	if s.first["B"] != 16 || len(s.since) != 1 {
		t.Fatalf("B ran again in minute %d, still waiting %v", s.first["B"], s.since)
	}
}
