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
