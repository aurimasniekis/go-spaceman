package proto

import "slices"

// Why a node refused a run.input or run.interrupt command (Ack.Reason). Each is fixed text: nothing from the input, the
// program or an error goes into it, so central may log it as it is (KnownRefusal).
const (
	RefusedNotRunning       = "run is not running"
	RefusedTakenOver        = "an operator has taken over the terminal; input is paused"
	RefusedDialog           = "the program waits at a dialog; input not delivered (safe input)"
	RefusedBusy             = "the program is busy; input not delivered (safe input)"
	RefusedInputUncertain   = "herdr-core went away while the input was sent; it may or may not have been delivered"
	RefusedInputUnreachable = "herdr-core is not reachable; input not delivered"
	RefusedSendFailed       = "send failed"
	// RefusedUnread holds safe input to a program found running at agent start until its screen was read once. It passes
	// by itself in seconds, so central does not count it as a failed delivery. A central that does not know it counts it
	// as it does any refusal.
	RefusedUnread             = "the program's screen has not been read since the agent restarted; input not delivered (safe input)"
	RefusedInterruptUncertain = "herdr-core went away while the interrupt was sent; it may or may not have been delivered"
	RefusedInterruptUnreached = "herdr-core is not reachable; interrupt not delivered"
	RefusedInterruptFailed    = "interrupt failed"
	RefusedInquiry            = "an inquiry run takes no input"
	// RefusedNoLease is also the node's answer to other commands than these two.
	RefusedNoLease = "no valid lease for this space and generation"
	// RefusedUnlisted stands in for a reason that is none of the above (another agent version's): the text comes from the
	// node, so it is not trusted to be harmless.
	RefusedUnlisted = "not a reason this version knows"
)

var refusals = []string{RefusedNotRunning, RefusedTakenOver, RefusedDialog, RefusedBusy, RefusedInputUncertain, RefusedInputUnreachable,
	RefusedSendFailed, RefusedUnread, RefusedInterruptUncertain, RefusedInterruptUnreached, RefusedInterruptFailed, RefusedInquiry, RefusedNoLease}

// KnownRefusal returns reason when it is one of the fixed refusal texts, and RefusedUnlisted otherwise. Log its result
// under RefusalKey: the generic key "reason" is always redacted (it may hold people's text elsewhere).
func KnownRefusal(reason string) string {
	if slices.Contains(refusals, reason) {
		return reason
	}
	return RefusedUnlisted
}

// RefusalKey is the log attribute of a KnownRefusal.
const RefusalKey = "refusal"
