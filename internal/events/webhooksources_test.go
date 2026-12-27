package events

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/events/template"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

func (f *fx) exec(query string, args ...any) {
	f.t.Helper()
	must(f.t, f.s.W().TxNamed(f.ctx, "test", func(tx *store.Tx) error {
		_, err := tx.SQL.ExecContext(f.ctx, query, args...)
		return err
	}))
}

func (f *fx) count(query string, args ...any) (n int) {
	f.t.Helper()
	must(f.t, f.s.ReadDB().QueryRowContext(f.ctx, query, args...).Scan(&n))
	return n
}

func wantCode(t *testing.T, err error, code apperr.Code) {
	t.Helper()
	if err == nil || apperr.CodeOf(err) != code {
		t.Fatalf("want %s, got %v", code, err)
	}
}

func newSigningToken(t *testing.T) string {
	t.Helper()
	b, err := randomBytes(webhookSecretBytes)
	must(t, err)
	return signingTokenPrefix + base64.StdEncoding.EncodeToString(b)
}

func sourceInput(name, spaceID string) WebhookSourceInput {
	return WebhookSourceInput{Name: name, SpaceID: spaceID, GitLabURL: "https://gitlab.example.com", Enabled: true}
}

func (f *fx) source(name, spaceID string) *WebhookSource {
	f.t.Helper()
	s, _, err := f.svc.CreateWebhookSource(f.ctx, admin, sourceInput(name, spaceID))
	must(f.t, err)
	return s
}

func (f *fx) webhookSub(space, name, sourceID string) (*Subscription, error) {
	key := "none"
	if s, err := f.svc.GetWebhookSource(f.ctx, sourceID); err == nil {
		key = s.SourceKey
	}
	def := template.Definition{Subject: "evt.gitlab." + key + ".webhook.>", Title: "GitLab", Body: "{{data | json}}"}
	return f.svc.CreateSubscription(f.ctx, admin, space, SubscriptionInput{Name: name, ConnectionID: sourceID, Custom: &def})
}

// keys returns the keys a request would be verified against.
func (f *fx) keys(sourceID string) []string {
	f.t.Helper()
	var out []string
	ok, err := f.svc.MatchWebhookSecret(f.ctx, sourceID, func(mode string, key []byte) bool {
		if mode == WebhookSigning {
			out = append(out, signingTokenPrefix+base64.StdEncoding.EncodeToString(key))
		} else {
			out = append(out, string(key))
		}
		return false
	})
	must(f.t, err)
	if ok {
		f.t.Fatal("matched without a match")
	}
	return out
}

// dump is every value of every table, as text and as raw bytes.
func (f *fx) dump() string {
	f.t.Helper()
	var out strings.Builder
	var names []string
	f.scan("SELECT name FROM sqlite_master WHERE type = 'table'", func(v any) { names = append(names, fmt.Sprint(v)) })
	for _, n := range names {
		f.scan(fmt.Sprintf("SELECT * FROM %q", n), func(v any) {
			if b, ok := v.([]byte); ok {
				out.Write(b)
			} else {
				fmt.Fprint(&out, v)
			}
			out.WriteByte('\n')
		})
	}
	return out.String()
}

// scan calls value for every column of every row of the query.
func (f *fx) scan(query string, value func(any)) {
	f.t.Helper()
	rows, err := f.s.ReadDB().QueryContext(f.ctx, query)
	must(f.t, err)
	defer func() { must(f.t, rows.Close()) }()
	cols, err := rows.Columns()
	must(f.t, err)
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		must(f.t, rows.Scan(ptrs...))
		for _, v := range vals {
			value(v)
		}
	}
	must(f.t, rows.Err())
}

func TestWebhookSourceLifecycle(t *testing.T) {
	f := newFx(t)
	in := sourceInput("gitlab-main", "")
	in.AllowedProjects = []string{"Team/App", "team/app", "other/"}
	in.AllowedAddresses = []string{"192.0.2.7/24", "2001:db8::1", "::ffff:198.51.100.1", "::ffff:203.0.113.9/120"}
	s, secret, err := f.svc.CreateWebhookSource(f.ctx, admin, in)
	must(t, err)
	if secret == "" || s.AuthMode != WebhookSigning || !s.Enabled || s.SpaceID != "" || s.SourceKey != "gitlab-main" || len(s.HookID) != 22 || s.Version != 1 {
		t.Fatalf("created %+v", s)
	}
	if got := fmt.Sprint(s.AllowedProjects, s.AllowedAddresses); got != "[Team/App other/] [192.0.2.0/24 2001:db8::1 198.51.100.1 203.0.113.0/24]" {
		t.Fatalf("lists %s", got)
	}
	up := WebhookSourceUpdate{Name: "gitlab-renamed", GitLabURL: "https://gitlab.example.com/sub", Enabled: false}
	s2, err := f.svc.UpdateWebhookSource(f.ctx, admin, s.ID, s.Version, up)
	must(t, err)
	if s2.Name != up.Name || s2.Enabled || s2.Version != 2 || s2.SourceKey != "gitlab-main" || s2.HookID != s.HookID || len(s2.AllowedProjects) != 0 {
		t.Fatalf("updated %+v", s2)
	}
	_, err = f.svc.UpdateWebhookSource(f.ctx, admin, s.ID, 1, up)
	wantCode(t, err, apperr.CodePrecondition)
	up.Enabled = true
	s3, err := f.svc.UpdateWebhookSource(f.ctx, admin, s.ID, s2.Version, up)
	must(t, err)
	if !s3.Enabled {
		t.Fatal("not enabled again")
	}
	// The renamed source keeps its key; a new one of the old name gets another.
	other := f.source("gitlab-main", "")
	if !strings.HasPrefix(other.SourceKey, "gitlab-main-") {
		t.Fatalf("source key %q", other.SourceKey)
	}
	long := f.source(strings.Repeat("a", 63), "")
	if len(long.SourceKey) != maxSourceKey {
		t.Fatalf("source key %q", long.SourceKey)
	}
	if k := f.source(strings.Repeat("a", 62), "").SourceKey; len(k) != maxSourceKey || k == long.SourceKey {
		t.Fatalf("source key %q", k)
	}
	_, _, err = f.svc.CreateWebhookSource(f.ctx, admin, sourceInput("pulse-test", ""))
	wantCode(t, err, apperr.CodeAlreadyExists)
	_, _, err = f.svc.CreateWebhookSource(f.ctx, admin, sourceInput("mine", "spc_nope"))
	wantCode(t, err, apperr.CodeNotFound)
	for _, bad := range []WebhookSourceInput{
		{Name: "Bad Name", GitLabURL: "https://gitlab.example.com"},
		{Name: "ok-name", GitLabURL: "ssh://gitlab.example.com"},
		{Name: "ok-name", GitLabURL: "https://user:pw@gitlab.example.com"},
		{Name: "ok-name", GitLabURL: "https://gitlab.example.com?x=1"},
		{Name: "ok-name", GitLabURL: "https://gitlab.example.com", AllowedProjects: []string{"team"}},
		{Name: "ok-name", GitLabURL: "https://gitlab.example.com", AllowedAddresses: []string{"example.com"}},
		{Name: "ok-name", GitLabURL: "https://gitlab.example.com", AllowedAddresses: []string{"::ffff:192.0.2.0/24"}},
		{Name: "ok-name", GitLabURL: "https://gitlab.example.com", AuthMode: "none"},
	} {
		_, _, err := f.svc.CreateWebhookSource(f.ctx, admin, bad)
		wantCode(t, err, apperr.CodeInvalid)
	}
	must(t, f.svc.DeleteWebhookSource(f.ctx, admin, s3.ID, s3.Version))
	_, err = f.svc.GetWebhookSource(f.ctx, s.ID)
	wantCode(t, err, apperr.CodeNotFound)
	for _, action := range []string{"created", "updated", "delete_started", "deleted"} {
		if f.count("SELECT count(*) FROM audit_events WHERE action = ? AND target_id = ?", "webhook_source."+action, s.ID) == 0 {
			t.Fatalf("no audit row for %s", action)
		}
	}
}

func TestWebhookSpaceView(t *testing.T) {
	f := newWebhookFx(t)
	own, install := f.source("own-a", "spc_a"), f.source("shared", "")
	list, err := f.svc.ListSpaceWebhookSources(f.ctx, "spc_a")
	must(t, err)
	if len(list) != 1 || list[0].ID != own.ID || list[0].HookID != "" {
		t.Fatalf("space list %+v", list)
	}
	got, err := f.svc.GetSpaceWebhookSource(f.ctx, "spc_a", own.ID)
	must(t, err)
	if got.HookID != "" {
		t.Fatal("a space read the hook ID")
	}
	for _, c := range [][2]string{{"spc_b", own.ID}, {"spc_a", install.ID}, {"", install.ID}} {
		_, err := f.svc.GetSpaceWebhookSource(f.ctx, c[0], c[1])
		wantCode(t, err, apperr.CodeNotFound)
	}
}

func TestWebhookSecrets(t *testing.T) {
	f := newWebhookFx(t)
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	f.svc.o.Log = log
	f.svc.o.WebhookBaseURL = "https://spaceman.example.com"
	var secrets []string
	var seen []any

	pasted := newSigningToken(t)
	in := sourceInput("pasted", "")
	in.SigningToken = pasted
	s, shown, err := f.svc.CreateWebhookSource(f.ctx, admin, in)
	must(t, err)
	if shown != "" {
		t.Fatal("a given token was returned")
	}
	secrets, seen = append(secrets, pasted), append(seen, s)

	in = sourceInput("generated", "")
	in.AuthMode = WebhookSecretToken
	g, token, err := f.svc.CreateWebhookSource(f.ctx, admin, in)
	must(t, err)
	if len(token) != 43 || f.keys(g.ID)[0] != token {
		t.Fatal("no generated secret token")
	}
	secrets, seen = append(secrets, token), append(seen, g)

	// Refusals carry neither the token nor a part of it.
	for _, bad := range []string{"whsec_", pasted[len(signingTokenPrefix):], pasted[:len(pasted)-4], pasted + "AAAA",
		signingTokenPrefix + base64.StdEncoding.EncodeToString(make([]byte, 31)), signingTokenPrefix + base64.StdEncoding.EncodeToString(make([]byte, 33)),
		signingTokenPrefix + base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{0xff}, 32)) + "=", pasted + "\n"} {
		in = sourceInput("refused", "")
		in.SigningToken = bad
		_, _, err := f.svc.CreateWebhookSource(f.ctx, admin, in)
		wantCode(t, err, apperr.CodeInvalid)
		if len(bad) > 12 && strings.Contains(err.Error(), bad[len(bad)-12:]) {
			t.Fatalf("the error carries the token: %v", err)
		}
	}
	// A secret token cannot be chosen.
	in = sourceInput("refused", "")
	in.AuthMode, in.SigningToken = WebhookSecretToken, pasted
	_, _, err = f.svc.CreateWebhookSource(f.ctx, admin, in)
	wantCode(t, err, apperr.CodeInvalid)

	// Rotation with overlap: both until it ends.
	s, next, err := f.svc.RotateWebhookSecret(f.ctx, admin, s.ID, s.Version, WebhookRotation{})
	must(t, err)
	secrets, seen = append(secrets, next), append(seen, s)
	if got := f.keys(s.ID); len(got) != 2 || got[0] != next || got[1] != pasted {
		t.Fatal("both secrets are not accepted during the overlap")
	}
	if d := time.Until(*s.PreviousSecretUntil); d < 23*time.Hour || d > 24*time.Hour {
		t.Fatalf("default overlap ends in %s", d)
	}
	f.exec("UPDATE webhook_sources SET previous_secret_until = 1 WHERE connection_id = ?", s.ID)
	if got := f.keys(s.ID); len(got) != 1 || got[0] != next {
		t.Fatal("the old secret is accepted after the overlap")
	}
	// A second rotation ends the oldest; dropping ends the previous one.
	third := newSigningToken(t)
	s, shown, err = f.svc.RotateWebhookSecret(f.ctx, admin, s.ID, s.Version, WebhookRotation{SigningToken: third})
	must(t, err)
	if shown != "" || len(f.keys(s.ID)) != 2 {
		t.Fatal("rotation to a given token")
	}
	secrets = append(secrets, third)
	s, err = f.svc.DropPreviousWebhookSecret(f.ctx, admin, s.ID, s.Version)
	must(t, err)
	if got := f.keys(s.ID); len(got) != 1 || got[0] != third || s.PreviousSecretUntil != nil {
		t.Fatal("the previous secret was not dropped")
	}
	_, err = f.svc.DropPreviousWebhookSecret(f.ctx, admin, s.ID, s.Version)
	wantCode(t, err, apperr.CodePrecondition)
	// A leak: no overlap.
	none := time.Duration(0)
	s, leaked, err := f.svc.RotateWebhookSecret(f.ctx, admin, s.ID, s.Version, WebhookRotation{Overlap: &none})
	must(t, err)
	secrets = append(secrets, leaked)
	if got := f.keys(s.ID); len(got) != 1 || got[0] != leaked {
		t.Fatal("the old secret survived a rotation without overlap")
	}
	for _, d := range []time.Duration{-time.Second, MaxWebhookOverlap + time.Second} {
		_, _, err = f.svc.RotateWebhookSecret(f.ctx, admin, s.ID, s.Version, WebhookRotation{Overlap: &d})
		wantCode(t, err, apperr.CodeInvalid)
	}
	_, _, err = f.svc.RotateWebhookSecret(f.ctx, admin, s.ID, s.Version-1, WebhookRotation{})
	wantCode(t, err, apperr.CodePrecondition)

	// A change of mode has no overlap, also during one.
	s, last, err := f.svc.RotateWebhookSecret(f.ctx, admin, s.ID, s.Version, WebhookRotation{})
	must(t, err)
	_, _, err = f.svc.ChangeWebhookAuthMode(f.ctx, admin, s.ID, s.Version, WebhookModeChange{AuthMode: WebhookSigning})
	wantCode(t, err, apperr.CodeInvalid)
	s, plain, err := f.svc.ChangeWebhookAuthMode(f.ctx, admin, s.ID, s.Version, WebhookModeChange{AuthMode: WebhookSecretToken})
	must(t, err)
	secrets, seen = append(secrets, last, plain), append(seen, s)
	if got := f.keys(s.ID); len(got) != 1 || got[0] != plain || s.AuthMode != WebhookSecretToken || s.PreviousSecretUntil != nil {
		t.Fatal("a mode change kept the old secret")
	}
	ok, err := f.svc.MatchWebhookSecret(f.ctx, s.ID, func(_ string, key []byte) bool { return string(key) == plain })
	must(t, err)
	if !ok {
		t.Fatal("the current secret does not match")
	}

	// Without an https public address no source takes, or moves to, secret tokens. One that has them can still rotate.
	for _, base := range []string{"", "http://spaceman.example.com"} {
		f.svc.o.WebhookBaseURL = base
		in = sourceInput("plain-http", "")
		in.AuthMode = WebhookSecretToken
		_, _, err = f.svc.CreateWebhookSource(f.ctx, admin, in)
		wantCode(t, err, apperr.CodePrecondition)
		_, _, err = f.svc.ChangeWebhookAuthMode(f.ctx, admin, s.ID, s.Version, WebhookModeChange{AuthMode: WebhookSecretToken})
		wantCode(t, err, apperr.CodePrecondition)
	}
	s, rotated, err := f.svc.RotateWebhookSecret(f.ctx, admin, s.ID, s.Version, WebhookRotation{})
	must(t, err)
	secrets = append(secrets, rotated)

	list, err := f.svc.ListWebhookSources(f.ctx)
	must(t, err)
	b, err := json.Marshal(append(seen, list))
	must(t, err)
	returned := string(b)
	for _, x := range append(seen, s) {
		returned += fmt.Sprintf("%+v", x)
	}
	db := f.dump()
	if !strings.Contains(db, "webhook_source.secret_rotated") {
		t.Fatal("the dump misses the audit rows")
	}
	for i, secret := range secrets {
		for _, part := range []string{secret, strings.TrimPrefix(secret, signingTokenPrefix)} {
			if part == "" {
				t.Fatalf("secret %d is empty", i)
			}
			for where, text := range map[string]string{"a returned struct": returned, "the database": db, "the log": logs.String()} {
				if strings.Contains(text, part) {
					t.Errorf("secret %d is in %s", i, where)
				}
			}
		}
		if key, ok := signingKey(secret); ok && strings.Contains(db, string(key)) {
			t.Errorf("key %d is in the database", i)
		}
	}
}

func TestWebhookPaths(t *testing.T) {
	for _, c := range []struct {
		path, project string
		want          bool
	}{
		{"team/app", "team/app", true},
		{"Team/App", "team/app", true},
		{"team/app", "TEAM/APP", true},
		{"team/app", "team/app-b", false},
		{"team/app", "team/app/sub", false},
		{"team/", "team/app", true},
		{"team/", "team/sub/deep/app", true},
		{"team/", "team-b/x", false},
		{"team/", "teamx/app", false},
		{"team/sub/", "team/sub", false},
		{"team/sub/", "team/sub/app", true},
		{"team/sub/", "team/subway/app", false},
		{".hidden/", ".hidden/app", true},
		{"team/.profile", "Team/.Profile", true},
		{"team/.profile", "team/profile", false},
		{".a/.b/", ".a/.b/.c", true},
		{"team/", "team/../secret", false},
		{"team/", "team//app", false},
	} {
		p, ok := parseWebhookPath(c.path)
		if !ok {
			t.Fatalf("%q does not parse", c.path)
		}
		s := &WebhookScope{grants: []webhookGrant{{path: p}}}
		if got := s.Covers(c.project, 0); got != c.want {
			t.Errorf("%q covers %q: %v, want %v", c.path, c.project, got, c.want)
		}
	}
	// U+212A, the Kelvin sign, folds to k: paths are ASCII.
	for _, bad := range []string{"", "/", "team", "team//", "/team/app", "team/app//", "team/*", "team/..", "./app", "te am/app", "tea" + string(rune(0x212A)) + "/app"} {
		if _, ok := parseWebhookPath(bad); ok {
			t.Errorf("%q parses", bad)
		}
	}
}

func TestWebhookAccess(t *testing.T) {
	f := newFx(t)
	own := f.source("own-a", "spc_a")
	shared := f.source("shared", "")
	in := sourceInput("listed-b", "spc_b")
	in.AllowedProjects = []string{"team/sub/"}
	listed, _, err := f.svc.CreateWebhookSource(f.ctx, admin, in)
	must(t, err)
	scope := func(source, space string) *WebhookScope {
		s, err := WebhookAccess(f.ctx, f.s.R(), source, space)
		if err != nil {
			wantCode(t, err, apperr.CodeNotFound)
		}
		return s
	}
	for _, c := range [][2]string{{own.ID, "spc_b"}, {own.ID, ""}, {shared.ID, "spc_a"}, {shared.ID, "spc_b"}, {listed.ID, "spc_a"},
		{f.conn.ID, "spc_a"}, {"ecn_nope", "spc_a"}} {
		if scope(c[0], c[1]) != nil {
			t.Fatalf("%v has access", c)
		}
	}
	// A space's own source covers everything it sends, and keeps no reference to another project without a list.
	if s := scope(own.ID, "spc_a"); !s.Covers("any/project", 0) || s.KeepsReference("any/project") {
		t.Fatal("own source")
	}
	if s := scope(listed.ID, "spc_b"); !s.Covers("Team/Sub/x", 0) || s.Covers("team/other", 0) || !s.KeepsReference("team/sub/y") || s.KeepsReference("team/y") {
		t.Fatal("own source with a list")
	}

	for _, bad := range []WebhookGrantInput{{SpaceID: "spc_a", Path: "team"}, {SpaceID: "spc_a", Path: "team/", ProjectID: 7}, {SpaceID: "spc_a", Path: "a/b", ProjectID: -1}} {
		_, err := f.svc.AddWebhookGrant(f.ctx, admin, shared.ID, bad)
		wantCode(t, err, apperr.CodeInvalid)
	}
	_, err = f.svc.AddWebhookGrant(f.ctx, admin, own.ID, WebhookGrantInput{SpaceID: "spc_b", Path: "team/"})
	wantCode(t, err, apperr.CodePrecondition)
	_, err = f.svc.AddWebhookGrant(f.ctx, admin, shared.ID, WebhookGrantInput{SpaceID: "spc_nope", Path: "team/"})
	wantCode(t, err, apperr.CodeNotFound)
	_, err = f.svc.AddWebhookGrant(f.ctx, admin, f.conn.ID, WebhookGrantInput{SpaceID: "spc_a", Path: "team/"})
	wantCode(t, err, apperr.CodeNotFound)

	group, err := f.svc.AddWebhookGrant(f.ctx, admin, shared.ID, WebhookGrantInput{SpaceID: "spc_a", Path: "team/"})
	must(t, err)
	pinned, err := f.svc.AddWebhookGrant(f.ctx, admin, shared.ID, WebhookGrantInput{SpaceID: "spc_a", Path: "solo/app", ProjectID: 42})
	must(t, err)
	_, err = f.svc.AddWebhookGrant(f.ctx, admin, shared.ID, WebhookGrantInput{SpaceID: "spc_a", Path: "TEAM/"})
	wantCode(t, err, apperr.CodeAlreadyExists)
	s := scope(shared.ID, "spc_a")
	if !s.Covers("team/x", 0) || s.Covers("team-b/x", 0) || !s.Covers("solo/app", 42) || s.Covers("solo/app", 43) || s.Covers("solo/app", 0) {
		t.Fatal("granted scope")
	}
	if !s.KeepsReference("team/x") || s.KeepsReference("solo/app") || s.KeepsReference("elsewhere/x") {
		t.Fatal("granted references")
	}
	if scope(shared.ID, "spc_b") != nil {
		t.Fatal("a grant of one space reaches another")
	}
	// The source's own list narrows every grant.
	shared, err = f.svc.UpdateWebhookSource(f.ctx, admin, shared.ID, shared.Version, WebhookSourceUpdate{Name: "shared",
		GitLabURL: shared.GitLabURL, Enabled: true, AllowedProjects: []string{"team/only"}})
	must(t, err)
	if s := scope(shared.ID, "spc_a"); !s.Covers("team/only", 0) || s.Covers("team/x", 0) || s.Covers("solo/app", 42) {
		t.Fatal("the list does not narrow the grant")
	}
	grants, err := f.svc.ListWebhookGrants(f.ctx, shared.ID)
	must(t, err)
	if len(grants) != 2 {
		t.Fatalf("grants %+v", grants)
	}
	wantCode(t, f.svc.RemoveWebhookGrant(f.ctx, admin, own.ID, group.ID), apperr.CodeNotFound)
	must(t, f.svc.RemoveWebhookGrant(f.ctx, admin, shared.ID, group.ID))
	must(t, f.svc.RemoveWebhookGrant(f.ctx, admin, shared.ID, pinned.ID))
	if scope(shared.ID, "spc_a") != nil {
		t.Fatal("access after the grants were revoked")
	}
	if n := f.count("SELECT count(*) FROM audit_events WHERE action IN ('webhook_grant.created', 'webhook_grant.revoked')"); n != 4 {
		t.Fatalf("%d grant audit rows", n)
	}
}

func TestWebhookSubscriptions(t *testing.T) {
	f := newWebhookFx(t)
	own := f.source("own-a", "spc_a")
	shared := f.source("shared", "")
	_, missing := f.webhookSub("spc_b", "x", "ecn_nope")
	wantCode(t, missing, apperr.CodeInvalid)
	// Another space's source, and an installation source without a grant, look like no connection at all.
	for _, c := range [][2]string{{"spc_b", own.ID}, {"spc_a", shared.ID}} {
		_, err := f.webhookSub(c[0], "x", c[1])
		wantCode(t, err, apperr.CodeInvalid)
		if want := strings.ReplaceAll(missing.Error(), "ecn_nope", c[1]); err.Error() != want {
			t.Fatalf("%q differs from %q", err, want)
		}
	}
	_, err := f.svc.AddWebhookGrant(f.ctx, admin, shared.ID, WebhookGrantInput{SpaceID: "spc_a", Path: "team/"})
	must(t, err)
	sub, err := f.webhookSub("spc_a", "granted", shared.ID)
	must(t, err)
	if sub.Delivery != DeliveryDurable || sub.Durable != "" || sub.Consumer != "" || sub.Grant != "" || sub.Pending {
		t.Fatalf("subscription %+v", sub)
	}
	mine, err := f.webhookSub("spc_a", "mine", own.ID)
	must(t, err)
	def := template.Definition{Subject: "evt.gitlab.own-a.webhook.push.*", Title: "t", Body: "b"}
	// The subject names the subscription's own source: waits are covered by subject alone.
	for _, subject := range []string{"evt.gitlab.shared.webhook.>", "evt.gitlab.own-a-b.webhook.>", "evt.gitlab.*.webhook.>",
		"evt.gitlab.own-a.>", "evt.github.example.repo.>", "evt.>"} {
		other := template.Definition{Subject: subject, Title: "t", Body: "b"}
		_, err := f.svc.CreateSubscription(f.ctx, admin, "spc_a", SubscriptionInput{Name: "other", ConnectionID: own.ID, Custom: &other})
		wantCode(t, err, apperr.CodeInvalid)
		_, err = f.svc.UpdateSubscription(f.ctx, admin, "spc_a", mine.ID, mine.Version, SubscriptionUpdate{Enabled: true, Custom: &other})
		wantCode(t, err, apperr.CodeInvalid)
	}
	for _, bad := range []SubscriptionInput{
		{Name: "core", ConnectionID: own.ID, Custom: &def, Delivery: DeliveryCore},
		{Name: "all", ConnectionID: own.ID, Custom: &def, Start: Cursor{Policy: StartAll}},
	} {
		_, err := f.svc.CreateSubscription(f.ctx, admin, "spc_a", bad)
		wantCode(t, err, apperr.CodeInvalid)
	}
	_, err = f.svc.UpdateSubscription(f.ctx, admin, "spc_a", mine.ID, mine.Version, SubscriptionUpdate{Enabled: true, Start: &Cursor{Policy: StartNew}})
	wantCode(t, err, apperr.CodePrecondition)
	_, err = f.svc.Replay(f.ctx, admin, "spc_a", mine.ID, mine.Version, ReplayInput{Policy: StartAll, Reason: "again"})
	wantCode(t, err, apperr.CodePrecondition)
	// A change of subject needs no cursor, there being none.
	moved, err := f.svc.UpdateSubscription(f.ctx, admin, "spc_a", mine.ID, mine.Version, SubscriptionUpdate{Enabled: true, Custom: &def})
	must(t, err)
	if moved.Subject != def.Subject {
		t.Fatalf("subject %s", moved.Subject)
	}
	wantCode(t, f.svc.DeleteWebhookSource(f.ctx, admin, own.ID, own.Version), apperr.CodePrecondition)
	if got, err := f.svc.GetWebhookSource(f.ctx, own.ID); err != nil || !got.Enabled || got.Version != own.Version {
		t.Fatalf("a refused delete changed the source: %+v %v", got, err)
	}
}

// A row of the new kind changes nothing for the Pulse API, and the connection manager opens no client for it.
func TestWebhookSourceUnknownToPulse(t *testing.T) {
	f := newFx(t)
	src := f.source("own-a", "spc_a")
	list, err := f.svc.ListConnections(f.ctx)
	must(t, err)
	if len(list) != 1 || list[0].ID != f.conn.ID {
		t.Fatalf("connections %+v", list)
	}
	_, err = f.svc.GetConnection(f.ctx, src.ID)
	wantCode(t, err, apperr.CodeNotFound)
	_, err = f.svc.UpdateConnection(f.ctx, admin, src.ID, src.Version, ConnectionInput{Name: "taken-over", URL: f.nats.URL, Enabled: true})
	wantCode(t, err, apperr.CodeNotFound)
	wantCode(t, f.svc.DeleteConnection(f.ctx, admin, src.ID), apperr.CodeNotFound)
	got, err := f.svc.GetWebhookSource(f.ctx, src.ID)
	must(t, err)
	if got.Name != src.Name || got.Version != src.Version || got.GitLabURL != src.GitLabURL {
		t.Fatalf("the source changed: %+v", got)
	}
	sub, err := f.webhookSub("spc_a", "mine", src.ID)
	must(t, err)
	// A manager of its own, not running, so its maps can be read.
	m := NewManager(f.svc, nil)
	m.reconcile(f.ctx)
	defer m.stopAll(f.ctx)
	if c := m.conns[src.ID]; c == nil || !c.webhook || c.client != nil || c.err != nil || m.conns[f.conn.ID].client == nil {
		t.Fatalf("connections %+v", m.conns)
	}
	if run := m.subs[sub.ID]; len(m.subs) != 1 || run == nil || run.webhook == nil || run.sub != nil || run.nsub != nil {
		t.Fatalf("subscriptions %+v", m.subs)
	}
	if state, last := f.svc.SourceState(sub.ID); state != "running" || last != "" {
		t.Fatalf("subscription state %q %q", state, last)
	}
}

// stored stores n messages of a source, each waiting for the subscription when one is given.
func (f *fx) stored(sourceID, spaceID, subID string, n int) {
	f.t.Helper()
	f.exec(`WITH RECURSIVE i(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM i WHERE i < ?2)
		INSERT INTO webhook_deliveries (id, connection_id, id_kind, message_id, subject, event, received_at, body_bytes, body)
		SELECT ?1 || '-' || ?3 || '-' || i, ?1, 'webhook_id', ?3 || '-' || i, 's', 'push', i, 2, x'7b7d' FROM i`, sourceID, n, subID)
	if subID == "" {
		return
	}
	f.exec(`INSERT INTO webhook_delivery_targets (delivery_id, subscription_id, connection_id, space_id, queued_at, body_bytes)
		SELECT id, ?2, connection_id, ?3, received_at, body_bytes FROM webhook_deliveries WHERE connection_id = ?1 AND message_id LIKE ?2 || '-%'`,
		sourceID, subID, spaceID)
}

func TestWebhookSourceDeleteInBatches(t *testing.T) {
	f := newWebhookFx(t)
	f.svc.webhookBatch = 10
	src, other := f.source("gone", ""), f.source("stays", "")
	f.stored(src.ID, "", "", 25)
	f.stored(other.ID, "", "", 3)
	_, err := f.svc.AddWebhookGrant(f.ctx, admin, src.ID, WebhookGrantInput{SpaceID: "spc_a", Path: "team/"})
	must(t, err)
	must(t, f.svc.DeleteWebhookSource(f.ctx, admin, src.ID, src.Version))
	if f.count("SELECT count(*) FROM webhook_deliveries") != 3 || f.count("SELECT count(*) FROM webhook_grants") != 0 {
		t.Fatal("rows of the deleted source remain, or others went")
	}
	if n := f.count("SELECT count(*) FROM audit_events WHERE action = 'webhook_source.deleted' AND details_json LIKE '%\"deliveries\":25%'"); n != 1 {
		t.Fatal("the delete is not audited with its deliveries")
	}
}

func TestWebhookSpaceDrain(t *testing.T) {
	f := newWebhookFx(t)
	f.svc.webhookBatch = 10
	own, shared := f.source("own-a", "spc_a"), f.source("shared", "")
	_, err := f.svc.AddWebhookGrant(f.ctx, admin, shared.ID, WebhookGrantInput{SpaceID: "spc_a", Path: "team/"})
	must(t, err)
	mine, err := f.webhookSub("spc_a", "mine", own.ID)
	must(t, err)
	granted, err := f.webhookSub("spc_a", "granted", shared.ID)
	must(t, err)
	f.stored(own.ID, "spc_a", mine.ID, 25)
	f.stored(shared.ID, "spc_a", granted.ID, 25)

	must(t, f.svc.DrainSpaceWebhooks(f.ctx, admin, "spc_a")) // not archived: nothing happens
	must(t, f.svc.DrainSpaceWebhooks(f.ctx, admin, "spc_nope"))
	if f.count("SELECT count(*) FROM webhook_delivery_targets") != 50 || f.count("SELECT count(*) FROM webhook_deliveries") != 50 {
		t.Fatal("drained a live space")
	}
	f.exec("UPDATE spaces SET state = 'archived' WHERE id = 'spc_a'")
	must(t, f.svc.DrainSpaceWebhooks(f.ctx, admin, "spc_a"))
	if f.count("SELECT count(*) FROM webhook_delivery_targets") != 0 || f.count("SELECT count(*) FROM webhook_deliveries WHERE connection_id = ?", own.ID) != 0 {
		t.Fatal("the space's rows remain")
	}
	if f.count("SELECT count(*) FROM webhook_deliveries WHERE connection_id = ?", shared.ID) != 25 {
		t.Fatal("the installation's deliveries went with the space")
	}
	if got, err := f.svc.GetWebhookSource(f.ctx, own.ID); err != nil || got.Enabled {
		t.Fatalf("own source after the drain: %+v %v", got, err)
	}
	diffs, err := f.svc.CheckWebhookTotals(f.ctx)
	must(t, err)
	if len(diffs) != 0 {
		t.Fatalf("totals after the drain: %+v", diffs)
	}
}

// A source that is enabled again, or gets a subscription, while it is being deleted keeps the rest of its events.
func TestWebhookSourceDeleteStops(t *testing.T) {
	for name, meanwhile := range map[string]string{
		"changed":    "UPDATE event_connections SET enabled = 1, version = version + 1 WHERE id = 'SOURCE'",
		"subscribed": "UPDATE event_subscriptions SET connection_id = 'SOURCE' WHERE id = 'SUB'",
	} {
		t.Run(name, func(t *testing.T) {
			f := newWebhookFx(t)
			f.svc.webhookBatch = 10
			src, other := f.source("kept", "spc_a"), f.source("other", "spc_a")
			sub, err := f.webhookSub("spc_a", "mine", other.ID)
			must(t, err)
			f.stored(src.ID, "", "", 25)
			change := strings.NewReplacer("SOURCE", src.ID, "SUB", sub.ID).Replace(meanwhile)
			f.exec("CREATE TRIGGER t_meanwhile AFTER DELETE ON webhook_deliveries BEGIN " + change + "; END")
			wantCode(t, f.svc.DeleteWebhookSource(f.ctx, admin, src.ID, src.Version), apperr.CodePrecondition)
			if n := f.count("SELECT count(*) FROM webhook_deliveries WHERE connection_id = ?", src.ID); n != 15 {
				t.Fatalf("%d deliveries left after one batch of 10", n)
			}
			if f.count("SELECT count(*) FROM audit_events WHERE action = 'webhook_source.deleted'") != 0 {
				t.Fatal("audited as deleted")
			}
		})
	}
}

// A batch is bounded by the size of its bodies as well as by its rows, and takes at least one.
func TestWebhookDeleteBatchBytes(t *testing.T) {
	f := newWebhookFx(t)
	src := f.source("own-a", "spc_a")
	f.stored(src.ID, "", "", 7) // bodies of 2 bytes
	for _, c := range []struct{ rows, bytes, want int64 }{{10, 5, 2}, {10, 1, 1}, {1, 100, 1}, {10, 100, 3}, {10, 100, 0}} {
		f.svc.webhookBatchBytes = c.bytes
		var n int64
		must(t, f.s.W().TxNamed(f.ctx, "test", func(tx *store.Tx) (err error) {
			n, err = f.svc.deleteDeliveriesBatch(f.ctx, tx, src.ID, c.rows)
			return err
		}))
		if n != c.want {
			t.Fatalf("a batch of %d rows and %d bytes deleted %d, want %d", c.rows, c.bytes, n, c.want)
		}
	}
	// A whole delete runs past batches that the size cut short.
	whole := f.source("own-b", "spc_a")
	f.stored(whole.ID, "", "", 7)
	f.svc.webhookBatchBytes = 5
	must(t, f.svc.DeleteWebhookSource(f.ctx, admin, whole.ID, whole.Version))
	if f.count("SELECT count(*) FROM webhook_deliveries WHERE connection_id = ?", whole.ID) != 0 {
		t.Fatal("deliveries remain")
	}
}

// A drain that stops half way has audited what it disabled, once, also when the space is restored and purged again.
func TestWebhookSpaceDrainInterrupted(t *testing.T) {
	f := newWebhookFx(t)
	f.svc.webhookBatch = 10
	own, off := f.source("own-a", "spc_a"), f.source("own-off", "spc_a")
	_, err := f.svc.UpdateWebhookSource(f.ctx, admin, off.ID, off.Version, WebhookSourceUpdate{Name: off.Name, GitLabURL: off.GitLabURL})
	must(t, err)
	f.stored(own.ID, "", "", 25)
	audited := func() int {
		return f.count("SELECT count(*) FROM audit_events WHERE action = 'webhook_source.disabled'")
	}
	f.exec("UPDATE spaces SET state = 'archived' WHERE id = 'spc_a'")
	f.exec("CREATE TRIGGER t_stop BEFORE DELETE ON webhook_deliveries WHEN (SELECT count(*) FROM webhook_deliveries) <= 15 " +
		"BEGIN SELECT RAISE(ABORT, 'interrupted'); END")
	if err := f.svc.DrainSpaceWebhooks(f.ctx, admin, "spc_a"); err == nil || !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("drain: %v", err)
	}
	f.exec("UPDATE spaces SET state = 'active' WHERE id = 'spc_a'")
	got, err := f.svc.GetWebhookSource(f.ctx, own.ID)
	must(t, err)
	if got.Enabled || got.Version != own.Version+1 || f.count("SELECT count(*) FROM webhook_deliveries") != 15 {
		t.Fatalf("after the interruption: %+v", got)
	}
	if audited() != 1 || f.count("SELECT count(*) FROM audit_events WHERE action = 'webhook_source.disabled' AND target_id = ?", own.ID) != 1 {
		t.Fatalf("%d audit rows", audited())
	}
	f.exec("DROP TRIGGER t_stop")
	f.exec("UPDATE spaces SET state = 'archived' WHERE id = 'spc_a'")
	must(t, f.svc.DrainSpaceWebhooks(f.ctx, admin, "spc_a"))
	if audited() != 1 || f.count("SELECT count(*) FROM webhook_deliveries") != 0 {
		t.Fatalf("after the rerun: %d audit rows", audited())
	}
}

// A generated secret is shown once, so nothing that can fail may come between the commit and its return.
func TestWebhookSecretWithoutReadsAfterCommit(t *testing.T) {
	f := newWebhookFx(t)
	f.svc.o.WebhookBaseURL = "https://spaceman.example.com"
	must(t, f.s.ReadDB().Close())
	s, first, err := f.svc.CreateWebhookSource(f.ctx, admin, sourceInput("own-a", "spc_a"))
	must(t, err)
	s2, second, err := f.svc.RotateWebhookSecret(f.ctx, admin, s.ID, s.Version, WebhookRotation{})
	must(t, err)
	s3, third, err := f.svc.ChangeWebhookAuthMode(f.ctx, admin, s.ID, s2.Version, WebhookModeChange{AuthMode: WebhookSecretToken})
	must(t, err)
	if first == "" || second == "" || third == "" || s2.Version != 2 || s2.PreviousSecretUntil == nil || s3.Version != 3 || s3.AuthMode != WebhookSecretToken {
		t.Fatalf("returned %+v %+v %+v", s, s2, s3)
	}
}

func TestCheckWebhookTotals(t *testing.T) {
	f := newWebhookFx(t)
	src := f.source("own-a", "spc_a")
	sub, err := f.webhookSub("spc_a", "mine", src.ID)
	must(t, err)
	f.stored(src.ID, "spc_a", sub.ID, 5)
	check := func() []WebhookTotalDifference {
		d, err := f.svc.CheckWebhookTotals(f.ctx)
		must(t, err)
		return d
	}
	if d := check(); len(d) != 0 {
		t.Fatalf("differences: %+v", d)
	}
	f.exec("UPDATE webhook_backlogs SET events = 9")
	f.exec("UPDATE webhook_sources SET stored_bytes = 1")
	want := []WebhookTotalDifference{
		{Total: WebhookTotalBacklog, ID: sub.ID, StoredEvents: 9, TrueEvents: 5, StoredBytes: 10, TrueBytes: 10},
		{Total: WebhookTotalStoredBytes, ID: src.ID, StoredBytes: 1, TrueBytes: 10},
	}
	if d := check(); fmt.Sprint(d) != fmt.Sprint(want) {
		t.Fatalf("differences: %+v", d)
	}
	// A total whose row is gone.
	f.exec("DELETE FROM webhook_backlogs")
	if d := check(); len(d) != 2 || d[0].StoredEvents != 0 || d[0].TrueEvents != 5 {
		t.Fatalf("differences: %+v", d)
	}
}
