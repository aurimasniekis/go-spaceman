package secrets

import (
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"strings"
	"testing"
	"time"
)

// keyStart is put together so that no scanner of this repository takes it for a key.
const keyStart = "-----BEGIN " + "PRIVATE KEY-----\n"

// source makes the secrets of one test. Its seed is fixed: a test sees the same ones in every run, so it can't fail on one
// that the rules happen to miss. How many they miss is TestMaskRandomStrings's matter.
type source struct{ r *rand.Rand }

func seeded() source { return source{rand.New(rand.NewPCG(1, 2))} }

func (s source) letters(n int) string {
	const abc = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, n)
	for i := range b {
		b[i] = abc[s.r.IntN(len(abc))]
	}
	return string(b)
}

func (s source) hexes(n int) string {
	b := make([]byte, n/2)
	for i := range b {
		b[i] = byte(s.r.IntN(256))
	}
	return hex.EncodeToString(b)
}

func key(t *testing.T) string {
	t.Helper()
	k := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	// Longer than a real one, so that it has several lines.
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: append(der, der...)}))
}

func mask(t *testing.T, s string, o Options) string {
	t.Helper()
	out, err := Mask(context.Background(), s, o)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(out, "\n") != strings.Count(s, "\n") {
		t.Fatalf("%q has another number of lines than %q", out, s)
	}
	return out
}

// SM-INQ-014: secrets, all made here, are gone after masking, in text and in code.
func TestMask(t *testing.T) {
	word := "correcthorse" // a password without a digit or a capital
	g := seeded()
	r := g.letters(40)
	// One that was missed now and then: its capitals stand together.
	unlucky := "BGCFWljkcA81IWP3BMCA" + "XTqrpGKHaDCtxuJwVCpj"
	for name, c := range map[string]struct{ text, secret string }{
		"aws key":                 {"id AKIA" + strings.ToUpper(g.letters(16)) + " x", "AKIA"},
		"github":                  {"use gh" + "p_" + r, r},
		"github fine-grained":     {"github_" + "pat_" + r, r},
		"gitlab":                  {"gl" + "pat-" + r, r},
		"slack":                   {"xox" + "b-1234567890-" + r, r},
		"slack hook":              {"https://hooks.slack" + ".com/services/T0/B0/" + r, r},
		"stripe":                  {"sk_" + "live_" + r, r},
		"api key":                 {"sk-" + "ant-api03-" + r, r},
		"own token":               {"spaceman_" + "at_" + r, r},
		"telegram":                {"12345678:" + g.letters(35), "12345678:"},
		"jwt":                     {"eyJ" + r + ".eyJ" + r + "." + r, r},
		"url login":               {"postgres://app:" + word + "@db.example.com/x", word},
		"url token":               {"https://" + strings.ToLower(g.letters(20)) + "@example.com/x", "@example.com/x\x00"},
		"password with an at":     {"amqp://u:" + word + "/x@host", word},
		"bearer":                  {"Authorization: Bearer " + word + "abc", word},
		"env":                     {"DB_PASSWORD=" + word, word},
		"env in a script":         {"export API_TOKEN=" + word + "\n", word},
		"quoted":                  {"password = \"" + word + "\"", word},
		"single quotes":           {"'client_secret': '" + word + "',", word},
		"json":                    {"{\"apiKey\": \"" + word + "\"}", word},
		"go":                      {"dbPassword := \"" + word + "\"", word},
		"go typed":                {"var signingKey string = \"" + word + "\"", word},
		"go raw":                  {"secret := `" + word + "\nsecond " + word + "`", word},
		"typescript":              {"const token: string = '" + word + "';", word},
		"c":                       {"const char *password = \"" + word + "\";", word},
		"index":                   {"os.environ[\"SECRET\"] = \"" + word + "\"", word},
		"ruby":                    {":password => '" + word + "'", word},
		"call":                    {"client.setPassword(\"" + word + "\")", word},
		"compared":                {"if token == \"" + word + "\" {", word},
		"next line":               {"password =\n    \"" + word + "\"", word},
		"escaped quote":           {"password = \"a\\\"" + word + "\"", word},
		"python triple":           {"SECRET = \"\"\"\n" + word + "\n\"\"\"", word},
		"xml":                     {"<dbPassword>" + word + "</dbPassword>", word},
		"xml attributes":          {"<app:api-key id=\"1\">" + word + "</app:api-key>", word},
		"flag with a dash":        {"tool --db-password '" + word + "' run", word},
		"xml over lines":          {"<secret>\n  " + word + "\n</secret>", word},
		"key names":               {"access-key: " + word + "9\nAUTH_KEY=" + word + "\nmasterKey = '" + word + "'", word},
		"dsn":                     {"DSN=" + word, word},
		"name in a bare value":    {"PASS=password=\"" + word + "\"", word},
		"name in a bare, two":     {"MYSQL_PASS=password='two " + word + "'", word},
		"bare value and colon":    {"pass=token:\"" + word + "\"", word},
		"name and space after":    {"PASS=TOKEN: " + word + "9", word},
		"token on a pass element": {"<pass token=\"" + word + "\">x</pass>", word},
		"quoted after a flag":     {"--pass token=\"two " + word + "\"", word},
		"block after a flag":      {"secret=token[=token:|\n  " + word + "\n", word},
		"sshpass":                 {"SSHPASS=" + word, word},
		"pgpass":                  {"PGPASS=" + word, word},
		"dbpass":                  {"export DBPASS=" + word, word},
		"pass with a digit":       {"DB_PASS2=" + word, word},
		"pwd":                     {"Server=x;Pwd=" + word + "1;MYSQL_PWD=" + word, word},
		"flag":                    {"tool --password " + word + " run", word},
		"connection string":       {"connectionString: \"Server=x;Password=" + word + "\"", word},
		"azure":                   {"AccountKey=" + base64.StdEncoding.EncodeToString([]byte(r)), base64.StdEncoding.EncodeToString([]byte(r))},
		"hex":                     {"value " + g.hexes(64) + " end", "\x00"},
		"random":                  {"value " + r + " end", r},
		"random with few changes": {"value " + unlucky + " end", unlucky},
		"random in a path":        {"https://example.com/a/bbbbbbbbbbbbbbbbbbbbbbbbbb/" + r, r},
		"base32":                  {"seed k3j4h5k3jh45k6jh3k45h2m7", "k3j4h5"},
		"number in assignment":    {"password: 1234", "1234"},
		"DB_PASS":                 {"DB_PASS=" + word, word},
		"pass":                    {"pass = \"" + word + "\"", word},
		"name and value":          {"os.Setenv(\"DB_PASSWORD\", \"" + word + "\")", word},
		"a pair":                  {"(\"password\", \"" + word + "\")", word},
		"a pair over lines":       {"set(\n  'SMTP_PASS',\n  '" + word + "')", word},
		"a header pair":           {"h.Set(\"X-Auth-Token\", `" + word + "`)", word},
		// Names inside a bare value that code takes for no value are still looked at.
		"name in a refused run": {"token: x.PASSWORD=" + word + "(", word},
		"name after a variable": {"token=$HOME.PASSWORD=" + word, word},
		// A value too long to be judged as a variable is masked, and so is what a name at its end is given.
		"name in a long run": {"token = " + strings.Repeat("a.", 150) + "password = \"" + word + "\"", word},
	} {
		for _, o := range []Options{{}, {Code: true}} {
			out := mask(t, "before\n"+c.text+"\nafter\n", o)
			if strings.Contains(out, c.secret) || !strings.Contains(out, Masked) {
				t.Errorf("%s (%+v): %q", name, o, out)
			}
			if !strings.HasPrefix(out, "before\n") || !strings.HasSuffix(out, "\nafter\n") {
				t.Errorf("%s (%+v): more than its own lines: %q", name, o, out)
			}
		}
	}
	// In a document a plain word after the name is the password; so are the lines of a YAML block.
	for _, s := range []string{"pass: " + word, "db-pass: " + word, "The password: " + word, "password: " + word, "password: |\n  " + word + "\n  two " + word + "\nnext: a"} {
		if out := mask(t, s, Options{}); strings.Contains(out, word) {
			t.Errorf("%q", out)
		}
	}
	if out := mask(t, "password: |\n  "+word+"\nnext: a", Options{}); !strings.HasSuffix(out, "\nnext: a") {
		t.Errorf("%q", out)
	}
}

// Every line of a private key goes, also without its end, inside a string and with Windows line ends.
func TestMaskPrivateKeys(t *testing.T) {
	k := key(t)
	lines := strings.Split(strings.TrimSpace(k), "\n")
	noEnd := strings.Join(lines[:len(lines)-1], "\n")
	for name, s := range map[string]string{
		"plain":       k,
		"windows":     strings.ReplaceAll(k, "\n", "\r\n"),
		"no end":      noEnd + "\n",
		"no end, eof": noEnd,
		"indented":    "  " + strings.Join(lines, "\n  ") + "\n",
		"in a string": "k := \"" + strings.Join(lines, "\\n") + "\"\n",
		"joined":      "k := \"" + strings.Join(lines[:len(lines)-1], "\\n\" +\n\t\"") + "\"\n",
		"comment":     "// " + strings.Join(lines[:len(lines)-1], "\n// ") + "\n",
	} {
		out := mask(t, "one\n"+s+"\nlast line of text\n", Options{Code: true})
		for _, l := range lines[1 : len(lines)-1] {
			if strings.Contains(out, l) {
				t.Errorf("%s: %q is left in %q", name, l, out)
			}
		}
		if !strings.HasPrefix(out, "one\n") || !strings.HasSuffix(out, "\nlast line of text\n") {
			t.Errorf("%s: %q", name, out)
		}
	}
}

// SM-INQ-014: a random value that no other clue gives away is found by its mix of characters alone, and so not every
// time. These are the shares that may be missed; random's comment has what was measured.
func TestMaskRandomStrings(t *testing.T) {
	g := seeded()
	const of = 20000
	for _, c := range []struct{ length, missed int }{{20, 700}, {24, 300}, {32, 70}, {40, 14}} {
		missed := 0
		for range of {
			if !random(g.letters(c.length)) {
				missed++
			}
		}
		if missed > c.missed {
			t.Errorf("%d characters: %d of %d missed, more than %d", c.length, missed, of, c.missed)
		}
	}
}

// What is no secret stays, so that code and documentation can be read.
func TestMaskLeavesTheRest(t *testing.T) {
	for _, s := range []string{
		"token := r.Header.Get(name)", "password := cfg.Password", "if password == nil {", "secret = getSecret(ctx)", "var token string", "func (s *Service) Token() string {",
		"Password string", "type Credentials struct {", "const token = props.token;", "password: string;", "tokens, err := parse(in)", "password = \"\"",
		"func TestInquiryRunOutputIsForReviewersOnTheWeb(t *testing.T) {", "github.com/example/project/internal/agent/worktree_remove_test.go",
		"see docs/plans/2026-11-15-account-switching.md", "https://example.com/docs/getting-started/installation", "The token is sent in a header.",
		"a_very_long_snake_case_identifier_2_with_numbers", "550e8400-e29b-41d4-a716-446655440000", "ssh://git@example.com/a/b.git", "==============================",
		"password = os.environ[name]", "secret: process.env.SECRET", "token = $1",
		"bypass = \"the cache\"", "compass: \"north\"", "passed := \"all of them\"", "if passed == \"yes\" {", "pass_count = \"three\"", "for pass := range 3 {",
		"func run(pass *analysis.Pass) error {", "sbpgpass = \"all\"", "pass2word = \"all\"", "bypass2 = \"all\"", "t.Setenv(\"BYPASS\", \"on\")", "f(\"compass\", \"north\")", "check(\"passed\", \"yes\")",
		"TestDeliverAtMigrationFrom0040", "TestHarnessVersionPinNeedsMinor11", "BenchmarkTrivialBase58Encoding", "CountHumanActionsByRunSinceParams",
		"SpacesSpaceIdInboxItemIdDiagramRoute", "thisNameMustBeVeryLongToCauseOverflowOfCounterIncrement",
		"slog.String(\"token\", name)", "os.Getenv(\"API_TOKEN\")", "[]string{\"password\", \"token\"}", "assert.Equal(t, \"password\", field)",
	} {
		if out := mask(t, s, Options{Code: true}); out != s {
			t.Errorf("%q became %q", s, out)
		}
	}
}

// Every key is masked, also one that starts inside a key without an end, or after it.
func TestMaskKeyInsideKeyBlock(t *testing.T) {
	g := seeded()
	a, b, c := g.letters(12), g.letters(12), g.letters(12)
	for _, s := range []string{
		keyStart + a + "\n" + keyStart + b + "\nsome text.\n" + keyStart + c,
		"x: " + keyStart + "y: " + keyStart + a + "\n" + b + "\nsome text.\nz: " + keyStart + c,
		keyStart + a + "\n---- BEGIN SSH2 ENCRYPTED " + "PRIVATE KEY ----\n" + b + "\n---- END SSH2 ENCRYPTED " + "PRIVATE KEY ----\nsome text.\n" + keyStart + c,
	} {
		out := mask(t, s, Options{})
		if strings.Contains(out, a) || strings.Contains(out, b) || strings.Contains(out, c) || !strings.Contains(out, "\nsome text.\n") {
			t.Errorf("%q became %q", s, out)
		}
	}
}

// The work grows with the text's size, not faster. The times of two sizes are compared, never a time with a fixed bound, so
// that the machine's speed doesn't matter: sixteen times the text takes about sixteen times as long, and 256 times if every
// match reads on to the end. The limit of 64 is four times off either way.
//
// Both sizes are large on purpose: regexp matches a short input with a faster engine than a long one, which costs up to four
// times more for each byte from some KiB on. From a smaller size, linear work looked 90 times as slow for 16 times the text.
func TestMaskOfRepeatedText(t *testing.T) {
	const small, large, limit = 32 << 10, 512 << 10, 64
	ssh2 := "---- BEGIN SSH2 ENCRYPTED " + "PRIVATE KEY ----"
	texts := []string{"token", "token: |\n  ", "key_", "api_key=\"", "password = `", keyStart, "a1B2", "12345678:", "://a:b", "<token>", "--token ", "token:\n\n", "token = x\n",
		"<token>x", "token: a b\n", "PuTTY-User-Key-File-2: x\n", "x: ---- BEGIN " + "PRIVATE KEY ----\n", "password=x", "password=$x", "token=a.b::", "(\"token\", ",
		strings.TrimSpace(keyStart) + " " + ssh2 + " " + strings.Replace(ssh2, "BEGIN", "END", 1) + "\n"}
	for _, s := range texts {
		for _, tail := range []string{"", "("} {
			took := func(ctx context.Context, size int) time.Duration {
				text := strings.Repeat(s, size/len(s)) + tail
				start := time.Now()
				if _, err := Mask(ctx, text, Options{Code: true}); err != nil && !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("%q: %v", s, err)
				}
				return time.Since(start)
			}
			bg := context.Background()
			// Another process can only make a run slower, so the quickest one counts: of three, also before it fails. The floor
			// is for a clock that doesn't measure short times well.
			a := max(min(took(bg, small), took(bg, small), took(bg, small)), time.Millisecond)
			// A large run ends at the limit, so that work that grows too fast fails soon and doesn't run into go test's own limit.
			b := time.Duration(math.MaxInt64)
			for range 3 {
				ctx, cancel := context.WithTimeout(bg, limit*a)
				b = min(b, took(ctx, large))
				cancel()
				if b < limit*a {
					break
				}
			}
			if b >= limit*a {
				t.Fatalf("%q%q: %s for %d bytes, %s or more for %d", s, tail, a, small, limit*a, large)
			}
		}
	}
}

// endingContext ends after it was asked a number of times.
type endingContext struct {
	context.Context
	left int
}

func (c *endingContext) Err() error {
	if c.left--; c.left < 0 {
		return context.DeadlineExceeded
	}
	return nil
}

// Masking stops when its context ends, wherever it is then, and gives no text.
func TestMaskStopsWithItsContext(t *testing.T) {
	text := keyStart + "abc\nPuTTY-User-Key-File-2: x\n" + strings.Repeat("password = \"x\" a@b 12345678: eyJ a1B2c3D4e5F6g7H8i9J0k1 https://x bearer\n", 20)
	n := 0
	for ; ; n++ {
		out, err := Mask(&endingContext{context.Background(), n}, text, Options{})
		if err == nil {
			break
		}
		if out != "" || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("ended after %d: %q, %v", n, out, err)
		}
	}
	// Asked in every loop, not only at the start.
	if n < 80 {
		t.Errorf("the context was asked %d times", n)
	}
}

func TestMaskFailsOnBinary(t *testing.T) {
	if out, err := Mask(context.Background(), "a\xff", Options{}); err == nil || out != "" {
		t.Errorf("%q, %v", out, err)
	}
}

// FuzzMask: any text keeps its lines, and a second masking finds no known format any more.
func FuzzMask(f *testing.F) {
	f.Add("password = \"x\"\n", true)
	f.Add(keyStart+"abc\n", false)
	f.Add("secret: |\n a\n\n b\nc", false)
	f.Add("a://b:c@d\r\n", true)
	f.Fuzz(func(t *testing.T, s string, code bool) {
		out, err := Mask(context.Background(), s, Options{Code: code})
		if err != nil {
			return
		}
		if strings.Count(out, "\n") != strings.Count(s, "\n") {
			t.Fatalf("%q became %q", s, out)
		}
		for _, k := range tokens {
			if k.re.MatchString(out) {
				t.Fatalf("%q became %q", s, out)
			}
		}
		if rePEM.MatchString(out) || reSSH2.MatchString(out) {
			t.Fatalf("%q became %q", s, out)
		}
	})
}

func BenchmarkMask(b *testing.B) {
	line := "func (s *Service) handle(ctx context.Context, token string) error { return s.next(ctx, token, %d) } // see docs/setup.md\n"
	var sb strings.Builder
	for i := range 4000 {
		fmt.Fprintf(&sb, line, i)
	}
	text := sb.String()
	b.SetBytes(int64(len(text)))
	for b.Loop() {
		if _, err := Mask(context.Background(), text, Options{Code: true}); err != nil {
			b.Fatal(err)
		}
	}
}
