package metrics

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Sharing of a node's worker slots (internal/limits, ADR-0131). Nodes and spaces are never labels.

// SlotOutcome is how a space's request for a worker slot ended.
type SlotOutcome string

// Slot request outcomes.
const (
	SlotUsed    SlotOutcome = "used"    // the space's launch took a slot
	SlotMissed  SlotOutcome = "missed"  // a hold ran out unused
	SlotExpired SlotOutcome = "expired" // no slot came free in 24 hours
	SlotRemoved SlotOutcome = "removed" // nobody of the space waited any more
)

var enumSlotOutcome = newEnum(SlotUsed, SlotMissed, SlotExpired, SlotRemoved)

type nodeSlotMetrics struct {
	open   prometheus.Gauge
	wait   prometheus.Histogram
	ended  *prometheus.CounterVec
	unused prometheus.Counter
}

func newNodeSlotMetrics(f factory) nodeSlotMetrics {
	return nodeSlotMetrics{
		open: f.gauge("node_slot_requests", "Spaces that wait for a worker slot of a full node."),
		wait: f.histogram("node_slot_wait_seconds", "Time from a space's request for a worker slot to the launch that used it.",
			[]float64{10, 60, 300, 900, 3600, 4 * 3600, 12 * 3600, 24 * 3600}),
		ended:  f.counterVec("node_slot_requests_ended_total", "Requests for a worker slot by how they ended.", "outcome"),
		unused: f.counter("node_slot_unused_hold_seconds_total", "Time worker slots were held for a space that did not use them."),
	}
}

// NodeSlotRequests sets how many spaces wait for a worker slot.
func (m *Metrics) NodeSlotRequests(n int64) {
	if m != nil {
		m.nodeSlots.open.Set(float64(n))
	}
}

// NodeSlotWaited observes how long a space waited for the slot its launch used.
func (m *Metrics) NodeSlotWaited(d time.Duration) {
	if m != nil {
		m.nodeSlots.wait.Observe(d.Seconds())
	}
}

// NodeSlotRequestEnded counts an ended request.
func (m *Metrics) NodeSlotRequestEnded(o SlotOutcome) {
	if m != nil {
		m.nodeSlots.ended.WithLabelValues(enumSlotOutcome.norm(string(o))).Inc()
	}
}

// NodeSlotUnusedHold adds the time of a hold that was not used.
func (m *Metrics) NodeSlotUnusedHold(d time.Duration) {
	if m != nil {
		m.nodeSlots.unused.Add(d.Seconds())
	}
}
