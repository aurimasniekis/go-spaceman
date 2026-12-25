package memory

import (
	"fmt"
	"regexp"
	"strings"
)

// unsafeConfig matches repository configuration that makes git run a program or reach a transport the daemon did not
// choose (see also weakensTLS): filter, merge and diff drivers, pagers, editors, SSH and proxy commands, credential helpers, includes,
// URL rewriting and protocol allowances. Agents can write a repository's .git/config, and the node daemon runs git
// in those repositories (memory checkouts, KB worktrees, writer worktrees, relocation), so such keys would let an
// agent run code as the daemon. Hooks and fsmonitor are overridden on the command line instead (security review
// SR-M04).
var unsafeConfig = regexp.MustCompile(`^(filter\..+\.(clean|smudge|process)|merge\..+\.driver|diff\..+\.(command|textconv)|diff\.external|` +
	`core\.(sshcommand|gitproxy|askpass|pager|editor|alternaterefscommand)|sequence\.editor|include\.path|includeif\..+\.path|` +
	`credential\..*|uploadpack\.packobjectshook|gc\..*hook|remote\..+\.(uploadpack|receivepack|vcs)|gpg\..*program|protocol\..*allow|` +
	`url\..+\.(insteadof|pushinsteadof)|ssh\.variant|core\.worktree|` +
	`hook\..+|trailer\..+\.(cmd|command)|interactive\.difffilter|(difftool|mergetool)\..+\.(cmd|path)|` +
	`(browser|man)\..+\.(cmd|path)|web\.browser|gpg\.ssh\.defaultkeycommand)$`)

// reURLRemote matches connection settings of a remote whose name is a URL or an SSH address (it has a colon, which
// `git remote add` refuses in a name). git reads them when it is given that URL itself, so they would change where
// SpaceMan's request for a configured URL goes.
var reURLRemote = regexp.MustCompile(`^remote\..*:.*\.(url|pushurl|proxy|proxyauthmethod)$`)

// reTLSReplace matches the http settings, plain or for one URL, that replace the trusted certificate authorities (also
// the proxy's), the TLS backend that checks certificates, or the ciphers it accepts. A connection with them could be read
// or changed by someone in between, so they are refused whatever their value. A private CA belongs in the node's own git
// configuration. http.proxy, http.extraHeader and the client certificate settings stay allowed: real repositories need
// them, and none of them changes how the server is checked.
var reTLSReplace = regexp.MustCompile(`^http\.(.+\.)?(sslcainfo|sslcapath|proxysslcainfo|sslbackend|schannelusesslcainfo|sslcipherlist)$`)

// reTLSSwitch matches the http switches that are safe only while on, and reTLSVersion the oldest TLS version accepted.
var (
	reTLSSwitch  = regexp.MustCompile(`^http\.(.+\.)?(sslverify|schannelcheckrevoke)$`)
	reTLSVersion = regexp.MustCompile(`^http\.(.+\.)?sslversion$`)
)

// weakensTLS reports whether one repository setting weakens how SpaceMan's HTTPS connections are protected. value is as
// git lists it, lower case; hasValue is false for a key written without "=", which git reads as true.
func weakensTLS(name, value string, hasValue bool) bool {
	switch {
	case reTLSReplace.MatchString(name):
		return true
	case reTLSSwitch.MatchString(name):
		// Anything that is not plainly true is refused.
		return hasValue && value != "true" && value != "yes" && value != "on" && value != "1"
	case reTLSVersion.MatchString(name):
		switch value {
		case "sslv2", "sslv3", "tlsv1", "tlsv1.0", "tlsv1.1":
			return true
		}
	}
	return false
}

// Two keys are unsafe by value only: `git submodule init` writes submodule.<n>.update = rebase|merge|checkout|none,
// which is legitimate and only a value starting with "!" is a command; pager.<cmd> is a boolean unless it names a
// pager program.
var (
	reSubmoduleUpdate = regexp.MustCompile(`^submodule\..+\.update$`)
	rePagerKey        = regexp.MustCompile(`^pager\..+$`)
	// reBool is what git reads as a boolean: true/yes/on, false/no/off, "" or an integer (git_parse_maybe_bool).
	reBool = regexp.MustCompile(`^(true|false|yes|no|on|off|[+-]?[0-9]+[kmg]?)?$`)
)

// A setting's subsection can be a URL (http.<url>.*, url.<base>.insteadOf, remote.<url>.url) with credentials in it, so
// a refusal names the setting only through shownName.
var (
	// reURLPrefix is what may stand before "://" in a subsection: a scheme, also behind a remote helper's name or an
	// includeIf condition on remote URLs.
	reURLPrefix = regexp.MustCompile(`^(hasconfig:remote\.\*\.url:|[a-z0-9-]+::)?[a-z][a-z0-9+.-]*$`)
	// reHostPort is a URL's host, with its port if it has one, once the user information is off.
	reHostPort = regexp.MustCompile(`^(\[[0-9a-f:.]+\]|[a-z0-9._*-]*)(:([0-9]+|\*))?$`)
)

// shownName is a setting's name as a refusal shows it: a URL or SSH address in the subsection loses its user name,
// password, query and fragment. The host and path stay, so that the setting can still be found. A subsection that
// cannot be cut safely is left out.
func shownName(name string) string {
	first, last := strings.IndexByte(name, '.'), strings.LastIndexByte(name, '.')
	if first == last {
		return name // section.key, or no dot at all: no subsection
	}
	sub, ok := withoutCredentials(name[first+1 : last])
	if !ok {
		sub = "<not shown>"
	}
	return name[:first+1] + sub + name[last:]
}

// withoutCredentials cuts everything up to the last "@" (a password may hold "/", "@" or ":" unescaped) and everything
// from the first "?" or "#". It reports false when that is not certain to leave no part of a credential behind.
func withoutCredentials(s string) (string, bool) {
	prefix, rest, isURL := strings.Cut(s, "://")
	if !isURL {
		prefix, rest = "", s
	} else if !reURLPrefix.MatchString(prefix) {
		return "", false
	} else {
		prefix += "://"
	}
	at := strings.LastIndexByte(rest, '@')
	if end := strings.IndexAny(rest, "?#"); end >= 0 {
		if at > end {
			return "", false // a password with "?" or "#", or a query with "@": they can't be told apart
		}
		rest = rest[:end]
	}
	rest = rest[at+1:]
	if host, _, _ := strings.Cut(rest, "/"); isURL && !reHostPort.MatchString(host) {
		return "", false // a port that is no number may be a password, a "%" may be an escaped "@"
	}
	return prefix + rest, true
}

// ConfigListArgs is the git command whose output UnsafeConfig checks.
var ConfigListArgs = []string{"config", "--list", "--show-scope", "-z"}

// core.worktree is in the list above for another reason: it points git's work tree at any folder, so `reset --hard`,
// `checkout` or `merge` would write there instead of in the checkout. core.bare = true does the same from the other
// side (it hides the work tree), but a bare repository legitimately sets it and `git init` writes core.bare = false
// into every checkout, so it is judged by what git reports for a checkout (Git.CheckoutIdentity).

// UnsafeConfig checks `git config --list --show-scope -z` output (ConfigListArgs). Every NUL-terminated field is the
// scope (when scoped) or an entry: a name, and a newline and the value unless the key has none. With scopes, only
// the repository's own (local and worktree) entries are checked: command-line options are SpaceMan's, and the node's
// global and system configuration belong to its operator.
func UnsafeConfig(list string, scoped bool) error {
	fields := strings.Split(list, "\x00")
	step := 1
	if scoped {
		step = 2
	}
	for i := 0; i+step-1 < len(fields); i += step {
		entry := fields[i+step-1]
		if scoped && fields[i] != "local" && fields[i] != "worktree" {
			continue
		}
		name, value, hasValue := strings.Cut(entry, "\n")
		name = strings.ToLower(strings.TrimSpace(name))
		// git does not trim a quoted value, so pager.<cmd> = "true " names a program: judge it untrimmed. The
		// submodule update check trims, which errs safe.
		raw := strings.ToLower(value)
		value = strings.TrimSpace(raw)
		switch {
		case name == "":
			continue
		case weakensTLS(name, raw, hasValue):
			return fmt.Errorf("the repository's git configuration sets %s, which would weaken TLS for SpaceMan's connections; remove it from .git/config (a setting the node needs belongs in the node's own git configuration)", shownName(name))
		case reURLRemote.MatchString(name):
			return fmt.Errorf("the repository's git configuration sets %s, which would change where SpaceMan's requests go; remove it from .git/config", shownName(name))
		case unsafeConfig.MatchString(name),
			reSubmoduleUpdate.MatchString(name) && strings.HasPrefix(value, "!"),
			rePagerKey.MatchString(name) && !reBool.MatchString(raw):
			return fmt.Errorf("the repository's git configuration sets %s, which would run a program for SpaceMan; remove it from .git/config", shownName(name))
		}
	}
	return nil
}

// Guarded reports whether a git subcommand works inside an existing repository and so needs its configuration
// checked first.
func Guarded(sub string) bool {
	switch sub {
	case "init", "clone", "config", "--version", "version":
		return false
	}
	return true
}
