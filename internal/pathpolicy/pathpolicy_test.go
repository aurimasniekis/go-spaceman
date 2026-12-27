package pathpolicy

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"
)

func policy(t testing.TB, level string, listed, denied []string) *Policy {
	t.Helper()
	p, err := New(level, listed, denied)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// SM-INQ-011: what each level opens, and that a level opens nothing of the next.
func TestLevels(t *testing.T) {
	summary := []string{"README", "README.md", "Readme.MD", "pkg/readme.txt", "README.rst"}
	docs := []string{"CHANGELOG.md", "a/b/notes.markdown", "docs/setup.txt", "x/doc/y/z.rst", "Docs/a.adoc", "guide.mdx"}
	source := []string{"main.go", "a/b.TS", "web/App.svelte", "x.proto", "run.sh", "docs/example.py", "[id].tsx", "@types/node.ts"}
	never := []string{"config.yaml", "docs/config.yaml", "a.toml", "package.json", "main.tf", "schema.sql", "Makefile", "Dockerfile", "notes.txt", "README.html",
		"README.go.json", "readme2", "logo.png", "docs", "docs/README.pdf", "LICENSE", "x.\U0000212at", "a.\U0000017fh"}
	for i, level := range []string{ProjectSummary, Documentation, TechnicalReadOnly} {
		p := policy(t, level, nil, nil)
		for j, files := range [][]string{summary, docs, source, never} {
			for _, f := range files {
				if err := p.Check(f); (err == nil) != (j <= i) {
					t.Errorf("%s: %s: %v", level, f, err)
				}
			}
		}
	}
	if _, err := New("everything", nil, nil); err == nil {
		t.Error("an unknown level made a policy")
	}
}

// deniedPaths has one path or more for every denied name of ADR-0130.
var deniedPaths = strings.Fields(`.env .env.local prod.env .envrc a.pem a.key a.p8 a.p12 a.pfx a.jks a.keystore a.ppk a.asc a.gpg a.pgp a.age a.kdbx
	a.crt a.cer a.der id_rsa id_rsa.pub id_dsa id_ecdsa_sk id_ed25519.md known_hosts authorized_keys .netrc _netrc .npmrc .yarnrc.yml .pypirc
	.git-credentials .htpasswd .pgpass .my.cnf .dockercfg kubeconfig.md secret.go secrets.md credential.py credentials.ts secrets/a.md .secrets/a.md
	credentials/a.go .ssh/a.md .aws/a.md .gnupg/a.md .kube/a.md .docker/a.md a.tfstate a.tfstate.backup a.tfvars a.tfvars.json a.db a.sqlite a.sqlite3
	a.dump .terraform/a.md group_vars/a.md host_vars/a.md AGENTS.md CLAUDE.md CLAUDE.local.md GEMINI.md copilot-instructions.md .cursorrules
	.windsurfrules .mcp.json .aider.conf.md .claude/a.md .codex/a.md .cursor/a.md .git/a.md`)

// mixed is s with every second letter a capital.
func mixed(s string) string {
	b := []byte(strings.ToLower(s))
	for i := 0; i < len(b); i += 2 {
		b[i] = strings.ToUpper(string(b[i]))[0]
	}
	return string(b)
}

// A denied path stays denied at every level, at any depth, in any letter case and when the operator lists it.
func TestDeniedAlwaysWins(t *testing.T) {
	p := policy(t, TechnicalReadOnly, []string{"*", "docs", "a/b"}, []string{"internal", "/top", "a/private-*"})
	for _, d := range append(deniedPaths, "internal/x.go", "top/x.go", "a/private-notes/x.md", "a/private-x.go") {
		for _, prefix := range []string{"", "docs/", "a/b/"} {
			if prefix != "" && (strings.HasPrefix(d, "top/") || strings.HasPrefix(d, "a/private")) {
				continue // from the top only
			}
			for _, f := range []string{d, strings.ToUpper(d), strings.ToLower(d), mixed(d)} {
				if err := p.Check(prefix + f); !errors.Is(err, ErrUnreadable) {
					t.Errorf("%s: %v", prefix+f, err)
				}
			}
		}
	}
	for _, f := range []string{".\U0000017fsh/a.md", "\U0000017fecrets/a.md", ".\U0000212aube/a.md", "secrets /a.md", "secrets./a.md", "AGENTS.md "} {
		if err := p.Check(f); err == nil {
			t.Errorf("%q is readable", f)
		}
	}
	for _, f := range []string{"docs/top/x.go", "docs/a/private-x.go", "environment.go", "secretsauce.go", "keys.go", "agents.go"} {
		if err := p.Check(f); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
}

func TestListedPaths(t *testing.T) {
	p := policy(t, ProjectSummary, []string{"deploy/values.yaml", "conf", "/NOTES", "charts/*/Chart.yaml", "v?.txt"}, nil)
	for _, f := range []string{"deploy/values.yaml", "conf/a/b.toml", "NOTES", "charts/web/Chart.yaml", "v1.txt"} {
		if err := p.Check(f); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
	// A listed path is exact: from the top, in its letter case, and a "*" stays within one name.
	for _, f := range []string{"deploy/other.yaml", "x/conf/a.toml", "Conf/a.toml", "notes", "charts/a/b/Chart.yaml", "v10.txt", "config/x.toml", "conf/.env"} {
		if err := p.Check(f); err == nil {
			t.Errorf("%s is readable", f)
		}
	}
	for _, e := range []string{"", "/", "..", "a/../b", "-x", "a//b", "a/**", "[ab]", "a:b", "a\x00", ":(glob)x", "HEAD~1"} {
		if ValidEntry(e) == nil {
			t.Errorf("entry %q accepted", e)
		}
		if _, err := New(Documentation, []string{e}, nil); err == nil {
			t.Errorf("a policy that lists %q", e)
		}
		if _, err := New(Documentation, nil, []string{e}); err == nil {
			t.Errorf("a policy that denies %q", e)
		}
	}
}

var invalidPaths = []string{"", ".", "..", "../README.md", "docs/../README.md", "docs/..", "/README.md", "//README.md", "docs//README.md", "docs/", "./README.md",
	"docs/./README.md", "-README.md", "--help/README.md", "docs/-x.md", "HEAD:README.md", ":README.md", ":(glob)**/README.md", "main~1/README.md", "main^/README.md",
	"@{u}/README.md", "a..b/README.md", "docs\\README.md", "docs/a\nREADME.md", "docs/\x00/README.md", "docs/\x7f/README.md", "docs/\xff/README.md",
	"docs/\U0000202e/README.md", "docs/\U0000200b/README.md", "docs/\U00002028/README.md", "docs/\U000000a0/README.md", strings.Repeat("a", maxPath) + "/README.md"}

func TestInvalidPaths(t *testing.T) {
	p := policy(t, TechnicalReadOnly, []string{"docs", "*"}, nil)
	for _, f := range invalidPaths {
		if err := p.Check(f); !errors.Is(err, ErrInvalid) {
			t.Errorf("%q: %v", f, err)
		}
	}
}

// FuzzCheck holds whatever is readable to the rules written another way.
func FuzzCheck(f *testing.F) {
	for _, s := range append(append([]string{"README.md", "docs/a.txt", "a/b.go", "conf/x.yaml"}, invalidPaths...), deniedPaths...) {
		f.Add(s)
	}
	pols := []*Policy{policy(f, ProjectSummary, []string{"conf"}, []string{"internal"}), policy(f, Documentation, []string{"conf"}, []string{"internal"}),
		policy(f, TechnicalReadOnly, []string{"conf"}, []string{"internal"})}
	f.Fuzz(func(t *testing.T, s string) {
		open := false
		for _, p := range pols {
			ok := p.Check(s) == nil
			if open && !ok {
				t.Fatalf("%q: a higher level closes it", s)
			}
			open = ok
		}
		if !open {
			return
		}
		if !utf8.ValidString(s) || strings.HasPrefix(s, "/") || strings.HasSuffix(s, "/") || strings.ContainsAny(s, "\x00\n\r\x1b\\:") {
			t.Fatalf("%q is readable", s)
		}
		for part := range strings.SplitSeq(s, "/") {
			low := strings.ToLower(part)
			if part == "" || part == "." || part == ".." || part[0] == '-' {
				t.Fatalf("%q is readable", s)
			}
			for _, d := range []string{".git", ".env", ".ssh", ".aws", ".claude", "secrets", "credentials", "agents.md", "claude.md", "internal", "known_hosts", ".netrc"} {
				if low == d {
					t.Fatalf("%q is readable", s)
				}
			}
			for _, x := range []string{".pem", ".key", ".tfstate", ".tfvars", ".env", ".p12", ".sqlite"} {
				if strings.HasSuffix(low, x) {
					t.Fatalf("%q is readable", s)
				}
			}
		}
	})
}
