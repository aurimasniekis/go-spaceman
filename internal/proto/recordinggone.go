package proto

// Recordings central will never store (ADR-0114). From minor 19 central answers a recording message for a run it does
// not hold a recording of for good with a recording.ack whose Gone says why: RecordingRefused for a run that does not
// exist at central, is another node's or is in another space, RecordingDeleted for a run whose recording was deleted
// (retention or an operator). The node then stops shipping the run: no more probes, no place in the catch-up pass, and
// its local recording is no longer pending for the journal prune. Below minor 19 central answers as before (no answer
// for a refused run, an ack of the chunk's highest sequence for a deleted recording) and the node keeps asking.

// MinorRecordingGone is the first minor version whose recording.ack can carry Gone.
const MinorRecordingGone = 19

// Values of RecordingAck.Gone.
const (
	RecordingRefused = "refused"
	RecordingDeleted = "deleted"
)
