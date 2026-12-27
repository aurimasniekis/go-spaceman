// Package secrets finds likely secrets in text (ADR-0130 points 6 and 9, SM-INQ-014). The node masks a repository file with
// it before an inquiry sees any of it. There is one set of patterns: whoever else has to know a secret uses this one.
//
// It finds known formats, what is assigned to a name that says it is a secret, and long random strings. It can't find a
// secret that looks like an ordinary word in an ordinary place. In doubt it finds one too many.
package secrets

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// Masked stands where a secret was.
const Masked = "[masked]"

// Class says what a secret was found as.
type Class string

// Classes.
const (
	PrivateKey Class = "private_key"
	Token      Class = "token"
	Assignment Class = "assignment"
	Random     Class = "random"
)

// Finding is one likely secret: text[Start:End].
type Finding struct {
	Class      Class
	Start, End int
}

// Options tune what is found.
type Options struct {
	// Code: the text is source code, where a bare name after "password =" is a variable and not a password.
	Code bool
}

var (
	rePEM = regexp.MustCompile(`(?s)-----BEGIN [^-\n]{0,60}(?:PRIVATE KEY|Static key)[^-\n]{0,20}-----.*?-----END [^-\n]{0,60}(?:PRIVATE KEY|Static key)[^-\n]{0,20}-----` +
		`|---- BEGIN SSH2 ENCRYPTED PRIVATE KEY ----.*?---- END SSH2 ENCRYPTED PRIVATE KEY ----`)
	// rePEMStart is a key whose end is missing: its lines are masked as long as they look like one.
	rePEMStart = regexp.MustCompile(`----[- ]BEGIN [^-\n]{0,60}(?:PRIVATE KEY|Static key)[^-\n]{0,20}[- ]----|PuTTY-User-Key-File-[0-9]`)
	reKeyLine  = regexp.MustCompile(`^[\s"'\x60+\\#/*;,>|.-]*(?:[A-Za-z0-9+/=]*|[A-Za-z0-9-]{1,40}: [^\n]*)(?:\\[nr])*[\s"'\x60+\\;,)]*$`)

	// tokens are the formats that say themselves what they are. Each pattern is tried only on a text that holds one of its
	// literals, because a search masks every file it looks at.
	tokens = []format{
		{[]string{"AKIA", "ASIA", "ABIA", "ACCA"}, regexp.MustCompile(`\b(?:AKIA|ASIA|ABIA|ACCA)[0-9A-Z]{16}\b`)},
		{[]string{"gh"}, regexp.MustCompile(`\bgh[a-z]_[A-Za-z0-9]{16,}`)},
		{[]string{"github_pat_"}, regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{16,}`)},
		{[]string{"gl"}, regexp.MustCompile(`\bgl[a-z]{2,8}-[A-Za-z0-9_-]{16,}`)},
		{[]string{"xox", "xapp-"}, regexp.MustCompile(`\b(?:xox[a-z]|xapp)-[A-Za-z0-9-]{8,}`)},
		{[]string{"hooks.slack.com/"}, regexp.MustCompile(`hooks\.slack\.com/(?:services|workflows)/[A-Za-z0-9/_-]+`)},
		{[]string{"/api/webhooks/"}, regexp.MustCompile(`discord(?:app)?\.com/api/webhooks/[A-Za-z0-9/_-]+`)},
		{[]string{"k_live_", "k_test_"}, regexp.MustCompile(`\b[srp]k_(?:live|test)_[A-Za-z0-9]{8,}`)},
		{[]string{"whsec_"}, regexp.MustCompile(`\bwhsec_[A-Za-z0-9+/=]{8,}`)},
		{[]string{"AIza"}, regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{30,}`)},
		{[]string{"ya29."}, regexp.MustCompile(`\bya29\.[0-9A-Za-z_-]{16,}`)},
		{[]string{"GOCSPX-"}, regexp.MustCompile(`\bGOCSPX-[0-9A-Za-z_-]{16,}`)},
		{[]string{"sk-"}, regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}`)},
		{[]string{"npm_"}, regexp.MustCompile(`\bnpm_[A-Za-z0-9]{20,}`)},
		{[]string{"pypi-"}, regexp.MustCompile(`\bpypi-[A-Za-z0-9_-]{16,}`)},
		{[]string{"dckr_"}, regexp.MustCompile(`\bdckr_[a-z]{2,4}_[A-Za-z0-9_-]{16,}`)},
		{[]string{"hf_"}, regexp.MustCompile(`\bhf_[A-Za-z0-9]{16,}`)},
		{[]string{"SG."}, regexp.MustCompile(`\bSG\.[A-Za-z0-9_-]{16,}\.[A-Za-z0-9_-]{16,}`)},
		{[]string{"hvs.", "hvb.", "hvr."}, regexp.MustCompile(`\bhv[sbr]\.[A-Za-z0-9_-]{16,}`)},
		{[]string{"_v1_"}, regexp.MustCompile(`\bdo[opr]_v1_[a-f0-9]{16,}`)},
		{[]string{"shp"}, regexp.MustCompile(`\bshp[a-z]{2}_[A-Fa-f0-9]{16,}`)},
		{[]string{"lin_"}, regexp.MustCompile(`\blin_(?:api|oauth)_[A-Za-z0-9]{16,}`)},
		{[]string{"ATATT"}, regexp.MustCompile(`\bATATT[A-Za-z0-9_=-]{16,}`)},
		{[]string{"dapi"}, regexp.MustCompile(`\bdapi[a-f0-9]{32}`)},
		{[]string{".atlasv1."}, regexp.MustCompile(`\b[A-Za-z0-9]{14}\.atlasv1\.[A-Za-z0-9_=-]{32,}`)},
		{[]string{"AGE-SECRET-KEY-1"}, regexp.MustCompile(`\bAGE-SECRET-KEY-1[0-9A-Za-z]{16,}`)},
		{[]string{"spaceman_"}, regexp.MustCompile(`\bspaceman_[a-z]{2,4}_[A-Za-z0-9_-]{8,}`)},
		{[]string{"eyJ"}, regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{6,}\.[A-Za-z0-9_-]{6,}(?:\.[A-Za-z0-9_-]*){0,3}`)},
	}
	// reTelegram is a bot token, from its colon on; the bot's number stands before it.
	reTelegram = regexp.MustCompile(`^:[A-Za-z0-9_-]{35}\b`)
	// reUserInfo is a login in a URL, its group: "user:password" or one long name, before the "@".
	reUserInfo = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://([^\s/"'\x60<>@]*:[^\s"'\x60<>@]+|[^\s/:"'\x60<>@]{16,})@`)
	reHeader   = regexp.MustCompile(`(?i)\b(?:bearer|basic|digest|apikey)[ \t]+([A-Za-z0-9._~+/=-]{8,})`)
	// reElement and reFlag read the value that follows a name in an XML element and after a command's flag.
	reElement = regexp.MustCompile(`^(?:[ \t][^<>\n]*)?>([^<]+)<`)
	reFlag    = regexp.MustCompile(`^[ \t]+("[^"\n]*"|'[^'\n]*'|[^\s"'-][^\s]*)`)

	// reOperator is what stands between the name and its value: a closing quote or bracket, perhaps a type, and a sign.
	reOperator = regexp.MustCompile(`^["'\x60]?\]?[ \t]*(?::?[ \t]*[\w&*<>\[\].?|]{1,60}[ \t]*)?(:=|=>|[=!]==?|=|:|\()[ \t]*`)
	// Anchored once, in front: with an anchor in each alternative it would look through the whole text.
	reQuoted   = regexp.MustCompile(`^[a-zA-Z&@$]{0,3}(?:(?s:"""(.*?)"""|'''(.*?)'''|\x60([^\x60]*)\x60)|"((?:[^"\\\n]|\\.)*)"|'((?:[^'\\\n]|\\.)*)')`)
	reBlock    = regexp.MustCompile(`^[|>][-+0-9]*[ \t]*\n((?:[ \t]+[^\n]*\n?|[ \t]*\n)+)`)
	reBare     = regexp.MustCompile(`^[^\s"'\x60,;(){}\[\]<>]+`)
	reVariable = regexp.MustCompile(`^[&*!]*[A-Za-z_$][A-Za-z_]*(?:(?:\.|->|::|\?\.)[A-Za-z_]\w*)*$`)

	reHex = regexp.MustCompile(`\b(?:0x)?(?:[0-9a-f]{32,}|[0-9A-F]{32,})\b`)
)

// names say by themselves that their value is a secret, and keyNames what makes a name of a "key" after it.
var (
	names    = []string{"password", "passwd", "passphrase", "pwd", "secret", "credential", "token", "dsn", "connectionstring", "connection_string", "connection-string"}
	keyNames = []string{"api", "access", "account", "private", "signing", "encryption", "master", "shared", "auth"}
)

type format struct {
	literals []string
	re       *regexp.Regexp
}

func containsAny(s string, literals ...string) bool {
	return slices.ContainsFunc(literals, func(l string) bool { return strings.Contains(s, l) })
}

// noValue are bare words that are no secret, whatever they are assigned to.
var noValue = map[string]bool{"null": true, "nil": true, "none": true, "true": true, "false": true, "undefined": true, "string": true, "str": true,
	"bool": true, "boolean": true, "int": true, "number": true, "bytes": true, "required": true, "optional": true, "yes": true, "no": true}

// Find returns the likely secrets of a text, in order and without overlap. It fails on text it can't read: then nothing
// is known about it.
func Find(text string, o Options) (found []Finding, err error) {
	if !utf8.ValidString(text) {
		return nil, errors.New("not valid UTF-8")
	}
	defer func() {
		if r := recover(); r != nil {
			found, err = nil, fmt.Errorf("finding secrets panicked: %v", r)
		}
	}()
	add := func(c Class, start, end int) {
		if start < end {
			found = append(found, Finding{c, start, end})
		}
	}
	group := func(c Class, re *regexp.Regexp) {
		for _, m := range re.FindAllStringSubmatchIndex(text, -1) {
			add(c, m[2], m[3])
		}
	}
	low := lower(text)
	if containsAny(text, "BEGIN ", "PuTTY-User-Key-File-") {
		for _, m := range rePEM.FindAllStringIndex(text, -1) {
			add(PrivateKey, m[0], m[1])
		}
		for _, m := range rePEMStart.FindAllStringIndex(text, -1) {
			add(PrivateKey, m[0], keyEnd(text, m[1]))
		}
	}
	for _, f := range tokens {
		if containsAny(text, f.literals...) {
			for _, m := range f.re.FindAllStringIndex(text, -1) {
				add(Token, m[0], m[1])
			}
		}
	}
	if strings.Contains(text, "://") {
		group(Token, reUserInfo)
	}
	if containsAny(low, "bearer", "basic", "digest", "apikey") {
		group(Token, reHeader)
	}
	named := nameEnds(low)
	masked := 0 // a value can hold more names, which need no look once all of it is found
	for _, end := range slices.Sorted(maps.Keys(named)) {
		if end <= masked {
			continue
		}
		if s, e, ok := element(text, named[end], end); ok {
			add(Assignment, s, e)
			masked = e
			continue
		}
		if s, e, ok := value(text, named[end], end, o); ok {
			add(Assignment, s, e)
			masked = max(masked, e)
		}
	}
	runs(text, func(start, end int) {
		if end-start >= 32 {
			for _, m := range reHex.FindAllStringIndex(text[start:end], -1) {
				add(Random, start+m[0], start+m[1])
			}
		}
		if random(text[start:end]) {
			add(Random, start, end)
		}
	})
	for at := 0; ; at++ {
		i := strings.IndexByte(text[at:], ':')
		if i < 0 {
			break
		}
		at += i
		start := at
		for start > 0 && text[start-1] >= '0' && text[start-1] <= '9' {
			start--
		}
		if n := at - start; n < 8 || n > 10 {
			continue
		}
		if m := reTelegram.FindStringIndex(text[at:]); m != nil {
			add(Token, start, at+m[1])
		}
	}
	slices.SortFunc(found, func(a, b Finding) int {
		if a.Start != b.Start {
			return a.Start - b.Start
		}
		return b.End - a.End
	})
	out := found[:0]
	for _, f := range found {
		if n := len(out); n > 0 && f.Start < out[n-1].End {
			out[n-1].End = max(out[n-1].End, f.End)
			continue
		}
		out = append(out, f)
	}
	return out, nil
}

// Mask replaces every likely secret of a text. The text keeps its number of lines. On an error there is no text to show.
func Mask(text string, o Options) (string, error) {
	found, err := Find(text, o)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	at := 0
	for _, f := range found {
		b.WriteString(text[at:f.Start])
		b.WriteString(Masked)
		for range strings.Count(text[f.Start:f.End], "\n") {
			b.WriteString("\n" + Masked)
		}
		at = f.End
	}
	b.WriteString(text[at:])
	out := b.String()
	if strings.Count(out, "\n") != strings.Count(text, "\n") {
		return "", errors.New("masking changed the number of lines")
	}
	return out, nil
}

// lower lowers ASCII letters, so that every byte keeps its place.
func lower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

func word(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

// nameEnds finds the names in a lowered text that say their value is a secret: where each ends, and where its telling
// part starts.
func nameEnds(low string) map[int]int {
	out := map[int]int{}
	from, to := 0, 0 // the last stretch walked, so that a long one is walked once
	take := func(start, end int) {
		if start >= from && end <= to {
			end = to
		} else {
			from = start
		}
		for end < len(low) && (word(low[end]) || low[end] == '.' || low[end] == '-') {
			end++
		}
		to = end
		if s, ok := out[end]; !ok || start < s {
			out[end] = start
		}
	}
	each := func(name string, fn func(start, end int)) {
		for at := 0; ; {
			i := strings.Index(low[at:], name)
			if i < 0 {
				return
			}
			fn(at+i, at+i+len(name))
			at += i + len(name)
		}
	}
	for _, name := range names {
		each(name, func(start, end int) {
			// Short ones count only where a word starts, and one also has to end there.
			begins := start == 0 || !word(low[start-1])
			if name == "pwd" && !begins && low[start-1] != '_' || name == "dsn" && (!begins || end < len(low) && word(low[end])) {
				return
			}
			take(start, end)
		})
	}
	each("key", func(start, end int) {
		before := low[:start]
		if before != "" && (before[len(before)-1] == '_' || before[len(before)-1] == '-') {
			before = before[:len(before)-1]
		}
		for _, k := range keyNames {
			if strings.HasSuffix(before, k) {
				take(len(before)-len(k), end)
				return
			}
		}
	})
	return out
}

// runs gives fn every unbroken stretch of letters, digits and what encodings add to them that is long enough to be judged.
func runs(text string, fn func(start, end int)) {
	start := 0
	for i := 0; i <= len(text); i++ {
		if i < len(text) && (word(text[i]) || strings.IndexByte("+/=-", text[i]) >= 0) {
			continue
		}
		if i-start >= window {
			fn(start, i)
		}
		start = i + 1
	}
}

// keyEnd is where a key without an end stops: before the first line that doesn't look like one.
func keyEnd(text string, from int) int {
	end := lineEnd(text, from)
	for end < len(text) {
		next := lineEnd(text, end+1)
		if !reKeyLine.MatchString(text[end+1 : next]) {
			break
		}
		end = next
	}
	return end
}

func lineEnd(text string, from int) int {
	if i := strings.IndexByte(text[from:], '\n'); i >= 0 {
		return from + i
	}
	return len(text)
}

// element finds the value of a name that is an XML element's or a command's flag.
func element(text string, start, end int) (int, int, bool) {
	from := start
	for from > 0 && start-from < 100 && (word(text[from-1]) || strings.IndexByte(":.-", text[from-1]) >= 0) {
		from--
	}
	re := reFlag
	if from > 0 && text[from-1] == '<' {
		re = reElement
	} else if !strings.HasPrefix(text[from:], "--") {
		return 0, 0, false
	}
	m := re.FindStringSubmatchIndex(text[end:])
	if m == nil {
		return 0, 0, false
	}
	return end + m[2], end + m[3], true
}

// value finds what is assigned to the name text[start:end], or passed to it.
func value(text string, start, end int, o Options) (int, int, bool) {
	rest := text[end:]
	m := reOperator.FindStringSubmatchIndex(rest)
	if m == nil {
		return 0, 0, false
	}
	op := rest[m[2]:m[3]]
	at := end + m[1]
	rest = text[at:]
	if op == ":" {
		if b := reBlock.FindStringSubmatchIndex(rest); b != nil {
			return at + b[2], at + b[2] + len(strings.TrimRight(rest[b[2]:b[3]], "\n")), true
		}
	}
	// A quoted value may start on the next line.
	quoted := strings.TrimLeft(rest, " \t\r\n")
	if q := reQuoted.FindStringSubmatchIndex(quoted); q != nil {
		off := at + len(rest) - len(quoted)
		for i := 2; i+1 < len(q); i += 2 {
			if q[i] >= 0 {
				return off + q[i], off + q[i+1], strings.TrimSpace(quoted[q[i]:q[i+1]]) != ""
			}
		}
	}
	if op == "(" || op == "==" || op == "!=" || op == "===" || op == "!==" {
		return 0, 0, false
	}
	bare := reBare.FindString(rest)
	if bare == "" || noValue[strings.ToLower(bare)] || strings.HasPrefix(bare, "$") {
		return 0, 0, false
	}
	// NAME=value, as a shell or an environment file writes it, is a value in code too.
	tight := op == "=" && m[0] == 0 && m[1] == 1 && strings.ToUpper(text[start:end]) == text[start:end]
	if o.Code && !tight {
		if after := rest[len(bare):]; reVariable.MatchString(bare) || strings.HasPrefix(after, "(") || strings.HasPrefix(after, "[") || strings.HasPrefix(after, "{") || strings.HasPrefix(after, "<") {
			return 0, 0, false
		}
	}
	return at, at + len(bare), true
}

// window is the length a random string is judged by.
const window = 20

// random reports whether some stretch of a run of letters and digits changes between small letters, capitals and digits as
// often as chance does. Words, also in CamelCase and snake_case, keep to one kind for longer.
func random(run string) bool {
	kind := func(c byte) int {
		switch {
		case c >= 'a' && c <= 'z':
			return 0
		case c >= 'A' && c <= 'Z':
			return 1
		case c >= '0' && c <= '9':
			return 2
		}
		return 3
	}
	for from := 0; from+window <= len(run); from++ {
		var n [4]int
		changes := 0
		for i := from; i < from+window; i++ {
			k := kind(run[i])
			n[k]++
			if i > from && kind(run[i-1]) != k {
				changes++
			}
		}
		if n[0] > 0 && n[1] > 0 && n[2] > 0 && changes >= 8 || n[3] == 0 && n[2] >= 4 && changes >= 6 && (n[0] == 0 || n[1] == 0) {
			return true
		}
	}
	return false
}
