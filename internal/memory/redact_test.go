package memory

import (
	"strings"
	"testing"
)

// The made-up credentials all hold "zz"; nothing else in these tests does.
func TestRedactURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://host.example/a.git":                  "https://host.example/a.git",
		"https://zzuser:zzpass@host.example/a.git":    "https://host.example/a.git",
		"https://zzuser@host.example/a.git":           "https://host.example/a.git",
		"https://zzuser:zz%@host.example/o":           "https://host.example/o",
		"https://zzuser:zz'\"@host.example/o":         "https://host.example/o",
		"https://zzuser:zz pa@host.example/o":         "https://host.example/o",
		"https://Host.Example:8443/o?access_token=zz": "https://Host.Example:8443/o",
		"git@host.example:a/b.git":                    "git@host.example:a/b.git",
		"ssh://git@host.example/a/b.git":              "ssh://git@host.example/a/b.git",
		"ssh://git:zzpass@host.example/a/b.git":       "ssh://host.example/a/b.git",
		"/srv/git/a@b.git":                            "/srv/git/a@b.git",
		"../a.git":                                    "../a.git",
		"file:///srv/git/a.git":                       "file:///srv/git/a.git",
		"origin":                                      "origin",
		"":                                            "",
		// In doubt nothing is shown: a version is never taken for the host.
		"https://host.example/pkg@v1.2.3":          NotShown,
		"https://zzuser:zz/pa@host.example/o":      NotShown,
		"https://zzuser:12/34@host.example/o":      NotShown,
		"https://zzuser:zz@host.example/pkg@v1":    NotShown,
		"https://zzuser:zz://pa@host.example/o":    NotShown,
		"https://zzuser:zz@/o":                     NotShown,
		"https://zzuser:zz\npa@host.example/o":     NotShown,
		"//zzuser:zzpass@host.example/o":           NotShown,
		"https:/zzuser:zzpass@host.example/o":      NotShown,
		"zzuser:zzpass@host.example:o":             NotShown,
		"https://host.example/zzuser%3azzpass":     NotShown,
		"https://host.example/zzuser%40x":          NotShown,
		"https://host.example/o%3Faccess_token=zz": NotShown,
		"https://host.example/o%23zz":              NotShown,
		"https://host.example/o%2540zz":            NotShown,
		"https%3a//zzuser%3azzpass%40host.example": NotShown,
	} {
		if got, changed := RedactURL(in); got != want || changed != (got != in) {
			t.Errorf("RedactURL(%q) = %q, %v, want %q", in, got, changed, want)
		}
	}
}

func TestRedactText(t *testing.T) {
	for in, want := range map[string]string{
		"fatal: unable to access 'https://zzuser:zzpass@host.example/o/r.git/': 403 and ssh://git@host.example/x": "fatal: unable to access 'https://host.example/o/r.git/': 403 and ssh://git@host.example/x",
		"fatal: 'https://s3.host.example/obj/abc?X-Amz-Signature=zz&access_token=zz#zz' failed":                   "fatal: 'https://s3.host.example/obj/abc' failed",
		"'https://zztoken@host.example/o' failed":                                                                 "'https://host.example/o' failed",
		"'ssh://zzuser:zz:up@host.example/x' failed":                                                              "'ssh://host.example/x' failed",
		"'https://zzuser:pa'zz@host.example/o' failed":                                                            "'https://host.example/o' failed",
		"'https://zzuser:pa\"zz@host.example/o' failed":                                                           "'https://host.example/o' failed",
		"\"https://zzuser:pa\"zz'@host.example/o\": no":                                                           "\"https://host.example/o\": no",
		"for 'remote.https://zzuser:zzpass@host.example/o.prune'":                                                 "for 'remote.https://host.example/o.prune'",
		"a https://host.example/o, b\nhttps://zz@host.example/p.\nend":                                            "a https://host.example/o, b\nhttps://host.example/p.\nend",
		// In doubt nothing is shown, up to the last "@" that may end a password.
		"'https://zzuser:zz/up@host.example/o' failed":   "'<not shown>' failed",
		"'https://zzuser:zz#up@host.example/o' failed":   "'<not shown>' failed",
		"'https://zzuser:zz?up@host.example/o' failed":   "'<not shown>' failed",
		"'https://zzuser:zz zz@host.example/o' failed":   "'<not shown> failed",
		"'https://zzuser:a@b zz@host.example/o' failed":  "'<not shown> failed",
		"'https://zzuser:a zz://b@host.example/' failed": "'<not shown> failed",
		"get https://host.example/pkg@v1.2.3: 404":       "get <not shown>: 404",
		"'zzuser:zzpass@host.example:o' failed":          "'<not shown>' failed",
		"zzuser%3azzpass%40host.example failed":          "<not shown> failed",
		// A URL ends where its word does, at an ASCII space.
		"'https://zzuser:zz\xc2\xa0zz@host.example/o' failed":     "'https://host.example/o' failed",
		"'https://zzuser:zz\xe2\x80\x83zz@host.example/o' failed": "'https://host.example/o' failed",
		"'https://zzuser:zz\xc2\x85zz@host.example/o' failed":     "'<not shown>' failed",
		"'https://zzuser:zz\vzz@host.example/o' failed":           "'<not shown>' failed",
		// Text without a URL stays.
		"git@host.example: Permission denied (publickey).": "git@host.example: Permission denied (publickey).",
		"pathspec 'src/@types/x' did not match: 100%":      "pathspec 'src/@types/x' did not match: 100%",
	} {
		got := RedactText(in)
		if got != want || strings.Contains(got, "zz") {
			t.Errorf("RedactText(%q) = %q, want %q", in, got, want)
		}
		if again := RedactText(got); again != got {
			t.Errorf("redacting %q again gives %q", got, again)
		}
	}
}
