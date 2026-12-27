package proto

import "slices"

// KindInquiry is the run kind of a read-only inquiry from outside (ADR-0130). It is closed by default: only the inquiry
// service starts it, and it may use InquiryTools and nothing else.
const KindInquiry = "inquiry"

// RoleInquiry is the role name of every inquiry run. It is reserved: no space role can be created with it or renamed to it.
const RoleInquiry = "inquiry"

// The read tools, which the node serves.
const (
	ToolRepoList   = "repo_list"
	ToolRepoRead   = "repo_read"
	ToolRepoSearch = "repo_search"
)

// inquiryTools are the only tools an inquiry run may use. Another one is a change to ADR-0130.
var inquiryTools = []string{"inquiry_answer", "inquiry_decline", "inquiry_get", ToolRepoList, ToolRepoRead, ToolRepoSearch}

// InquiryTools returns the names of the tools an inquiry run may use, sorted.
func InquiryTools() []string { return slices.Clone(inquiryTools) }

// InquiryToolAllowed reports whether an inquiry run may use the tool. Central and the node both ask it.
func InquiryToolAllowed(name string) bool { return slices.Contains(inquiryTools, name) }

// inquiryRefusals are all the texts of a tool call that fails in an inquiry run (InquiryRefusal). None holds anything of the
// call, the question or a repository.
var inquiryRefusals = func() []string {
	out := []string{
		// Of the run and the connection.
		"inquiry runs may not use this tool",
		"unauthenticated run",
		"run is not active",
		"request too large",
		"bad request",
		"the SpaceMan node agent is restarting; retry later",
		"SpaceMan central is not reachable from this node right now; retry later",
		"could not reach SpaceMan central; retry later",
		"SpaceMan central did not answer; try again",
		"SpaceMan could not answer; try again",
		"the run credential is not valid (the run ended or was relaunched)",
		"too many concurrent tool calls from this node; retry",
		"internal error",
		// Of the inquiry.
		"this inquiry is over or may no longer read anything",
		"what may be read has changed; try again",
		"call inquiry_get first: the run has not fetched its question",
		// Of an answer or a decline.
		"answer: is required, at most 8000 characters",
		"answer: must not have control characters",
		"answer: must not have links or web addresses; name a file by its path",
		"answer: may link only to https addresses of the hosts inquiry_get names; name a file by its path",
		"answer: must not have images",
		"answer: must not have HTML; put code between backticks",
		"cite at most 50 reads",
		"reads has a number that is not one of a read; repo_read and repo_search give them",
		"a reason is required",
		"decline_reason: is not a reason",
		// Of a read.
		"there is no such repository; repo_list names them",
		"there is no such file, or it can't be read here",
		"not a valid repository path",
		"from and to are line numbers, counted from 1",
		"the file has fewer lines",
		"query is a text of 2 to 200 characters within one line",
		"the inquiry has used up what it may read; answer with what you have, or decline",
		"too many reads at once on this node; try again",
		"the repository can't be read right now; try again",
		"the result can't be delivered",
	}
	for _, t := range inquiryTools {
		out = append(out, "invalid arguments for "+t)
	}
	return out
}()

// InquiryRefusals returns the texts, for tests.
func InquiryRefusals() []string { return slices.Clone(inquiryRefusals) }

// InquiryRefused stands for every other text.
const InquiryRefused = "the call failed; check its arguments, or try again"

// InquiryRefusal returns msg when it is one of the fixed texts, and InquiryRefused for any other: a refusal repeats
// nothing that the model, the asker or a repository wrote (ADR-0130).
func InquiryRefusal(msg string) string {
	if slices.Contains(inquiryRefusals, msg) {
		return msg
	}
	return InquiryRefused
}

// MinorInquiry is the first minor version whose agent has the locked launch of an inquiry run, reads for it (inquiry.call
// and inquiry.reply) and reports its settings check. Central sends an inquiry to no older one: it would start the run as an ordinary one (SM-INQ-006).
const MinorInquiry = 22

// InquiryNoSource is the error of an inquiry run that failed because its node could not get a repository it may read.
const InquiryNoSource = "a repository could not be fetched"

// What the log of an ended inquiry run says about settings of the account's organisation (RunReport.InquirySettings,
// SM-INQ-009). Only InquirySettingsNone lets the run count.
const (
	// InquirySettingsNone: the log positively says that there are none.
	InquirySettingsNone = "none"
	// InquirySettingsFetchFailed: they could not be fetched, and the log says nothing else about them.
	InquirySettingsFetchFailed = "fetch_failed"
	// InquirySettingsUnexpected: settings were applied or changed, or the log has a line about them that is not known.
	InquirySettingsUnexpected = "unexpected"
	// InquirySettingsMissing: there is no log, or it does not say whether there are any.
	InquirySettingsMissing = "missing"
)

// InquirySettings returns a reported settings check as central keeps it: "" when none was made, and
// InquirySettingsUnexpected for a value this version does not know.
func InquirySettings(v string) string {
	switch v {
	case "", InquirySettingsNone, InquirySettingsFetchFailed, InquirySettingsMissing:
		return v
	}
	return InquirySettingsUnexpected
}

// CmdInquiryDiscard (minor ≥ MinorInquiry) deletes what the inquiry runs of a purged space left on the node that ran
// them: their folders, fetched sources and recordings (SM-INQ-020). It starts nothing and needs no lease. Only a node
// that ran an inquiry is sent it.
const CmdInquiryDiscard = "inquiry.discard"

// InquiryDiscardMax bounds the runs one command names.
const InquiryDiscardMax = 500

// RefusedDiscardFailed is the reason of a node that could not delete everything inquiry.discard names: central keeps
// the command and sends it again.
const RefusedDiscardFailed = "discard_failed"

// InquiryDiscardPayload is the body of inquiry.discard.
type InquiryDiscardPayload struct {
	RunIDs []string `json:"run_ids"`
}
