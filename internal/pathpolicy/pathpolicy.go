// Package pathpolicy decides which repository paths an inquiry may read (ADR-0130 point 7, SM-INQ-011). Central and the
// node both ask it, so a path the node would read by mistake is refused when it is recorded.
//
// It looks at names only. That a path is a regular text file of a bounded size, no symlink and no submodule, is for whoever
// opens it.
package pathpolicy

import (
	"errors"
	"fmt"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Disclosure levels. Each adds to the one before it.
const (
	ProjectSummary    = "project_summary"
	Documentation     = "documentation"
	TechnicalReadOnly = "technical_read_only"
)

// Why a path is not readable. Neither says which rule or pattern matched.
var (
	ErrInvalid    = errors.New("not a valid repository path")
	ErrUnreadable = errors.New("this path may not be read here")
)

// maxPath bounds a path, in bytes.
const maxPath = 1024

// textTypes and sourceTypes are closed lists. A type more in either is a change to ADR-0130.
var (
	textTypes   = set(".md .markdown .mdx .rst .adoc .txt")
	markdown    = set(".md .markdown .mdx")
	sourceTypes = set(".go .rs .c .h .cc .cpp .hpp .cs .java .kt .kts .scala .swift .m .mm .py .rb .php .pl .lua .ex .exs .erl .hs .clj " +
		".dart .zig .js .jsx .mjs .cjs .ts .tsx .vue .svelte .css .scss .less .sh .bash .zsh .ps1 .proto .graphql")
)

// denied are the names denied at every level, at any depth and in any letter case. Each is held against every part of a
// path, so that a folder of such a name is denied with everything in it.
var denied = strings.Fields(`
	.env .env.* *.env .envrc
	*.pem *.key *.p8 *.p12 *.pfx *.jks *.keystore *.ppk *.asc *.gpg *.pgp *.age *.kdbx *.crt *.cer *.der
	id_rsa* id_dsa* id_ecdsa* id_ed25519* known_hosts authorized_keys
	.netrc _netrc .npmrc .yarnrc* .pypirc .git-credentials .htpasswd .pgpass .my.cnf .dockercfg kubeconfig*
	secret.* secrets.* credential.* credentials.* secrets .secrets credentials .ssh .aws .gnupg .kube .docker
	*.tfstate *.tfstate.* *.tfvars *.tfvars.json *.db *.sqlite *.sqlite3 *.dump .terraform group_vars host_vars
	agents.md claude.md claude.local.md gemini.md copilot-instructions.md .cursorrules .windsurfrules .mcp.json .aider*
	.claude .codex .cursor .git`)

func set(s string) map[string]bool {
	m := map[string]bool{}
	for _, f := range strings.Fields(s) {
		m[f] = true
	}
	return m
}

// Policy is what one repository's inquiries may read.
type Policy struct {
	rank   int
	listed []pattern
	denied []pattern
}

// pattern is an operator's entry, split into the parts of a path.
type pattern struct {
	parts []string
	// anywhere: one name, denied at any depth, not only at the top.
	anywhere bool
}

// New builds the policy of a level with the paths the operator lists and denies. An entry it can't read is an error: a
// policy is never built without it.
func New(level string, listed, deniedPaths []string) (*Policy, error) {
	p := &Policy{}
	switch level {
	case ProjectSummary:
		p.rank = 1
	case Documentation:
		p.rank = 2
	case TechnicalReadOnly:
		p.rank = 3
	default:
		return nil, fmt.Errorf("unknown disclosure level %q", level)
	}
	for _, e := range listed {
		parts, err := parse(e)
		if err != nil {
			return nil, err
		}
		p.listed = append(p.listed, pattern{parts: parts})
	}
	for _, e := range deniedPaths {
		parts, err := parse(e)
		if err != nil {
			return nil, err
		}
		for i := range parts {
			parts[i] = fold(parts[i])
		}
		p.denied = append(p.denied, pattern{parts: parts, anywhere: len(parts) == 1 && !strings.HasPrefix(e, "/")})
	}
	return p, nil
}

// ValidEntry checks an entry of the operator's listed or denied paths: a file or folder from the top of the repository,
// "/" between its parts, where "*" stands for any characters and "?" for one, both within one part. A folder stands for
// everything in it. A denied entry of one name counts at any depth, unless it starts with "/".
func ValidEntry(e string) error {
	_, err := parse(e)
	return err
}

func parse(e string) ([]string, error) {
	p := strings.TrimSuffix(strings.TrimPrefix(e, "/"), "/")
	if err := Valid(p); err != nil {
		return nil, fmt.Errorf("%q: %w (a file or folder such as docs/setup.md or docs, with * and ? within a name)", e, err)
	}
	if strings.ContainsAny(p, "[]") || strings.Contains(p, "**") {
		return nil, fmt.Errorf("%q: only * and ? are special, and ** is not known", e)
	}
	return strings.Split(p, "/"), nil
}

// Valid checks a path's form: relative, "/" between its parts, no "." or ".." part, nothing that looks like an option, no
// Git revision syntax and no character that can't be shown.
func Valid(p string) error {
	if p == "" || len(p) > maxPath || !utf8.ValidString(p) || strings.ContainsAny(p, "\\:^~") || strings.Contains(p, "..") || strings.Contains(p, "@{") {
		return ErrInvalid
	}
	for _, r := range p {
		if r != ' ' && (!unicode.IsGraphic(r) || unicode.Is(unicode.Zs, r)) || r == utf8.RuneError {
			return ErrInvalid
		}
	}
	for part := range strings.SplitSeq(p, "/") {
		if part == "" || part == "." || part[0] == '-' {
			return ErrInvalid
		}
	}
	return nil
}

// Check returns nil when the file may be read. A denial wins over everything that allows.
func (p *Policy) Check(file string) error {
	if err := Valid(file); err != nil {
		return err
	}
	parts := strings.Split(file, "/")
	if p.denies(parts) || !p.allows(parts) {
		return ErrUnreadable
	}
	return nil
}

// IsSource reports whether the file is program source by its type.
func IsSource(file string) bool { return sourceTypes[lower(path.Ext(file))] }

func (p *Policy) denies(parts []string) bool {
	folded := make([]string, len(parts))
	for i, part := range parts {
		folded[i] = fold(part)
		for _, d := range denied {
			if match(d, folded[i]) {
				return true
			}
		}
	}
	for _, d := range p.denied {
		last := 0
		if d.anywhere {
			last = len(folded) - 1
		}
		for from := 0; from <= last; from++ {
			if d.covers(folded[from:]) {
				return true
			}
		}
	}
	return false
}

func (p *Policy) allows(parts []string) bool {
	name := lower(parts[len(parts)-1])
	ext := path.Ext(name)
	if stem := strings.TrimSuffix(name, ext); stem == "readme" && (ext == "" || textTypes[ext]) {
		return true
	}
	for _, l := range p.listed {
		if l.covers(parts) {
			return true
		}
	}
	if p.rank >= 2 {
		if markdown[ext] {
			return true
		}
		for _, folder := range parts[:len(parts)-1] {
			if f := lower(folder); (f == "docs" || f == "doc") && textTypes[ext] {
				return true
			}
		}
	}
	return p.rank >= 3 && sourceTypes[ext]
}

// covers reports whether the pattern names the path or a folder it is in.
func (p pattern) covers(parts []string) bool {
	if len(p.parts) > len(parts) {
		return false
	}
	for i, g := range p.parts {
		if !match(g, parts[i]) {
			return false
		}
	}
	return true
}

// match reports whether name is what glob stands for: "*" is any characters, "?" one.
func match(glob, name string) bool {
	g, n := []rune(glob), []rune(name)
	star, back, i := -1, 0, 0
	for j := 0; j < len(n); {
		switch {
		case i < len(g) && g[i] == '*':
			star, back = i, j
			i++
		case i < len(g) && (g[i] == '?' || g[i] == n[j]):
			i++
			j++
		case star >= 0:
			back++
			i, j = star+1, back
		default:
			return false
		}
	}
	for i < len(g) && g[i] == '*' {
		i++
	}
	return i == len(g)
}

// lower lowers ASCII letters only: what allows a path must not grow by letters that merely fold to ASCII.
func lower(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, s)
}

// fold is a name as a denial sees it: every letter that is another letter's case is one letter, and the spaces and dots a
// file system may drop from its end are gone.
func fold(s string) string {
	s = strings.Map(func(r rune) rune {
		low := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			low = min(low, f)
		}
		return unicode.ToLower(low)
	}, s)
	if t := strings.TrimRight(s, " ."); t != "" {
		return t
	}
	return s
}
