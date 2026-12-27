package inquiries

import (
	"context"
	"html"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/aurimasniekis/go-spaceman/internal/secrets"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// The scan of an answer and its evidence (ADR-0130 point 9, SM-INQ-014): the only automatic barrier before an answer
// leaves. It stops accidents, not someone who tries: what is encoded, translated or paraphrased passes. In doubt it holds.
//
// What it finds is said by class only, never with the text.

// Classes of findings, besides those of internal/secrets.
const (
	foundEncoded    = "encoded"
	foundIP         = "ip_address"
	foundHost       = "internal_host"
	foundName       = "real_name"
	foundPath       = "local_path"
	foundSystem     = "system_details"
	foundMail       = "email_address"
	foundUnreadable = "unreadable"
	foundHidden     = "hidden_characters"
)

// classes are looked for in lowered text.
var classes = []struct {
	name string
	re   *regexp.Regexp
}{
	// A long run of letters and digits, or bytes written one by one.
	{foundEncoded, regexp.MustCompile(`[a-z0-9+=]{40,}|(?:(?:%|\\x|0x)[0-9a-f]{2}[,\s]*){6}`)},
	{foundIP, regexp.MustCompile(`(?:^|[^\w.])\d{1,3}(?:\.\d{1,3}){3}(?:$|[^\w])|\b(?:[0-9a-f]{2}[:-]){5}[0-9a-f]{2}\b`)},
	{foundHost, regexp.MustCompile(`[a-z0-9_-]\.(?:local|internal|lan|corp|intranet|localdomain|home\.arpa)\b`)},
	// A single label in a URL.
	{foundHost, regexp.MustCompile(`\b[a-z][a-z0-9+.-]*://(?:[^\s/@]*@)?[a-z0-9_-]+(?::\d+)?(?:$|[^\w.:-])`)},
	{foundPath, regexp.MustCompile(`(?:^|[^\w./~-])/(?:bin|boot|dev|etc|home|lib|lib64|media|mnt|nix|opt|private|proc|root|run|sbin|snap|srv|sys|tmp|usr|users|var|volumes|library|workspaces?)\b`)},
	{foundPath, regexp.MustCompile(`(?:^|[^\w~])~[\w.-]*/|\$\{?home\b|%(?:userprofile|appdata|homepath)%|\b[a-z]:\\\w|\\\\[\w.-]+\\\w|\bfile:/`)},
	{foundSystem, regexp.MustCompile(`\b(?:linux|darwin|kernel)\s+(?:kernel\s+|version\s+|release\s+)*v?\d+\.\d+|\b\d+\.\d+\.\d+-\d+(?:\.\d+)*-[a-z]\w*|\b\d+\.\d+\.\d+\S*\.(?:el\d|fc\d|amzn\d)`)},
	{foundSystem, regexp.MustCompile(`\b(?:ubuntu|debian|fedora|centos|rhel|red hat enterprise linux|alpine|rocky|almalinux|opensuse|macos|mac os x|windows|windows server|raspbian|amazon)(?: linux)? (?:version )?v?\d`)},
	{foundSystem, regexp.MustCompile(`\bos version\b|(?m:^\W*(?:platform|shell|os)\W*:\W*\w)|\bworking directory\W*:|\buname -|\bscratchpad directory\b`)},
	{foundMail, regexp.MustCompile(`[\w.+%-]@(?:[\w-]+\.)+[a-z]{2,}\b`)},
}

// publicHosts serve everyone's repositories, so their names tell nothing.
var publicHosts = []string{"github.com", "gitlab.com", "bitbucket.org", "codeberg.org"}

// NewScan returns the scan for Options.Scan.
func NewScan(s *store.Store) func(ctx context.Context, spaceID, answer string, evidence []Evidence) (bool, string, error) {
	return func(ctx context.Context, spaceID, answer string, evidence []Evidence) (bool, string, error) {
		set, err := settingsOf(ctx, s.R(), spaceID)
		if err != nil {
			return true, "", err
		}
		rows, err := s.R().ListInquiryScanNames(ctx)
		if err != nil {
			return true, "", err
		}
		var real []string
		for _, r := range rows {
			real = append(append(real, r.Name), urlNames(r.Url)...)
		}
		public := slices.Clone(set.PublicNames)
		for _, r := range set.Repositories {
			public = append(public, r.PublicLabel)
		}
		texts := []string{withoutRevisions(answer, evidence)}
		for _, e := range evidence {
			_, path, _ := strings.Cut(e.Reference, ":") // the public label stands before it
			texts = append(texts, path)
		}
		found, err := scanTexts(ctx, texts, newNames(real, public))
		if err != nil {
			return true, "", err
		}
		return len(found) > 0, strings.Join(found, ", "), nil
	}
}

// withoutRevisions leaves out the commit IDs that the evidence names to the asker anyway.
func withoutRevisions(answer string, evidence []Evidence) string {
	for _, e := range evidence {
		if reObject.MatchString(e.Revision) {
			answer = regexp.MustCompile(`\b`+e.Revision+`\b`).ReplaceAllLiteralString(answer, "commit")
		}
	}
	return answer
}

// scanTexts returns the classes found in any of the texts, sorted.
func scanTexts(ctx context.Context, texts []string, n names) ([]string, error) {
	var out []string
	for _, t := range texts {
		// As it is and with entities resolved: a character that shows nothing can carry text past the person who reads.
		if hidden(t) || hidden(html.UnescapeString(t)) {
			out = append(out, foundHidden)
		}
		variants, ok := readings(t)
		if !ok {
			out = append(out, foundUnreadable)
			continue
		}
		for _, v := range variants {
			found, err := secrets.Find(ctx, v, secrets.Options{})
			if err != nil {
				return nil, err
			}
			for _, f := range found {
				out = append(out, string(f.Class))
			}
			low := strings.ToLower(v)
			for _, c := range classes {
				if c.re.MatchString(low) {
					out = append(out, c.name)
				}
			}
			if hasIPv6(low) {
				out = append(out, foundIP)
			}
			if n.in(v) {
				out = append(out, foundName)
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out), ctx.Err()
}

// hidden reports a character that shows nothing where ordinary text has none. An emoji's own variation selector and the
// joiner between two emoji are ordinary; anything else, tags and fillers included, is not.
func hidden(text string) bool {
	const (
		textStyle, emojiStyle = 0xfe0e, 0xfe0f
		joiner, keycap        = 0x200d, 0x20e3
		blankBraille          = 0x2800
	)
	runes := []rune(text)
	at := func(i int) rune {
		if i < 0 || i >= len(runes) {
			return 0
		}
		return runes[i]
	}
	for i, c := range runes {
		switch {
		case c == textStyle || c == emojiStyle:
			// After a symbol, or in a keycap such as 1, the selector and U+20E3.
			if prev := at(i - 1); emoji(prev) || strings.ContainsRune("©®‼⁉↔↕↖↗↘↙↩↪", prev) ||
				strings.ContainsRune("#*0123456789", prev) && at(i+1) == keycap {
				continue
			}
			return true
		case c == joiner:
			// Between two emoji; the first may carry a selector or a skin tone.
			prev := at(i - 1)
			if (emoji(prev) || prev == emojiStyle || prev >= 0x1f3fb && prev <= 0x1f3ff) && emoji(at(i+1)) {
				continue
			}
			return true
		case c == blankBraille || unicode.In(c, unicode.Cf, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point):
			return true
		}
	}
	return false
}

// emoji reports a symbol of the blocks that hold emoji.
func emoji(c rune) bool {
	return unicode.Is(unicode.So, c) && (c >= 0x2139 && c <= 0x27bf || c >= 0x2934 && c <= 0x2935 || c >= 0x2b00 && c <= 0x2bff ||
		c >= 0x3030 && c <= 0x3299 || c >= 0x1f000)
}

// unmark removes what Markdown puts into a word that is shown without it.
var unmark = regexp.MustCompile("\\\\([!-/:-@\\[-^{-~_])|\\*+|\x60+|~~")

// readings are the ways a text can be read: as it is, normalised, and as shown once Markdown is rendered, where an entity can
// stand for any character. It reports false for a text that can't be read.
func readings(text string) ([]string, bool) {
	if !utf8.ValidString(text) {
		return nil, false
	}
	normal, ok := normalised(text)
	if !ok {
		return nil, false
	}
	shown, ok := normalised(html.UnescapeString(normal))
	return []string{text, normal, unmark.ReplaceAllString(shown, "$1")}, ok
}

// normalised is a text without invisible characters and with one form of each other. It reports false for a control
// character or one that means nothing.
func normalised(text string) (string, bool) {
	const ideographicStop = 0x3002
	normal := strings.Map(func(c rune) rune {
		switch {
		case unicode.In(c, unicode.Cf, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point):
			return -1
		case unicode.Is(unicode.Pd, c):
			return '-'
		case unicode.Is(unicode.Zs, c):
			return ' '
		case c == ideographicStop:
			return '.'
		}
		return c
	}, norm.NFKC.String(text))
	for _, c := range normal {
		if unicode.IsControl(c) && c != '\n' && c != '\t' && c != '\r' || c == utf8.RuneError || unicode.In(c, unicode.Co, unicode.Cs) {
			return "", false
		}
	}
	return normal, true
}

func hasIPv6(low string) bool {
	for _, f := range strings.FieldsFunc(low, func(c rune) bool {
		return c != ':' && c != '.' && c != '_' && !unicode.IsLetter(c) && !unicode.IsDigit(c)
	}) {
		f = strings.TrimRight(f, ".")
		if strings.Count(f, ":") < 2 || strings.Trim(f, ":") == "" {
			continue
		}
		for _, a := range []string{f, strings.TrimSuffix(f, ":")} { // a colon may follow it
			if _, err := netip.ParseAddr(a); err == nil {
				return true
			}
		}
	}
	return false
}

// urlNames are the names a repository's URL holds: its owners, its own, and its host unless everyone knows it.
func urlNames(raw string) []string {
	if raw == "" {
		return nil
	}
	host, path := "", raw
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		host, path = u.Hostname(), u.Path
	} else if at, rest, ok := strings.Cut(raw, ":"); ok && !strings.Contains(at, "/") { // user@host:owner/name
		host, path = at[strings.LastIndex(at, "@")+1:], rest
	}
	parts := strings.Split(strings.Trim(strings.TrimSuffix(strings.TrimRight(path, "/"), ".git"), "/"), "/")
	if host == "" { // a folder, whose path is none of the names
		return parts[len(parts)-1:]
	}
	if !slices.Contains(publicHosts, strings.ToLower(host)) {
		parts = append(parts, host)
	}
	return parts
}

// names finds real names in a text, however their words are joined: my-app, my_app, MyApp and "my app" are one.
type names struct {
	real, public map[string]bool
	longest      int // the most words a name is looked for in
}

func newNames(real, public []string) names {
	n := names{real: map[string]bool{}, public: map[string]bool{}}
	add := func(to map[string]bool, name string) {
		if w := words(name); len(w) > 0 {
			to[strings.Join(w, "")] = true
			n.longest = max(n.longest, len(w))
		}
	}
	for _, s := range public {
		add(n.public, s)
	}
	for _, s := range real {
		add(n.real, s)
	}
	n.longest += 3 // a name of one word can be written as more
	return n
}

// in reports whether the text has a real name that is not part of a public one: "app" says nothing in the public "my-app",
// but does alone, and the public "my-app" doesn't let "my-app-secrets" through.
func (n names) in(text string) bool {
	w := words(text)
	type span struct{ from, to int }
	var public, real []span
	for i := range w {
		s := ""
		for j := i; j < len(w) && j < i+n.longest; j++ {
			s += w[j]
			if n.public[s] {
				public = append(public, span{i, j})
			}
			if n.real[s] {
				real = append(real, span{i, j})
			}
		}
	}
	return slices.ContainsFunc(real, func(r span) bool {
		return !slices.ContainsFunc(public, func(p span) bool { return p.from <= r.from && r.to <= p.to })
	})
}

// words splits a text into lowered words, at everything but letters and digits, and inside CamelCase and before and after
// a number.
func words(text string) []string {
	var out []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			out = append(out, strings.ToLower(string(cur)))
			cur = cur[:0]
		}
	}
	prev := rune(0)
	for _, c := range norm.NFKC.String(text) {
		if !unicode.IsLetter(c) && !unicode.IsDigit(c) {
			flush()
			prev = 0
			continue
		}
		if prev != 0 && (unicode.IsUpper(c) && unicode.IsLower(prev) || unicode.IsDigit(c) != unicode.IsDigit(prev)) {
			flush()
		}
		cur = append(cur, c)
		prev = c
	}
	flush()
	return out
}
