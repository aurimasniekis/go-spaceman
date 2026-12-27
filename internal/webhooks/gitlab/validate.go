package gitlab

import "strings"

// EndpointPath is the path of the public endpoint; the hook ID follows it (internal/webhooks).
const EndpointPath = "/webhooks/gitlab/"

// The checks of what an administrator enters, so that a source and its grants accept exactly what Normalise reads from a
// body.

// ValidProjectPath reports whether p is a project's full path (group/project, subgroups included).
func ValidProjectPath(p string) bool { return validProjectPath(p) }

// ValidGroupPath reports whether p is a group's full path, without a slash at the end.
func ValidGroupPath(p string) bool { return validProjectPath(p + "/x") }

// ValidAddress reports whether s can be a source's GitLab address: what Options.Address needs to keep links, with no
// query and no fragment.
func ValidAddress(s string) bool {
	_, ok := parseLink(s)
	return ok && !strings.ContainsAny(s, "?#")
}
