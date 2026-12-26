package gitlab

import (
	"net/url"
	"path"
	"strings"
)

// address is the source's GitLab address. The zero value admits no link.
type address struct {
	scheme, host, port, prefix string
}

func newAddress(s string) address {
	u, ok := parseLink(s)
	if !ok {
		return address{}
	}
	return address{scheme: u.Scheme, host: strings.ToLower(u.Hostname()), port: port(u), prefix: strings.TrimSuffix(u.Path, "/")}
}

// parseLink accepts an absolute http or https URL without user information whose path is what it looks like: no dot or
// empty segments, no escaped characters and no backslashes.
func parseLink(s string) (*url.URL, bool) {
	if s == "" || len(s) > maxURL || strings.ContainsAny(s, "\\ \t\r\n<>\"`()[]") {
		return nil, false
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Hostname() == "" || u.Opaque != "" {
		return nil, false
	}
	p := strings.TrimSuffix(u.Path, "/")
	if u.RawPath != "" || (p != "" && path.Clean(p) != p) {
		return nil, false
	}
	return u, true
}

func port(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if u.Scheme == "http" {
		return "80"
	}
	return "443"
}

// path returns the path of a link below the address, without slashes around it.
func (a address) path(s string) (string, bool) {
	u, ok := parseLink(s)
	if !ok || a.host == "" || u.Scheme != a.scheme || !strings.EqualFold(u.Hostname(), a.host) || port(u) != a.port {
		return "", false
	}
	rest, ok := strings.CutPrefix(u.Path, a.prefix+"/")
	return strings.TrimSuffix(rest, "/"), ok
}

// link returns s when it points below the address.
func (a address) link(s string) (string, bool) {
	if _, ok := a.path(s); !ok {
		return "", false
	}
	return s, true
}
