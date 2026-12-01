package proto

// Acknowledged final usage reports (ADR-0112). From minor 18 central answers a run's final usage.report with a
// usage.ack once the report is settled: stored (also when the run's usage was already final and nothing was kept), or
// refused for good (Error says why: the run is unknown or not this node's, or the report is invalid). The node journals
// each final report before it sends it and sends it again until the ack comes. Idle reports stay unacknowledged: the
// next one makes up a lost one. Below minor 18 central sends no ack and the node does not wait for one.

// MinorUsageAck is the first minor version that carries usage.ack.
const MinorUsageAck = 18

// TypeUsageAck is central's answer to a final usage.report (central → node, minor ≥ 18).
const TypeUsageAck = "usage.ack"

// UsageAck answers a final UsageReport. Final is true when central holds the run's usage as final; Error is set when
// central will never store the report. Either way the node stops sending it.
type UsageAck struct {
	RunID string `json:"run_id"`
	Final bool   `json:"final"`
	Error string `json:"error,omitempty"`
}
