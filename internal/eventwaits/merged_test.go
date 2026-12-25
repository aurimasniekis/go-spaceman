package eventwaits

import "testing"

// ADR-0107 decision 10: only the https address of the event's own pull request, without credentials, gives a host.
func TestPullRequestHost(t *testing.T) {
	t.Parallel()
	for raw, want := range map[string]string{
		"https://GitHub.com/Acme/Tool/pull/7":           "github.com",
		"https://git.example.com:8443/acme/tool/pull/7": "git.example.com:8443",
		"http://github.com/acme/tool/pull/7":            "",
		"ssh://github.com/acme/tool/pull/7":             "",
		"//github.com/acme/tool/pull/7":                 "",
		"https://alice@github.com/acme/tool/pull/7":     "",
		"https://github.com/acme/tool/pull/8":           "",
		"https://github.com/acme/cool/pull/7":           "",
		"":                                              "",
	} {
		if got := pullRequestHost(raw, "Acme/Tool", "7"); got != want {
			t.Errorf("%q: %q, want %q", raw, got, want)
		}
	}
}
