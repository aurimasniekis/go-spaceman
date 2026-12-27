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
