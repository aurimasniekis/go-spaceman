package metrics

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// DiskScanBuckets suit a node's disk usage scan (seconds; the budget is at most an hour).
var DiskScanBuckets = []float64{1, 5, 15, 30, 60, 120, 300, 600, 1200, 3600}

// AgentDisk holds the node agent's disk usage scan metrics (ADR-0121). They carry no labels: space, node and path never
// become a label. A nil *AgentDisk is valid and every method on it is a no-op.
type AgentDisk struct {
	seconds    prometheus.Histogram
	entries    prometheus.Counter
	incomplete prometheus.Counter
}

// NewAgentDisk creates the scan metrics on reg (a dedicated registry, never the global default).
func NewAgentDisk(reg prometheus.Registerer) *AgentDisk {
	m := &AgentDisk{
		seconds: prometheus.NewHistogram(prometheus.HistogramOpts{Namespace: Namespace, Name: "agent_disk_scan_seconds",
			Help: "Duration of the node's disk usage scans.", Buckets: DiskScanBuckets}),
		entries: prometheus.NewCounter(prometheus.CounterOpts{Namespace: Namespace, Name: "agent_disk_scan_entries_total",
			Help: "Files and folders the node's disk usage scans read."}),
		incomplete: prometheus.NewCounter(prometheus.CounterOpts{Namespace: Namespace, Name: "agent_disk_scan_incomplete_total",
			Help: "Disk usage scans that reported an incomplete figure (budget, unreadable folder, a tree that changed)."}),
	}
	reg.MustRegister(m.seconds, m.entries, m.incomplete)
	return m
}

// Scan records one finished scan.
func (m *AgentDisk) Scan(d time.Duration, entries int64, complete bool) {
	if m == nil {
		return
	}
	m.seconds.Observe(d.Seconds())
	m.entries.Add(float64(max(entries, 0)))
	if !complete {
		m.incomplete.Inc()
	}
}
