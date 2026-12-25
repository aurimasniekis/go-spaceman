package memory

import (
	"regexp"
	"strings"
	"unicode"
)

// NotShown stands for a URL, or a part of a text, that can't be shown without risking a credential in it.
const NotShown = "<not shown>"

var (
	// reURLPrefix is what may stand before "://" in a setting or a remote: a scheme, also behind a remote helper's name
	// or an includeIf condition on remote URLs.
	reURLPrefix = regexp.MustCompile(`(?i)^(hasconfig:remote\.\*\.url:|[a-z0-9-]+::)?[a-z][a-z0-9+.-]*$`)
	// reHostPort is a URL's host, with its port if it has one, once the user information is off.
	reHostPort = regexp.MustCompile(`(?i)^(\[[0-9a-f:.]+\]|[a-z0-9._*-]+)(:([0-9]+|\*))?$`)
	// reSCP is an SSH address without "://". Its user name is the account to log in as, not a credential.
	reSCP = regexp.MustCompile(`(?i)^[a-z0-9._-]+@(\[[0-9a-f:.]+\]|[a-z0-9._*-]+):[^@]*$`)
	// reSSHPrefix is the prefix of an SSH URL, and reSSHUser a user name that stays in one.
	reSSHPrefix = regexp.MustCompile(`(?i)(^|[.:])(ssh|git\+ssh|ssh\+git)$`)
	reSSHUser   = regexp.MustCompile(`(?i)^[a-z0-9._-]+$`)
	// reEncoded is an escaped "@", ":", "?" or "#", escaped once or more, and reEncodedAt only the "@".
	reEncoded   = regexp.MustCompile(`(?i)%(25)*(40|3a|3f|23)`)
	reEncodedAt = regexp.MustCompile(`%(25)*40`)
	// reURLStart finds a URL in a text, and reWord the words of one.
	reURLStart = regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]*://`)
	reWord     = regexp.MustCompile(`\S+`)
)

// wordSpace is what ends a word of reWord: the ASCII spaces \S excludes. A URL ends where its word does.
const wordSpace = " \t\n\f\r"

// RedactURL is one URL, SSH address or path without its credentials: the user information, the query and the fragment.
// An SSH user name without a password stays: it is no credential and the URL does not work without it. Where the
// credentials can't be told apart from the rest, the result is NotShown, never a guess. changed reports whether
// anything was removed.
func RedactURL(raw string) (shown string, changed bool) {
	shown = redactURL(raw)
	return shown, shown != raw
}

func redactURL(raw string) string {
	if strings.IndexFunc(raw, unicode.IsControl) >= 0 {
		return NotShown
	}
	if strings.HasPrefix(raw, "/") && !strings.HasPrefix(raw, "//") || strings.HasPrefix(raw, "./") || strings.HasPrefix(raw, "../") {
		return raw // a local path
	}
	prefix, rest, isURL := strings.Cut(raw, "://")
	if !isURL {
		rest = raw
	} else if !reURLPrefix.MatchString(prefix) || strings.Contains(rest, "://") {
		return NotShown
	}
	if end := strings.IndexAny(rest, "?#"); end >= 0 {
		if strings.Contains(rest[end:], "@") {
			return NotShown // a password with "?" or "#", or a query with "@"
		}
		rest = rest[:end]
	}
	if !isURL {
		if reEncoded.MatchString(rest) || strings.Contains(rest, "@") && !reSCP.MatchString(rest) {
			return NotShown
		}
		return rest
	}
	host, path := rest, ""
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		host, path = rest[:i], rest[i:]
	}
	if strings.Contains(path, "@") {
		return NotShown // a password with "/", or a path with "@"
	}
	user := ""
	if at := strings.LastIndexByte(host, '@'); at >= 0 {
		if reSSHPrefix.MatchString(prefix) && reSSHUser.MatchString(host[:at]) {
			user = host[:at+1]
		}
		host = host[at+1:]
	} else if host == "" && strings.HasSuffix(strings.ToLower(prefix), "file") {
		if reEncoded.MatchString(path) {
			return NotShown
		}
		return prefix + "://" + path // file:///path
	}
	if !reHostPort.MatchString(host) || reEncoded.MatchString(path) {
		return NotShown // for example a port that is no number: it may be a password
	}
	return prefix + "://" + user + host + path
}

// RedactText is a text, such as git's error output, with every URL in it as RedactURL shows it. A password may hold
// quotes and spaces, so an "@" that comes later in the line and is in no URL of its own takes everything from the URL to
// it away. Redact a text before cutting it to a length: a cut may remove the "@" that shows where a password ends.
func RedactText(s string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = redactLine(l)
	}
	return strings.Join(lines, "\n")
}

func redactLine(line string) string {
	starts := reURLStart.FindAllStringIndex(line, -1)
	if starts == nil {
		return reWord.ReplaceAllStringFunc(line, redactWord)
	}
	// The ends of the last word with an "@", and of the last such word without a URL.
	lastAt, lastStray := 0, 0
	for _, w := range reWord.FindAllStringIndex(line, -1) {
		if word := line[w[0]:w[1]]; strings.Contains(word, "@") {
			lastAt = w[1]
			if !reURLStart.MatchString(word) {
				lastStray = w[1]
			}
		}
	}
	var b strings.Builder
	pos := 0
	for _, st := range starts {
		if st[0] < pos {
			continue // inside what was handled already
		}
		b.WriteString(reWord.ReplaceAllStringFunc(line[pos:st[0]], redactWord))
		end := len(line)
		if n := strings.IndexAny(line[st[0]:], wordSpace); n >= 0 {
			end = st[0] + n
		}
		u, tail := cutPunctuation(line[st[0]:end])
		shown := redactURL(u)
		upTo := lastStray
		if shown == NotShown {
			upTo = lastAt
		}
		if upTo > end {
			shown, tail, end = NotShown, "", upTo
		}
		b.WriteString(shown + tail)
		pos = end
	}
	b.WriteString(reWord.ReplaceAllStringFunc(line[pos:], redactWord))
	return b.String()
}

// redactWord hides a word without "://" that may be an address with a password (name:password@host).
func redactWord(w string) string {
	at := strings.LastIndexByte(w, '@')
	if at < 0 || !strings.Contains(w[:at], ":") {
		if !reEncodedAt.MatchString(w) {
			return w
		}
	}
	core := strings.TrimLeft(w, "'\"(<")
	_, tail := cutPunctuation(core)
	return w[:len(w)-len(core)] + NotShown + tail
}

// cutPunctuation splits the quotes and punctuation that follow a URL in a sentence from it.
func cutPunctuation(s string) (string, string) {
	u := strings.TrimRight(s, "'\"),;:.>")
	return u, s[len(u):]
}
