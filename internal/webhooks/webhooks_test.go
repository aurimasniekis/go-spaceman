package webhooks

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/attachments"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/changefeed"
	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/events"
	"github.com/aurimasniekis/go-spaceman/internal/events/template"
	"github.com/aurimasniekis/go-spaceman/internal/httpguard"
	"github.com/aurimasniekis/go-spaceman/internal/inbox"
	"github.com/aurimasniekis/go-spaceman/internal/keyring/keyringtest"
	"github.com/aurimasniekis/go-spaceman/internal/obs/metrics"
	"github.com/aurimasniekis/go-spaceman/internal/obs/metrics/metricstest"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/storetest"
	"github.com/aurimasniekis/go-spaceman/internal/webhooks/gitlab"
)

var admin = audit.Actor{Type: audit.ActorUser, ID: "usr_admin"}

type env struct {
	t   *testing.T
	ctx context.Context
	clk *clock.Fake
	s   *store.Store
	svc *events.Service
	h   *Handler
	srv *httptest.Server
	m   *metrics.Metrics
	log *syncBuffer
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// newEnv serves the endpoint as central does, behind the read guard, on a real store with the space spc_a.
func newEnv(t *testing.T, opts ...storetest.Option) *env {
	t.Helper()
	e := &env{t: t, ctx: context.Background(), clk: clock.NewFake(time.Now()), m: metrics.New(), log: &syncBuffer{}}
	e.s = storetest.Open(t, append([]storetest.Option{storetest.WithClock(e.clk)}, opts...)...)
	kr := keyringtest.Load(t, e.s)
	aw, ch := audit.NewWriter(kr), changefeed.New(nil)
	att := attachments.New(e.s, attachments.NewLocal(t.TempDir()), aw, attachments.Options{})
	log := slog.New(slog.NewTextHandler(e.log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	e.svc = events.New(e.s, kr, aw, ch, inbox.New(e.s, aw, ch, att), att, events.Options{Clock: e.clk, WebhookBaseURL: "https://spaceman.example.com", Log: log})
	e.exec(`INSERT INTO nodes (id, name, state, created_at, created_by, updated_at) VALUES ('nod_1', 'n1', 'active', 0, 't', 0)`)
	e.exec(`INSERT INTO spaces (id, slug, name, node_id, state, workdir, created_at, created_by, updated_at) VALUES ('spc_a', 'aaa', 'A', 'nod_1', 'active', 'a', 0, 't', 0)`)
	e.h = New(e.svc, Options{TrustedProxies: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}, Clock: e.clk, Metrics: e.m, Log: log})
	e.srv = httptest.NewServer(httpguard.ReadProgress(e.h, time.Minute))
	t.Cleanup(e.srv.Close)
	return e
}

func (e *env) exec(query string, args ...any) {
	e.t.Helper()
	must(e.t, e.s.W().TxNamed(e.ctx, "test", func(tx *store.Tx) error {
		_, err := tx.SQL.ExecContext(e.ctx, query, args...)
		return err
	}))
}

func (e *env) query(query string, args ...any) (out string) {
	e.t.Helper()
	must(e.t, e.s.ReadDB().QueryRowContext(e.ctx, query, args...).Scan(&out))
	return out
}

func (e *env) deliveries() string { return e.query("SELECT count(*) FROM webhook_deliveries") }

// source creates a source of spc_a with one subscription, and returns it with its secret.
func (e *env) source(name, mode string, addresses ...string) (*events.WebhookSource, string) {
	e.t.Helper()
	src, secret, err := e.svc.CreateWebhookSource(e.ctx, admin, events.WebhookSourceInput{Name: name, SpaceID: "spc_a",
		GitLabURL: "https://gitlab.example.com", AuthMode: mode, Enabled: true, AllowedAddresses: addresses})
	must(e.t, err)
	def := template.Definition{Subject: "evt.gitlab." + src.SourceKey + ".webhook.>", Title: "GitLab", Body: "{{data | json}}"}
	_, err = e.svc.CreateSubscription(e.ctx, admin, "spc_a", events.SubscriptionInput{Name: name, ConnectionID: src.ID, Custom: &def})
	must(e.t, err)
	return src, secret
}

func body(kind string) []byte {
	b, _ := json.Marshal(map[string]any{"object_kind": kind, "project": map[string]any{"id": 1, "path_with_namespace": "team/app"},
		"object_attributes": map[string]any{"iid": 7, "action": "open", "state": "opened", "title": "body-text-7731"}})
	return b
}

// request is one request before it is sent; tests change its parts.
type request struct {
	method, path string
	from         string
	header       http.Header
	body         []byte
	reader       io.Reader // instead of body: sent chunked
}

// sign computes a signature as GitLab documents it.
func sign(secret, id, timestamp string, body []byte) string {
	key, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, "whsec_"))
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id + "." + timestamp + "."))
	mac.Write(body)
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func (e *env) request(src *events.WebhookSource, b []byte) *request {
	return &request{method: http.MethodPost, path: Path + src.HookID, body: b, from: "198.51.100.7",
		header: http.Header{"Content-Type": {"application/json"}, headerEvent: {"Merge Request Hook"}}}
}

// signed is a request as GitLab sends it to a source with a signing token.
func (e *env) signed(src *events.WebhookSource, secret, id string, b []byte) *request {
	r := e.request(src, b)
	ts := strconv.FormatInt(e.clk.Now().Unix(), 10)
	r.header.Set(headerID, id)
	r.header.Set(headerTimestamp, ts)
	r.header.Set(headerSignature, sign(secret, id, ts, b))
	return r
}

func (e *env) withToken(src *events.WebhookSource, token, id string, b []byte) *request {
	r := e.request(src, b)
	r.header.Set(headerToken, token)
	if id != "" {
		r.header.Set(headerID, id)
	}
	return r
}

// send returns the status, and checks that the answer has no body and says nothing but the status.
func (e *env) send(r *request) int {
	e.t.Helper()
	code, err := e.try(r)
	must(e.t, err)
	return code
}

func (e *env) try(r *request) (int, error) {
	rd := r.reader
	if rd == nil {
		rd = bytes.NewReader(r.body)
	}
	req, err := http.NewRequestWithContext(e.ctx, r.method, e.srv.URL, rd)
	if err != nil {
		return 0, err
	}
	req.URL.Path = r.path
	req.Header = r.header.Clone()
	req.Header.Set("X-Forwarded-For", r.from)
	resp, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true, ExpectContinueTimeout: time.Minute}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, err
	}
	if len(b) != 0 {
		return 0, fmt.Errorf("answer with a body: %q", b)
	}
	for k := range resp.Header {
		if k != "Date" && k != "Content-Length" && k != "Connection" {
			return 0, fmt.Errorf("answer with header %s", k)
		}
	}
	return resp.StatusCode, nil
}

func (e *env) want(what string, r *request, code int) {
	e.t.Helper()
	if got := e.send(r); got != code {
		e.t.Fatalf("%s: %d, want %d", what, got, code)
	}
}

// wantResult checks the reason counted last for the source.
func (e *env) wantResult(src *events.WebhookSource, r metrics.WebhookResult, n int64) {
	e.t.Helper()
	if got := e.h.Results(src.ID)[r].Count; got != n {
		e.t.Fatalf("%d requests counted as %s, want %d (%v)", got, r, n, e.h.Results(src.ID))
	}
}

func TestSigningMode(t *testing.T) {
	e := newEnv(t)
	src, secret := e.source("main", events.WebhookSigning)
	otherSecret := "whsec_" + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	b := body("merge_request")
	at := func(r *request, id string, d time.Duration) {
		ts := strconv.FormatInt(e.clk.Now().Add(d).Unix(), 10)
		r.header.Set(headerTimestamp, ts)
		r.header.Set(headerSignature, sign(secret, id, ts, b))
	}
	for i, c := range []struct {
		name   string
		change func(r *request, id string)
		code   int
		result metrics.WebhookResult
	}{
		{"as documented", func(*request, string) {}, 200, metrics.WebhookStored},
		{"5 minutes old", func(r *request, id string) { at(r, id, -4*time.Minute-59*time.Second) }, 200, metrics.WebhookStored},
		{"several signatures", func(r *request, _ string) {
			good := r.header.Get(headerSignature)
			r.header.Set(headerSignature, sign(otherSecret, "x", "1", b)+" v1a,AAAA v2,x v1,short "+good)
		}, 200, metrics.WebhookStored},
		{"with a charset", func(r *request, _ string) { r.header.Set("Content-Type", "application/json; charset=utf-8") }, 200, metrics.WebhookStored},
		{"wrong key", func(r *request, id string) {
			r.header.Set(headerSignature, sign(otherSecret, id, r.header.Get(headerTimestamp), b))
		}, 404, metrics.WebhookBadCredentials},
		{"changed body", func(r *request, _ string) { r.body = bytes.Replace(b, []byte("team"), []byte("tean"), 1) }, 404, metrics.WebhookBadCredentials},
		{"changed ID", func(r *request, _ string) { r.header.Set(headerID, "another") }, 404, metrics.WebhookBadCredentials},
		{"changed time", func(r *request, _ string) {
			r.header.Set(headerTimestamp, strconv.FormatInt(e.clk.Now().Unix()-1, 10))
		}, 404, metrics.WebhookBadCredentials},
		{"too old", func(r *request, id string) { at(r, id, -5*time.Minute-2*time.Second) }, 404, metrics.WebhookBadTimestamp},
		{"from the future", func(r *request, id string) { at(r, id, 5*time.Minute+2*time.Second) }, 404, metrics.WebhookBadTimestamp},
		{"no time", func(r *request, _ string) { r.header.Set(headerTimestamp, "now") }, 404, metrics.WebhookBadHeaders},
		{"no signature", func(r *request, _ string) { r.header.Del(headerSignature) }, 404, metrics.WebhookBadHeaders},
		{"only another version", func(r *request, _ string) {
			r.header.Set(headerSignature, strings.Replace(r.header.Get(headerSignature), "v1,", "v2,", 1))
		}, 404, metrics.WebhookBadHeaders},
		{"two IDs", func(r *request, id string) { r.header.Add(headerID, id) }, 404, metrics.WebhookBadHeaders},
		{"long ID", func(r *request, _ string) { r.header.Set(headerID, strings.Repeat("a", 129)) }, 404, metrics.WebhookBadMessageID},
		{"huge signature header", func(r *request, _ string) {
			r.header.Set(headerSignature, r.header.Get(headerSignature)+strings.Repeat(" v1,AAAA", 600))
		}, 404, metrics.WebhookBadHeaders},
		// No downgrade: a token never helps, whatever it is.
		{"the token as secret token", func(r *request, _ string) {
			r.header.Del(headerSignature)
			r.header.Set(headerToken, secret)
		}, 404, metrics.WebhookBadHeaders},
		{"the token beside a wrong signature", func(r *request, id string) {
			r.header.Set(headerSignature, sign(otherSecret, id, r.header.Get(headerTimestamp), b))
			r.header.Set(headerToken, secret)
		}, 404, metrics.WebhookBadCredentials},
		{"GET", func(r *request, _ string) { r.method, r.body = http.MethodGet, nil }, 404, metrics.WebhookBadMethod},
		{"another content type", func(r *request, _ string) { r.header.Set("Content-Type", "application/x-www-form-urlencoded") }, 404, metrics.WebhookBadType},
	} {
		id := fmt.Sprintf("msg-%d", i)
		r := e.signed(src, secret, id, b)
		c.change(r, id)
		before := e.h.Results(src.ID)[c.result].Count
		counted := metricstest.Value(t, e.m, "spaceman_webhook_requests_total", "result", string(c.result))
		e.want(c.name, r, c.code)
		e.wantResult(src, c.result, before+1)
		if got := metricstest.Value(t, e.m, "spaceman_webhook_requests_total", "result", string(c.result)); got != counted+1 {
			t.Fatalf("%s: metric %v, want %v", c.name, got, counted+1)
		}
	}
	if got := e.deliveries(); got != "4" {
		t.Fatalf("%s deliveries, want 4", got)
	}
	if got := e.query("SELECT group_concat(DISTINCT id_kind) FROM webhook_deliveries"); got != events.WebhookIDHeader {
		t.Fatalf("message ID kinds %s", got)
	}
}

func TestSecretTokenMode(t *testing.T) {
	e := newEnv(t)
	src, token := e.source("main", events.WebhookSecretToken)
	b := body("merge_request")
	kind := func() string {
		return e.query("SELECT id_kind || ' ' || coalesce(message_id, '-') FROM webhook_deliveries ORDER BY rowid DESC LIMIT 1")
	}
	for _, c := range []struct {
		name            string
		id, idempotency string
		kind            string
	}{
		{"webhook-id first", "id-1", "key-1", "webhook_id id-1"},
		{"then Idempotency-Key", "", "key-1", "idempotency_key key-1"},
		{"then a hash", "", "", "body_hash -"},
	} {
		r := e.withToken(src, token, c.id, b)
		if c.idempotency != "" {
			r.header.Set(headerIdempotency, c.idempotency)
		}
		e.want(c.name, r, 200)
		if kind() != c.kind {
			t.Fatalf("%s: stored as %q", c.name, kind())
		}
		e.want(c.name+", again", r, 200)
	}
	e.wantResult(src, metrics.WebhookStored, 3)
	e.wantResult(src, metrics.WebhookRepeat, 3)

	// The hash covers the event header as well.
	r := e.withToken(src, token, "", b)
	r.header.Set(headerEvent, "Another Hook")
	e.want("another event header", r, 200)
	e.wantResult(src, metrics.WebhookStored, 4)

	// An ID that is there but malformed is refused, not replaced by the next rule. The token was right, so it is no failed
	// attempt.
	for _, bad := range []string{"", "a b", "ä", strings.Repeat("a", 129)} {
		r := e.withToken(src, token, "", b)
		r.header[http.CanonicalHeaderKey(headerID)] = []string{bad}
		r.header.Set(headerIdempotency, "key-2")
		e.want("bad ID", r, 404)
	}
	e.wantResult(src, metrics.WebhookBadMessageID, 4)

	for _, c := range []struct {
		name   string
		header []string
		result metrics.WebhookResult
	}{
		{"wrong token", []string{token + "x"}, metrics.WebhookBadCredentials},
		{"a part of the token", []string{token[:len(token)-1]}, metrics.WebhookBadCredentials},
		{"empty token", []string{""}, metrics.WebhookBadCredentials},
		{"no token", nil, metrics.WebhookBadHeaders},
		{"two tokens", []string{token, token}, metrics.WebhookBadHeaders},
	} {
		r := e.withToken(src, token, "id-9", b)
		r.header[headerToken] = c.header
		before := e.h.Results(src.ID)[c.result].Count
		e.want(c.name, r, 404)
		e.wantResult(src, c.result, before+1)
	}
	// A signature does not stand in for the token, also one made with the token as its key.
	r = e.withToken(src, "wrong", "id-9", b)
	ts := strconv.FormatInt(e.clk.Now().Unix(), 10)
	r.header.Set(headerTimestamp, ts)
	r.header.Set(headerSignature, sign("whsec_"+base64.StdEncoding.EncodeToString([]byte(token)), "id-9", ts, b))
	e.want("a signature", r, 404)
	if e.deliveries() != "4" {
		t.Fatalf("%s deliveries", e.deliveries())
	}
}

func TestRotation(t *testing.T) {
	for _, mode := range []string{events.WebhookSigning, events.WebhookSecretToken} {
		t.Run(mode, func(t *testing.T) {
			e := newEnv(t)
			src, old := e.source("main", mode)
			n := 0
			want := func(what, secret string, code int) {
				t.Helper()
				n++
				r := e.signed(src, secret, fmt.Sprint("m", n), body("push"))
				if mode == events.WebhookSecretToken {
					r = e.withToken(src, secret, fmt.Sprint("m", n), body("push"))
				}
				e.want(what, r, code)
			}
			src, next, err := e.svc.RotateWebhookSecret(e.ctx, admin, src.ID, src.Version, events.WebhookRotation{})
			must(t, err)
			want("the new secret", next, 200)
			want("the old secret in the overlap", old, 200)
			e.clk.Advance(events.DefaultWebhookOverlap)
			want("the old secret after the overlap", old, 404)
			want("the new secret after the overlap", next, 200)
			none := time.Duration(0)
			src, last, err := e.svc.RotateWebhookSecret(e.ctx, admin, src.ID, src.Version, events.WebhookRotation{Overlap: &none})
			must(t, err)
			want("a dropped secret", next, 404)
			want("the last secret", last, 200)
		})
	}
}

// A change of mode ends the old secret at once, in both directions, and a proof of one mode never meets a key of the other.
func TestModeChange(t *testing.T) {
	e := newEnv(t)
	src, token := e.source("main", events.WebhookSecretToken)
	src, signing, err := e.svc.ChangeWebhookAuthMode(e.ctx, admin, src.ID, src.Version, events.WebhookModeChange{AuthMode: events.WebhookSigning})
	must(t, err)
	e.want("the old token", e.withToken(src, token, "m1", body("push")), 404)
	both := e.signed(src, signing, "m2", body("push"))
	both.header.Set(headerToken, token)
	e.want("both", both, 200)

	p, bad := signatureProof(both.header, e.clk.Now())
	if bad != "" {
		t.Fatal(bad)
	}
	key, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(signing, "whsec_"))
	if !p.matches(both.body)(events.WebhookSigning, key) || p.matches(both.body)(events.WebhookSecretToken, key) || p.matches(both.body)(events.WebhookSigning, nil) {
		t.Fatal("a signature is matched with the wrong kind of key")
	}
	q, bad := tokenProof(both.header)
	if bad != "" {
		t.Fatal(bad)
	}
	if !q.matches(nil)(events.WebhookSecretToken, []byte(token)) || q.matches(nil)(events.WebhookSigning, []byte(token)) {
		t.Fatal("a token is matched with the wrong kind of key")
	}
}

// changing drops the token while the body arrives: it was right when the headers came.
type changing struct {
	*events.Service
	matched func()
}

func (c changing) MatchWebhookSecret(ctx context.Context, id string, match func(string, []byte) bool) (bool, error) {
	ok, err := c.Service.MatchWebhookSecret(ctx, id, match)
	c.matched()
	return ok, err
}

func TestTokenDroppedWhileTheBodyArrives(t *testing.T) {
	e := newEnv(t)
	src, token := e.source("main", events.WebhookSecretToken)
	var once sync.Once
	e.h.intake = changing{e.svc, func() {
		once.Do(func() {
			none := time.Duration(0)
			_, _, err := e.svc.RotateWebhookSecret(e.ctx, admin, src.ID, src.Version, events.WebhookRotation{Overlap: &none})
			if err != nil {
				t.Error(err)
			}
		})
	}}
	e.want("a token dropped meanwhile", e.withToken(src, token, "m1", body("push")), 404)
	if e.deliveries() != "0" {
		t.Fatal("stored")
	}
}

// Every refusal looks the same, whether the hook ID is unknown, malformed, of a disabled source or known.
func TestRefusalsRevealNothing(t *testing.T) {
	e := newEnv(t)
	src, secret := e.source("main", events.WebhookSigning)
	off, offSecret := e.source("off", events.WebhookSigning)
	e.exec("UPDATE event_connections SET enabled = 0 WHERE id = ?", off.ID)
	raw := func(hook, extra string) string {
		c, err := net.Dial("tcp", e.srv.Listener.Addr().String())
		must(t, err)
		defer func() { _ = c.Close() }()
		must(t, c.SetDeadline(time.Now().Add(10*time.Second)))
		_, err = fmt.Fprintf(c, "POST %s%s HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\n%sContent-Length: 2\r\n\r\n{}", Path, hook, extra)
		must(t, err)
		b, err := io.ReadAll(c) // ends because the connection is closed
		must(t, err)
		lines := strings.Split(string(b), "\r\n")
		kept := lines[:0]
		for _, l := range lines {
			if !strings.HasPrefix(l, "Date:") {
				kept = append(kept, l)
			}
		}
		return strings.Join(kept, "\n")
	}
	want := raw(strings.Repeat("A", 22), "")
	if !strings.HasPrefix(want, "HTTP/1.1 404 Not Found\nConnection: close\nContent-Length: 0\n") {
		t.Fatalf("unknown hook ID: %q", want)
	}
	ts := strconv.FormatInt(e.clk.Now().Unix(), 10)
	wrong := "webhook-id: m\r\nwebhook-timestamp: " + ts + "\r\nwebhook-signature: " + sign(offSecret, "m", ts, []byte("{}")) + "\r\n"
	for name, got := range map[string]string{"malformed hook ID": raw("nope", ""), "no hook ID": raw("", ""), "disabled source": raw(off.HookID, wrong),
		"no headers": raw(src.HookID, ""), "wrong signature": raw(src.HookID, wrong), "longer path": raw(src.HookID+"/x", "")} {
		if got != want {
			t.Errorf("%s differs: %q, want %q", name, got, want)
		}
	}
	// A disabled source has no failed-attempt limit to run into, which would tell it from an unknown one.
	for range maxFailures + 5 {
		if got := raw(off.HookID, ""); got != want {
			t.Fatalf("disabled source: %q", got)
		}
	}
	e.want("the known one", e.signed(src, secret, "m1", body("push")), 200)
}

// An unclean path or one without a hook ID must not be redirected: GitLab counts a redirect as success. And nothing
// behind the raw prefix is anything else's.
func TestIsPath(t *testing.T) {
	for p, want := range map[string]bool{Path + "x": true, Path: true, "/webhooks/gitlab": true, "/webhooks//gitlab/x": true, "//webhooks/gitlab/x": true,
		"/webhooks/./gitlab/x": true, "/a/../webhooks/gitlab/x": true, Path + "x/": true, Path + "../../api/v1/x": true, Path + "../..": true, "/webhooks/other": false, "/webhooks/gitlabx": false,
		"/webhooks/": false, "/": false, "": false, "/api/webhooks/gitlab/x": false} {
		if IsPath(p) != want {
			t.Errorf("IsPath(%q) = %v", p, !want)
		}
	}
}

func TestAllowedAddresses(t *testing.T) {
	e := newEnv(t)
	src, secret := e.source("main", events.WebhookSigning, "192.0.2.0/24", "2001:db8::1", "::ffff:203.0.113.5")
	for from, code := range map[string]int{"192.0.2.9": 200, "::ffff:192.0.2.9": 200, "2001:db8::1": 200, "203.0.113.5": 200,
		"198.51.100.7": 404, "2001:db8::2": 404, "192.0.2.9, 198.51.100.7": 404} {
		r := e.signed(src, secret, "m"+strconv.Itoa(len(from)), body("push"))
		r.from = from
		e.want(from, r, code)
	}
	e.wantResult(src, metrics.WebhookBadAddress, 3)
}

type endless struct{}

func (endless) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = ' '
	}
	return len(p), nil
}

func TestBodyLimits(t *testing.T) {
	e := newEnv(t)
	src, secret := e.source("signing", events.WebhookSigning)
	tok, token := e.source("token", events.WebhookSecretToken)

	largest := append(body("push"), bytes.Repeat([]byte(" "), MaxBodyBytes-len(body("push")))...)
	e.want("the largest body", e.signed(src, secret, "m1", largest), 200)
	// The client asks before it sends the body: the refusal closes the connection without reading it, and a client in the
	// middle of sending may see that before the answer.
	for _, r := range []*request{e.signed(src, secret, "m2", append(largest, ' ')), e.withToken(tok, token, "m2", append(largest, ' '))} {
		r.header.Set("Expect", "100-continue")
		e.want("one byte more", r, 413)
	}
	// A length that is not declared is found while reading; without a signature it is a failed attempt.
	r := e.signed(src, secret, "m3", nil)
	r.reader = io.LimitReader(endless{}, MaxBodyBytes+1)
	e.want("chunked", r, 413)
	e.wantResult(src, metrics.WebhookTooLarge, 2)
	if got := e.h.sources.m[src.ID].failures[netip.MustParseAddr("198.51.100.7")].n; got != 1 {
		t.Fatalf("%d failed attempts, want 1", got)
	}

	// A body that never ends in time. Only now is the time short: a slow machine takes longer to read the large ones above.
	e.h.readTimeout = 300 * time.Millisecond
	stalled := func(r *request) int {
		pr, pw := io.Pipe()
		defer func() { _ = pw.Close() }()
		r.reader = pr
		go func() { _, _ = pw.Write([]byte("{")) }()
		return e.send(r)
	}
	if got := stalled(e.signed(src, secret, "m4", nil)); got != 404 {
		t.Fatalf("a stalled body: %d", got)
	}
	if got := stalled(e.withToken(tok, token, "m4", nil)); got != 503 {
		t.Fatalf("a stalled body with a token: %d", got)
	}
	// Refused by its headers, a request is answered without waiting for the body.
	e.h.readTimeout = time.Minute
	start := time.Now()
	if got := stalled(e.withToken(tok, "wrong", "m5", nil)); got != 404 || time.Since(start) > 10*time.Second {
		t.Fatalf("a wrong token with a stalled body: %d after %s", got, time.Since(start))
	}
	if e.deliveries() != "1" {
		t.Fatalf("%s deliveries", e.deliveries())
	}
}

// The limit is kept per source and address, changes only the answer of requests that fail, and passes.
func TestFailedAttemptLimit(t *testing.T) {
	e := newEnv(t)
	src, secret := e.source("bad", events.WebhookSigning)
	other, otherSecret := e.source("other", events.WebhookSigning)
	guessed := "whsec_" + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	wrong := func(s *events.WebhookSource) *request { return e.signed(s, guessed, "m", body("push")) }
	for i := range maxFailures {
		e.want(fmt.Sprintf("failure %d", i+1), wrong(src), 404)
	}
	e.want("one more", wrong(src), 429)
	e.want("a request that verifies", e.signed(src, secret, "m1", body("push")), 200)
	e.want("still failing", wrong(src), 429)
	e.wantResult(src, metrics.WebhookBadCredentials, maxFailures+2)
	r := wrong(src)
	r.from = "198.51.100.8"
	e.want("another address", r, 404)
	e.want("another source, the same address", wrong(other), 404)
	e.want("another source, verified", e.signed(other, otherSecret, "m1", body("push")), 200)
	e.clk.Advance(limitWindow)
	e.want("a minute later", wrong(src), 404)
}

// A source counts as failing from the fifth failed request in a row, until one succeeds.
func TestFailingSources(t *testing.T) {
	e := newEnv(t)
	src, secret := e.source("bad", events.WebhookSigning)
	guessed := "whsec_" + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	first := e.clk.Now()
	for i := range failingAfter {
		if got := e.h.Failing(); len(got) != 0 {
			t.Fatalf("failing after %d failures: %v", i, got)
		}
		e.want("a failure", e.signed(src, guessed, "m", body("push")), 404)
		e.clk.Advance(time.Second)
	}
	if got := e.h.Failing(); !got[src.ID].Equal(first) {
		t.Fatalf("failing %v, want %s since %s", got, src.ID, first)
	}
	e.want("a request that verifies", e.signed(src, secret, "m1", body("push")), 200)
	if got := e.h.Failing(); len(got) != 0 {
		t.Fatalf("failing after a success: %v", got)
	}
}

// The failing notice lapses a day after the latest failure, as nothing else ends it on a quiet source, and a request that
// is not a POST is not counted: whoever opens the address in a browser must not raise it.
func TestFailingSourcesLapse(t *testing.T) {
	e := newEnv(t)
	src, _ := e.source("bad", events.WebhookSigning)
	guessed := "whsec_" + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	fail := func() { e.want("a failure", e.signed(src, guessed, "m", body("push")), 404) }
	for range failingAfter {
		r := e.signed(src, guessed, "m", nil)
		r.method = http.MethodGet
		e.want("a GET", r, 404)
	}
	if got := e.h.Failing(); len(got) != 0 {
		t.Fatalf("failing after GET requests: %v", got)
	}
	for range failingAfter {
		fail()
	}
	e.clk.Advance(failingFor - time.Second)
	if got := e.h.Failing(); len(got) != 1 {
		t.Fatalf("failing within a day: %v", got)
	}
	e.clk.Advance(time.Second)
	if got := e.h.Failing(); len(got) != 0 {
		t.Fatalf("still failing a day after the latest failure: %v", got)
	}
	// One failure later is not a sixth in a row: the run starts anew.
	fail()
	if got := e.h.Failing(); len(got) != 0 {
		t.Fatalf("failing after one failure a day later: %v", got)
	}
}

// One client can use a whole IPv6 /64, and the addresses a source remembers are bounded.
func TestFailureKeys(t *testing.T) {
	a, b, c := client(netip.MustParseAddr("2001:db8::1")), client(netip.MustParseAddr("2001:db8::ffff:2")), client(netip.MustParseAddr("2001:db8:0:1::1"))
	if a.key != b.key || a.key == c.key || a.ip == b.ip {
		t.Fatalf("keys %v %v %v", a, b, c)
	}
	s, now := newSources(), time.Unix(1000, 0)
	at := func(i int) address { return client(netip.AddrFrom4([4]byte{10, 0, byte(i >> 8), byte(i)})) }
	for i := range maxFailingClients {
		if s.fail("x", at(i), now) {
			t.Fatalf("address %d is over at its first failure", i)
		}
	}
	extra := at(maxFailingClients)
	if !s.fail("x", extra, now) || !s.failing("x", extra, now) || len(s.m["x"].failures) != maxFailingClients {
		t.Fatal("the remembered addresses are not bounded")
	}
	if s.failing("y", extra, now) || s.fail("y", extra, now) {
		t.Fatal("another source is affected")
	}
	later := now.Add(limitWindow)
	if s.fail("x", extra, later) || len(s.m["x"].failures) != 1 {
		t.Fatal("old addresses are not forgotten")
	}
}

func TestAcceptedLimit(t *testing.T) {
	e := newEnv(t)
	src, secret := e.source("main", events.WebhookSigning)
	other, otherSecret := e.source("other", events.WebhookSigning)
	for i := range maxAccepted {
		if !e.h.sources.accept(src.ID, e.clk.Now()) {
			t.Fatalf("request %d refused", i+1)
		}
	}
	e.want("over the limit", e.signed(src, secret, "m1", body("push")), 429)
	e.wantResult(src, metrics.WebhookRateLimited, 1)
	e.want("another source", e.signed(other, otherSecret, "m1", body("push")), 200)
	e.clk.Advance(limitWindow)
	e.want("a minute later", e.signed(src, secret, "m1", body("push")), 200)
}

// hold starts requests whose bodies do not arrive and waits until they hold n slots. They end with the test.
func (e *env) hold(n int, reqs ...*request) {
	e.t.Helper()
	for _, r := range reqs {
		pr, pw := io.Pipe()
		r.reader = pr
		e.t.Cleanup(func() { _ = pw.Close() })
		go func() { _, _ = e.try(r) }()
	}
	e.waitFor(fmt.Sprintf("%d slots taken", n), func() bool {
		e.h.bodies.mu.Lock()
		defer e.h.bodies.mu.Unlock()
		return e.h.bodies.shared+len(e.h.bodies.own) == n
	})
}

func (e *env) waitFor(what string, cond func() bool) {
	e.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !cond(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			e.t.Fatalf("timed out: %s", what)
		}
	}
}

// Sources whose requests are slow or fail take the whole shared pool, and never another source's own slot, although all
// come from one address.
func TestSlowSourcesDoNotBlockAnother(t *testing.T) {
	e := newEnv(t)
	e.h.bodyWait, e.h.provenBodyWait = 200*time.Millisecond, 200*time.Millisecond
	healthy, secret := e.source("healthy", events.WebhookSigning)
	var slow []*request
	for i := range 6 {
		src, s := e.source(fmt.Sprintf("slow-%d", i), events.WebhookSigning)
		for range 4 {
			r := e.signed(src, s, "m", nil)
			r.from = fmt.Sprintf("198.51.100.%d", i/2)
			slow = append(slow, r)
		}
	}
	// Six own slots and the eight shared ones; the others wait and get a 503.
	e.hold(6+sharedSlots, slow...)
	for i := range 5 {
		r := e.signed(healthy, secret, fmt.Sprint("m", i), body("push"))
		r.from = "198.51.100.0"
		e.want("the healthy source", r, 200)
	}
}

func TestBodySlots(t *testing.T) {
	b, ctx := newBodySlots(), context.Background()
	no, yes := func() bool { return false }, func() bool { return true }
	one, two := client(netip.MustParseAddr("192.0.2.1")), client(netip.MustParseAddr("192.0.2.2"))
	take := func(source string, from address, failing func() bool) func() {
		release, ok := b.acquire(ctx, time.Millisecond, slotRequest{source: source, from: from, mayOwn: yes, failing: failing})
		if !ok {
			return nil
		}
		return release
	}
	count := func(source string, from address, failing func() bool) (rs []func()) {
		for r := take(source, from, failing); r != nil; r = take(source, from, failing) {
			rs = append(rs, r)
		}
		return rs
	}
	var held []func()
	hold := func(what string, want int, rs []func()) {
		t.Helper()
		if len(rs) != want {
			t.Fatalf("%s: %d slots, want %d", what, len(rs), want)
		}
		held = append(held, rs...)
	}
	hold("a failing pair", 1, count("a", one, yes))
	hold("its source from elsewhere", 2, count("a", two, no))
	hold("source b", 1+sharedPerSource, count("b", one, no))
	hold("source c, the address at its limit", 1+sharedPerSource, count("c", one, no))
	hold("source d", 1, count("d", one, no))
	hold("source d from elsewhere", 2, count("d", two, no))
	// two has 4 shared slots now, one has 4: the pool is full.
	hold("source e", 1, count("e", client(netip.MustParseAddr("192.0.2.3")), no))
	for _, r := range held {
		r()
	}
	if b.shared != 0 || len(b.own)+len(b.bySource)+len(b.byClient)+len(b.byHolder) != 0 {
		t.Fatalf("not everything was given back: %+v", b)
	}
}

// A place that is given back goes to a request that waits, past those that may not have it.
func TestGateWaiting(t *testing.T) {
	var g gate
	free, blocked := 1, true
	take := func(ok func() bool) func() func() {
		return func() func() {
			if free == 0 || !ok() {
				return nil
			}
			free--
			return func() { free++ }
		}
	}
	release, ok := g.acquire(context.Background(), 0, queue{}, 10, take(func() bool { return true }))
	if !ok {
		t.Fatal("no place in an empty gate")
	}
	got := make(chan string, 2)
	wait := func(name string, d time.Duration, may func() bool) {
		n := len(g.waiting)
		go func() {
			r, ok := g.acquire(context.Background(), d, queue{}, 10, take(may))
			if !ok {
				name += " timed out"
			} else {
				defer r()
			}
			got <- name
		}()
		for {
			g.mu.Lock()
			queued := len(g.waiting) == n+1
			g.mu.Unlock()
			if queued {
				return
			}
			time.Sleep(time.Millisecond)
		}
	}
	wait("blocked", 500*time.Millisecond, func() bool { return !blocked })
	wait("second", time.Minute, func() bool { return true })
	release()
	if first, then := <-got, <-got; first != "second" || then != "blocked timed out" {
		t.Fatalf("%q, then %q", first, then)
	}
	if free != 1 || len(g.waiting) != 0 {
		t.Fatalf("%d free, %d waiting", free, len(g.waiting))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	free = 0
	if _, ok := g.acquire(ctx, time.Minute, queue{}, 10, take(func() bool { return true })); ok {
		t.Fatal("a place for an ended request")
	}
}

// slowSender counts how many bodies are normalised at once.
type slowSender struct {
	gitlabSender
	running, most atomic.Int32
	mu            sync.Mutex
	bySource      map[string]int
	twice         bool
}

func (s *slowSender) normalise(b []byte, ep *events.WebhookEndpoint) (*gitlab.Event, error) {
	n := s.running.Add(1)
	defer s.running.Add(-1)
	for m := s.most.Load(); n > m && !s.most.CompareAndSwap(m, n); m = s.most.Load() {
	}
	s.mu.Lock()
	s.bySource[ep.SourceID]++
	s.twice = s.twice || s.bySource[ep.SourceID] > 1
	s.mu.Unlock()
	time.Sleep(5 * time.Millisecond)
	s.mu.Lock()
	s.bySource[ep.SourceID]--
	s.mu.Unlock()
	return s.gitlabSender.normalise(b, ep)
}

// A parallel flood of good, repeated and forged requests: every good message is stored once, no more bodies are normalised
// at once than allowed, and nothing stays taken.
func TestParallelFlood(t *testing.T) {
	e := newEnv(t)
	e.h.bodyWait, e.h.provenBodyWait, e.h.normaliseWait = time.Minute, time.Minute, time.Minute
	slow := &slowSender{bySource: map[string]int{}}
	e.h.sender = slow
	const messages = 12
	var wg sync.WaitGroup
	var wrong atomic.Int32
	for s := range 3 {
		src, secret := e.source(fmt.Sprintf("s%d", s), events.WebhookSigning)
		for i := range messages {
			good := e.signed(src, secret, fmt.Sprint("m", i), body("push"))
			forged := e.signed(src, secret, fmt.Sprint("f", i), body("push"))
			forged.body, forged.from = body("issue"), "203.0.113.9"
			for r, want := range map[*request]int{good: 200, e.signed(src, secret, fmt.Sprint("m", i), body("push")): 200, forged: 404} {
				wg.Add(1)
				go func() {
					defer wg.Done()
					if got, err := e.try(r); err != nil || got != want {
						wrong.Add(1)
						t.Errorf("%d, want %d (%v)", got, want, err)
					}
				}()
			}
		}
	}
	wg.Wait()
	if got := e.deliveries(); got != strconv.Itoa(3*messages) {
		t.Errorf("%s deliveries, want %d", got, 3*messages)
	}
	if slow.most.Load() > maxNormalising || slow.twice {
		t.Errorf("%d bodies normalised at once, one source twice: %v", slow.most.Load(), slow.twice)
	}
	e.waitFor("all slots given back", func() bool {
		e.h.bodies.mu.Lock()
		defer e.h.bodies.mu.Unlock()
		return e.h.bodies.shared+len(e.h.bodies.own)+len(e.h.bodies.byHolder) == 0
	})
	diff, err := e.svc.CheckWebhookTotals(e.ctx)
	must(t, err)
	if len(diff) != 0 {
		t.Errorf("running totals differ: %+v", diff)
	}
}

func TestBusyNormaliser(t *testing.T) {
	e := newEnv(t)
	e.h.normaliseWait = 20 * time.Millisecond
	src, secret := e.source("main", events.WebhookSigning)
	for i := range maxNormalising {
		release, ok := e.h.normalisers.acquire(e.ctx, 0, fmt.Sprint("other-", i))
		if !ok {
			t.Fatal("no place")
		}
		defer release()
	}
	e.want("no place to normalise", e.signed(src, secret, "m1", body("push")), 503)
	e.wantResult(src, metrics.WebhookBusy, 1)
}

// 200 only after the commit: a commit that fails is a 503, and a resend is then stored.
func TestStorageFailure(t *testing.T) {
	var broken atomic.Bool
	e := newEnv(t, storetest.WithCommitFault(func() error {
		if broken.Load() {
			return errors.New("injected")
		}
		return nil
	}))
	src, secret := e.source("main", events.WebhookSigning)
	r := e.signed(src, secret, "m1", body("push"))
	broken.Store(true)
	e.want("a failing commit", r, 503)
	broken.Store(false)
	if e.deliveries() != "0" {
		t.Fatal("stored although refused")
	}
	e.wantResult(src, metrics.WebhookError, 1)
	e.want("the resend", r, 200)
	e.want("the resend, again", r, 200)
	if e.deliveries() != "1" {
		t.Fatalf("%s deliveries, want 1", e.deliveries())
	}
}

// failing is an intake whose storage fails in one place.
type failing struct {
	*events.Service
	endpoint, match, accept error
}

func (f failing) WebhookEndpoint(ctx context.Context, hook string) (*events.WebhookEndpoint, error) {
	if f.endpoint != nil {
		return nil, f.endpoint
	}
	return f.Service.WebhookEndpoint(ctx, hook)
}

func (f failing) MatchWebhookSecret(ctx context.Context, id string, match func(string, []byte) bool) (bool, error) {
	if f.match != nil {
		return false, f.match
	}
	return f.Service.MatchWebhookSecret(ctx, id, match)
}

func (f failing) AcceptWebhook(ctx context.Context, id string, m events.WebhookMessageID, ev *gitlab.Event) (events.AcceptedWebhook, error) {
	if f.accept != nil {
		return events.AcceptedWebhook{}, f.accept
	}
	return f.Service.AcceptWebhook(ctx, id, m, ev)
}

func TestFailures(t *testing.T) {
	e := newEnv(t)
	src, secret := e.source("main", events.WebhookSigning)
	boom := errors.New("boom")
	for _, c := range []struct {
		name   string
		intake failing
		code   int
	}{
		// It is not known whether the source exists, so not a 503.
		{"reading the source", failing{endpoint: boom}, 404},
		{"reading the secrets", failing{match: boom}, 503},
		{"storing", failing{accept: boom}, 503},
		{"the total limit", failing{accept: events.ErrWebhookStoreFull}, 503},
		{"disabled meanwhile", failing{accept: events.ErrWebhookInactive}, 404},
	} {
		c.intake.Service = e.svc
		e.h.intake = c.intake
		e.want(c.name, e.signed(src, secret, "m1", body("push")), c.code)
	}
	e.wantResult(src, metrics.WebhookError, 2)
	e.wantResult(src, metrics.WebhookStoreFull, 1)
	e.wantResult(src, metrics.WebhookInactive, 1)
}

func TestIgnoredAndInvalidEvents(t *testing.T) {
	e := newEnv(t)
	src, secret := e.source("main", events.WebhookSigning)
	e.want("an unsupported type", e.signed(src, secret, "m1", body("wiki_page")), 200)
	e.wantResult(src, metrics.WebhookUnsupported, 1)
	if e.query("SELECT last_event_at FROM webhook_sources") == "" {
		t.Fatal("an authentic event did not show that the source works")
	}
	e.want("no project", e.signed(src, secret, "m2", []byte(`{"object_kind":"work_item"}`)), 200)
	e.wantResult(src, metrics.WebhookNoProject, 1)
	for _, b := range []string{"", "null", "[]", "{", `{"object_kind":7}`, `{"a":1}`} {
		e.want(b, e.signed(src, secret, "m3", []byte(b)), 404)
	}
	e.wantResult(src, metrics.WebhookBadBody, 6)
	if n := e.h.sources.m[src.ID].failures; len(n) != 0 {
		t.Fatal("a verified request counted as a failed attempt")
	}
	if e.deliveries() != "0" {
		t.Fatal("stored")
	}
}

// Nothing of a request or a secret is logged, stored outside the event or counted by name.
func TestNothingSecretIsLogged(t *testing.T) {
	e := newEnv(t)
	src, secret := e.source("signing", events.WebhookSigning)
	tok, token := e.source("token", events.WebhookSecretToken)
	guess := make([]byte, 24)
	_, _ = rand.Read(guess)
	wrong := base64.RawURLEncoding.EncodeToString(guess)
	good := e.signed(src, secret, "message-id-5521", body("push"))
	e.want("signed", good, 200)
	e.want("token", e.withToken(tok, token, "message-id-5521", body("push")), 200)
	e.want("wrong token", e.withToken(tok, wrong, "message-id-5521", body("push")), 404)
	e.want("bad body", e.signed(src, secret, "message-id-5521", []byte(`{"body-text-7731`)), 404)
	boom := errors.New("boom")
	for _, f := range []failing{{endpoint: boom}, {match: boom}, {accept: boom}} {
		f.Service = e.svc
		e.h.intake = f
		_ = e.send(good)
		_ = e.send(e.withToken(tok, token, "message-id-5521", body("push")))
	}
	logs := e.log.String()
	if !strings.Contains(logs, "boom") {
		t.Fatal("central's own failures are not logged")
	}
	for name, s := range map[string]string{"signing token": strings.TrimPrefix(secret, "whsec_"), "secret token": token, "wrong token": wrong, "hook ID": src.HookID,
		"message ID": "message-id-5521", "body": "body-text-7731", "signature": strings.TrimPrefix(good.header.Get(headerSignature), "v1,"), "address": good.from} {
		if strings.Contains(logs, s) || strings.Contains(logs, url.QueryEscape(s)) {
			t.Errorf("the log holds the %s", name)
		}
	}
}

func FuzzProof(f *testing.F) {
	f.Add("m1", "1700000000", "v1,AAAA", "token", "key")
	f.Fuzz(func(t *testing.T, id, ts, signature, token, key string) {
		h := http.Header{}
		h.Set(headerID, id)
		h.Set(headerTimestamp, ts)
		h.Set(headerSignature, signature)
		h.Set(headerToken, token)
		h.Set(headerIdempotency, key)
		for _, mode := range []string{events.WebhookSigning, events.WebhookSecretToken, "none"} {
			p, bad := gitlabSender{}.proof(h, mode, time.Unix(1700000000, 0))
			if (p == nil) != (bad != "") {
				t.Fatalf("%s: proof %v with result %q", mode, p, bad)
			}
			if p != nil && p.matches([]byte("x"))(mode, bytes.Repeat([]byte{1}, 32)) && mode == events.WebhookSigning {
				t.Fatal("a guessed signature matched")
			}
		}
	})
}

// Stalled, wrongly signed requests from one address do not take the own slot of a source whose sender has proven itself
// at another, also before the attacking address counts as failing.
func TestStrangersLeaveTheOwnSlot(t *testing.T) {
	e := newEnv(t)
	e.h.bodyWait = 100 * time.Millisecond
	src, secret := e.source("main", events.WebhookSigning)
	e.want("the sender proves itself", e.signed(src, secret, "m0", body("push")), 200)
	guessed := "whsec_" + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	var attack []*request
	for range 12 {
		r := e.signed(src, guessed, "m", nil)
		r.from = "203.0.113.9"
		attack = append(attack, r)
	}
	e.hold(sharedPerSource, attack...)
	for i := range 5 {
		e.want("the sender", e.signed(src, secret, fmt.Sprint("m", i+1), body("push")), 200)
	}
	e.h.bodies.mu.Lock()
	defer e.h.bodies.mu.Unlock()
	if e.h.bodies.own[src.ID] || e.h.bodies.shared != sharedPerSource {
		t.Fatalf("own slot taken: %v, shared %d", e.h.bodies.own[src.ID], e.h.bodies.shared)
	}
}

func TestProvenAddresses(t *testing.T) {
	s, now := newSources(), time.Unix(1000, 0)
	at := func(i int) address { return client(netip.AddrFrom4([4]byte{10, 0, byte(i >> 8), byte(i)})) }
	if proven, any := s.standing("x", at(0)); proven || any {
		t.Fatal("proven before any request")
	}
	for i := range maxProvenClients {
		s.prove("x", at(i), secretID{}, strconv.Itoa(i), now.Add(time.Duration(i)))
	}
	s.prove("x", at(0), secretID{}, "again", now.Add(time.Hour)) // the second one is now the oldest
	s.prove("x", at(maxProvenClients), secretID{}, "new", now.Add(time.Hour))
	for i, want := range map[int]bool{0: true, 1: false, 2: true, maxProvenClients: true} {
		if proven, any := s.standing("x", at(i)); proven != want || !any {
			t.Errorf("address %d: proven %v", i, proven)
		}
	}
	if len(s.m["x"].proven) != maxProvenClients {
		t.Fatalf("%d addresses remembered", len(s.m["x"].proven))
	}
	if proven, any := s.standing("y", at(0)); proven || any {
		t.Fatal("another source is affected")
	}
}

// A message proves an address once. Its ID is kept while the message
// could still be sent again.
func TestProofIsNotRepeated(t *testing.T) {
	s, now := newSources(), time.Unix(1000, 0)
	a, b := client(netip.MustParseAddr("192.0.2.1")), client(netip.MustParseAddr("192.0.2.2"))
	current, other := fingerprint("signing", []byte("one")), fingerprint("signing", []byte("two"))
	if current == other || current == fingerprint("secret_token", []byte("one")) {
		t.Fatal("secrets are not told apart")
	}
	s.use("x", s.reading("x"), current, secretID{})
	s.prove("x", a, current, "m1", now)
	for _, at := range []time.Time{now, now.Add(2 * maxClockSkew)} {
		s.prove("x", b, current, "m1", at)
		if proven, _ := s.standing("x", b); proven {
			t.Fatalf("proven by a repeat after %s", at.Sub(now))
		}
	}
	s.prove("x", b, current, "m2", now.Add(2*maxClockSkew+limitWindow))
	if len(s.m["x"].provers) != 1 {
		t.Fatalf("%d messages remembered", len(s.m["x"].provers))
	}
}

// standing checks whether the address counts as proven for the source.
func (e *env) standing(what string, src *events.WebhookSource, from string, want bool) {
	e.t.Helper()
	if proven, _ := e.h.sources.standing(src.ID, client(netip.MustParseAddr(from))); proven != want {
		e.t.Fatalf("%s: %s proven %v, want %v", what, from, proven, want)
	}
}

func TestProvenEndsWithTheSecret(t *testing.T) {
	const old, sender = "203.0.113.9", "198.51.100.7"
	e := newEnv(t)
	src, secret := e.source("main", events.WebhookSigning)
	n := 0
	send := func(what, secret, from string, code int) {
		t.Helper()
		n++
		r := e.signed(src, secret, fmt.Sprint("m", n), body("push"))
		r.from = from
		e.want(what, r, code)
	}
	rotate := func(overlap time.Duration) string {
		t.Helper()
		cur, err := e.svc.GetWebhookSource(e.ctx, src.ID)
		must(t, err)
		_, s, err := e.svc.RotateWebhookSecret(e.ctx, admin, src.ID, cur.Version, events.WebhookRotation{Overlap: &overlap})
		must(t, err)
		return s
	}
	enable := func(on int) { e.exec("UPDATE event_connections SET enabled = ? WHERE id = ?", on, src.ID) }

	send("first", secret, old, 200)
	e.standing("first", src, old, true)

	// Replaced without overlap: a request with the old secret is refused, and finds its address forgotten.
	second := rotate(0)
	send("the replaced secret", secret, old, 404)
	e.standing("replaced", src, old, false)

	// During an overlap the previous secret is accepted and proves, until the overlap ends.
	third := rotate(time.Hour)
	send("the previous secret", second, old, 200)
	e.standing("overlap", src, old, true)
	send("the current secret", third, sender, 200)
	e.standing("current", src, sender, true)
	e.clk.Advance(time.Hour)
	send("after the overlap", second, old, 404)
	e.standing("after the overlap", src, old, false)
	e.standing("after the overlap", src, sender, true)

	// Or until the previous secret is dropped.
	fourth := rotate(time.Hour)
	send("still the previous secret", third, old, 200)
	e.standing("before the drop", src, old, true)
	cur, err := e.svc.GetWebhookSource(e.ctx, src.ID)
	must(t, err)
	_, err = e.svc.DropPreviousWebhookSecret(e.ctx, admin, src.ID, cur.Version)
	must(t, err)
	send("the dropped secret", third, old, 404)
	e.standing("dropped", src, old, false)
	e.standing("dropped", src, sender, false) // it had not sent with the new one yet
	third = fourth
	send("the current secret again", third, sender, 200)
	e.standing("current again", src, sender, true)

	// A source seen disabled forgets, whatever its secret is afterwards.
	enable(0)
	send("disabled", third, sender, 404)
	enable(1)
	e.standing("enabled again", src, sender, false)

	// A secret replaced while the source is disabled, with no request in between.
	send("again", third, old, 200)
	enable(0)
	fourth = rotate(0)
	enable(1)
	send("after enabling", fourth, sender, 200)
	e.standing("after enabling", src, old, false)
	e.standing("after enabling", src, sender, true)

	// Another mode, and back.
	mode := func(to string) string {
		t.Helper()
		cur, err := e.svc.GetWebhookSource(e.ctx, src.ID)
		must(t, err)
		_, s, err := e.svc.ChangeWebhookAuthMode(e.ctx, admin, src.ID, cur.Version, events.WebhookModeChange{AuthMode: to})
		must(t, err)
		return s
	}
	token := mode(events.WebhookSecretToken)
	e.want("a token", e.withToken(src, token, "t1", body("push")), 200)
	e.standing("another mode", src, sender, false)
	fifth := mode(events.WebhookSigning)
	send("signing again", fifth, old, 200)
	e.standing("signing again", src, sender, false)
}

// One captured request, sent again from more addresses than a source remembers, does not push the sender out.
func TestReplayDoesNotPushTheSenderOut(t *testing.T) {
	e := newEnv(t)
	src, secret := e.source("main", events.WebhookSigning)
	r := e.signed(src, secret, "m1", body("push"))
	e.want("the sender", r, 200)
	for i := range maxProvenClients + 5 {
		r.from = fmt.Sprintf("2001:db8:%x:%x::1", i>>8, i&0xff)
		e.want("the replay", r, 200)
	}
	e.standing("after the replays", src, "198.51.100.7", true)
	if n := len(e.h.sources.m[src.ID].proven); n != 1 {
		t.Fatalf("%d addresses proven", n)
	}
}

// A proven sender waits longer for a slot than a stranger, and in secret-token mode every sender counts as proven.
func TestProvenWaitsLonger(t *testing.T) {
	for _, mode := range []string{events.WebhookSigning, events.WebhookSecretToken} {
		t.Run(mode, func(t *testing.T) {
			e := newEnv(t)
			e.h.bodyWait, e.h.provenBodyWait = 20*time.Millisecond, time.Minute
			src, secret := e.source("main", mode)
			req := func(id string) *request {
				if mode == events.WebhookSecretToken {
					return e.withToken(src, secret, id, body("push"))
				}
				return e.signed(src, secret, id, body("push"))
			}
			if mode == events.WebhookSigning {
				e.want("the sender proves itself", req("m0"), 200)
			}
			// All slots the source can have, held by others.
			var held []func()
			for range 1 + sharedPerSource {
				release, ok := e.h.bodies.acquire(e.ctx, 0, slotRequest{source: src.ID, from: client(netip.MustParseAddr("192.0.2.1")),
					mayOwn: func() bool { return true }, failing: func() bool { return false }})
				if !ok {
					t.Fatal("no slot")
				}
				held = append(held, release)
			}
			r := req("m1")
			got := make(chan int, 1)
			go func() {
				code, err := e.try(r)
				if err != nil {
					t.Error(err)
				}
				got <- code
			}()
			e.waitFor("the request waits", func() bool {
				e.h.bodies.mu.Lock()
				defer e.h.bodies.mu.Unlock()
				return len(e.h.bodies.waiting) == 1
			})
			e.h.bodies.mu.Lock()
			proven := e.h.bodies.queued[queue{src.ID, true}]
			e.h.bodies.mu.Unlock()
			if proven != 1 {
				t.Error("it waits among the strangers")
			}
			time.Sleep(10 * e.h.bodyWait) // well past what a stranger may wait
			for _, release := range held {
				release()
			}
			if code := <-got; code != 200 {
				t.Fatalf("%d", code)
			}
		})
	}
}

// A secret replaced since the sender's last request is noticed before the slot: the address it proved waits as a
// stranger does, also while nothing has been verified with the new one.
func TestReplacedSecretBeforeTheSlot(t *testing.T) {
	e := newEnv(t)
	e.h.bodyWait, e.h.provenBodyWait = 20*time.Millisecond, time.Minute
	src, secret := e.source("main", events.WebhookSigning)
	e.want("the sender proves itself", e.signed(src, secret, "m0", body("push")), 200)
	none := time.Duration(0)
	_, _, err := e.svc.RotateWebhookSecret(e.ctx, admin, src.ID, src.Version, events.WebhookRotation{Overlap: &none})
	must(t, err)
	for range 1 + sharedPerSource {
		release, ok := e.h.bodies.acquire(e.ctx, 0, slotRequest{source: src.ID, from: client(netip.MustParseAddr("192.0.2.1")),
			mayOwn: func() bool { return true }, failing: func() bool { return false }})
		if !ok {
			t.Fatal("no slot")
		}
		defer release()
	}
	start := time.Now()
	e.want("with the replaced secret", e.signed(src, secret, "m1", body("push")), 503)
	if d := time.Since(start); d > 30*time.Second {
		t.Fatalf("it waited %s", d)
	}
	e.standing("after the rotation", src, "198.51.100.7", false)
}

// Only so many requests of a source wait, strangers and proven addresses apart.
func TestWaitingLimit(t *testing.T) {
	b := newBodySlots()
	ctx, cancel := context.WithCancel(context.Background())
	yes, no := func() bool { return true }, func() bool { return false }
	ask := func(wait time.Duration, proven bool) (func(), bool) {
		return b.acquire(ctx, wait, slotRequest{source: "a", from: client(netip.MustParseAddr("192.0.2.1")), proven: proven, mayOwn: yes, failing: no})
	}
	var held []func()
	for range 1 + sharedPerSource {
		release, ok := ask(0, false)
		if !ok {
			t.Fatal("no slot")
		}
		held = append(held, release)
	}
	var wg sync.WaitGroup
	queued := func(q queue) int {
		b.mu.Lock()
		defer b.mu.Unlock()
		return b.queued[q]
	}
	fill := func(proven bool, n int) {
		for range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if release, ok := ask(time.Minute, proven); ok {
					release()
				}
			}()
		}
		for queued(queue{"a", proven}) < n {
			time.Sleep(time.Millisecond)
		}
	}
	refused := func(proven bool) {
		t.Helper()
		start := time.Now()
		if _, ok := ask(time.Minute, proven); ok || time.Since(start) > 10*time.Second {
			t.Fatalf("proven %v: a full queue did not refuse at once", proven)
		}
	}
	fill(false, maxWaitingStrangers)
	refused(false)
	fill(true, maxWaitingProven) // the strangers' queue is full, and this one is not
	refused(true)
	cancel()
	wg.Wait()
	for _, r := range held {
		r()
	}
	if len(b.queued) != 0 || len(b.waiting) != 0 {
		t.Fatalf("still waiting: %v", b.queued)
	}
}

// A failure that is counted late does not restart the window that others opened meanwhile.
func TestLateFailureKeepsTheWindow(t *testing.T) {
	s, now := newSources(), time.Unix(1000, 0)
	from := client(netip.MustParseAddr("192.0.2.1"))
	for range 40 {
		s.fail("x", from, now)
	}
	if !s.fail("x", from, now.Add(-15*time.Second)) || s.m["x"].failures[from.key].n != 41 {
		t.Fatalf("a slightly older time restarted the window: %d", s.m["x"].failures[from.key].n)
	}

	// The same through the handler, for a request that outlasts a window: the clock is read when it is counted.
	e := newEnv(t)
	src, _ := e.source("main", events.WebhookSigning)
	e.h.intake = changing{e.svc, func() {
		e.clk.Advance(limitWindow + time.Second)
		for range 40 {
			e.h.sources.fail(src.ID, client(netip.MustParseAddr("198.51.100.7")), e.clk.Now())
		}
	}}
	guessed := "whsec_" + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	e.want("the slow request", e.signed(src, guessed, "m", body("push")), 429)
}

// An address that has used up its failed requests holds one body slot at most.
func TestFailingAddressHoldsOneSlot(t *testing.T) {
	e := newEnv(t)
	e.h.bodyWait = 100 * time.Millisecond
	src, secret := e.source("main", events.WebhookSigning)
	for range maxFailures {
		e.h.sources.fail(src.ID, client(netip.MustParseAddr("198.51.100.7")), e.clk.Now())
	}
	e.hold(1, e.signed(src, secret, "m1", nil))
	e.want("a second one from the failing address", e.signed(src, secret, "m2", body("push")), 503)
	r := e.signed(src, secret, "m3", body("push"))
	r.from = "198.51.100.8"
	e.want("another address", r, 200)
}

// leaving ends the request's context while its verified body is normalised, as a sender does that stops waiting.
type leaving struct {
	gitlabSender
	leave context.CancelFunc
}

func (l leaving) normalise(b []byte, ep *events.WebhookEndpoint) (*gitlab.Event, error) {
	l.leave()
	return l.gitlabSender.normalise(b, ep)
}

func TestStoredAfterTheSenderHasGone(t *testing.T) {
	e := newEnv(t)
	src, secret := e.source("main", events.WebhookSigning)
	r := e.signed(src, secret, "m1", body("push"))
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	e.h.sender = leaving{leave: cancel}
	req := httptest.NewRequestWithContext(ctx, r.method, r.path, bytes.NewReader(r.body))
	req.Header = r.header
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	if ctx.Err() == nil || rec.Code != 200 || e.deliveries() != "1" {
		t.Fatalf("status %d, %s deliveries", rec.Code, e.deliveries())
	}
}

// A rotation with overlap does not take the sender's standing away: under an attack of stalled requests it keeps the
// source's own slot with the old secret, and after changing to the new one.
func TestOverlapKeepsTheSenderProven(t *testing.T) {
	const sender = "198.51.100.7"
	e := newEnv(t)
	e.h.bodyWait = 100 * time.Millisecond
	src, old := e.source("main", events.WebhookSigning)
	e.want("the sender proves itself", e.signed(src, old, "m0", body("push")), 200)
	_, next, err := e.svc.RotateWebhookSecret(e.ctx, admin, src.ID, src.Version, events.WebhookRotation{})
	must(t, err)
	guessed := "whsec_" + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	var attack []*request
	for range 12 {
		r := e.signed(src, guessed, "m", nil)
		r.from = "203.0.113.9"
		attack = append(attack, r)
	}
	e.hold(sharedPerSource, attack...)
	for i, secret := range []string{old, old, old, next, next, old} {
		e.want(fmt.Sprint("request ", i), e.signed(src, secret, fmt.Sprint("m", i+1), body("push")), 200)
		e.standing("during the overlap", src, sender, true)
	}
	// The address has used the new secret, so the end of the overlap does not touch it.
	e.clk.Advance(events.DefaultWebhookOverlap)
	e.want("after the overlap", e.signed(src, next, "m9", body("push")), 200)
	e.standing("after the overlap", src, sender, true)
}

// A burst of the sender during an overlap waits as a proven one does, so none of it is refused.
func TestBurstDuringAnOverlap(t *testing.T) {
	const burst = 2 * maxWaitingStrangers
	e := newEnv(t)
	e.h.bodyWait, e.h.provenBodyWait, e.h.normaliseWait = 20*time.Millisecond, time.Minute, time.Minute
	src, old := e.source("main", events.WebhookSigning)
	e.want("the sender proves itself", e.signed(src, old, "m0", body("push")), 200)
	_, _, err := e.svc.RotateWebhookSecret(e.ctx, admin, src.ID, src.Version, events.WebhookRotation{})
	must(t, err)
	var held []func()
	for range 1 + sharedPerSource {
		release, ok := e.h.bodies.acquire(e.ctx, 0, slotRequest{source: src.ID, from: client(netip.MustParseAddr("192.0.2.1")),
			mayOwn: func() bool { return true }, failing: func() bool { return false }})
		if !ok {
			t.Fatal("no slot")
		}
		held = append(held, release)
	}
	got := make(chan int, burst)
	for i := range burst {
		r := e.signed(src, old, fmt.Sprint("b", i), body("push"))
		go func() {
			code, err := e.try(r)
			if err != nil {
				t.Error(err)
			}
			got <- code
		}()
	}
	e.waitFor("the burst waits", func() bool {
		e.h.bodies.mu.Lock()
		defer e.h.bodies.mu.Unlock()
		return e.h.bodies.queued[queue{src.ID, true}] == burst
	})
	for _, release := range held {
		release()
	}
	for range burst {
		if code := <-got; code != 200 {
			t.Fatalf("%d", code)
		}
	}
}

// When the list is full, addresses of the previous secret are forgotten first, and one of them never takes the place of an
// address of the current secret.
func TestPreviousSecretIsForgottenFirst(t *testing.T) {
	s, now := newSources(), time.Unix(1000, 0)
	at := func(i int) address { return client(netip.AddrFrom4([4]byte{10, 0, byte(i >> 8), byte(i)})) }
	previous, current := fingerprint("signing", []byte("one")), fingerprint("signing", []byte("two"))
	n := 0
	prove := func(i int, secret secretID) {
		n++
		s.prove("x", at(i), secret, strconv.Itoa(n), now.Add(time.Duration(n)))
	}
	proven := func(i int, want bool) {
		t.Helper()
		if got, _ := s.standing("x", at(i)); got != want {
			t.Errorf("address %d: proven %v", i, got)
		}
	}
	s.use("x", s.reading("x"), current, previous)
	prove(0, current) // the oldest of all
	for i := 1; i < maxProvenClients; i++ {
		prove(i, previous)
	}
	prove(maxProvenClients, previous)
	proven(0, true)
	proven(1, false)
	proven(maxProvenClients, true)
	prove(maxProvenClients+1, current)
	proven(0, true)
	proven(2, false)
	// The previous secret does not take an address's proof by the current one away.
	prove(0, previous)
	s.use("x", s.reading("x"), current, secretID{})
	proven(0, true)
	proven(3, false)
	// A list full of the current secret has no room for the previous one.
	s.use("x", s.reading("x"), current, previous)
	for i := range 2 * maxProvenClients {
		if len(s.m["x"].proven) == maxProvenClients {
			break
		}
		prove(2000+i, current)
	}
	prove(5000, previous)
	proven(5000, false)
	proven(0, true)
	prove(5001, current)
	proven(5001, true)
	proven(maxProvenClients+1, false) // now the longest without a request
	// A secret that was not read yet is newer than the current one, so it does take a place.
	prove(5002, fingerprint("signing", []byte("three")))
	proven(5002, true)
}

// A read of the secrets that something newer has overtaken is not applied.
func TestOldReadOfSecrets(t *testing.T) {
	s, now := newSources(), time.Unix(1000, 0)
	a := client(netip.MustParseAddr("192.0.2.1"))
	old, next := fingerprint("signing", []byte("one")), fingerprint("signing", []byte("two"))
	s.use("x", s.reading("x"), old, secretID{})
	stale := s.reading("x")
	s.use("x", s.reading("x"), next, secretID{})
	s.prove("x", a, next, "m1", now)
	s.use("x", stale, old, secretID{})
	if proven, _ := s.standing("x", a); !proven || s.m["x"].current != next {
		t.Fatal("an older read was applied after a newer one")
	}
	// The same when only a proof has seen the newer secret.
	s.use("y", s.reading("y"), old, secretID{})
	stale = s.reading("y")
	s.prove("y", a, next, "m1", now)
	s.use("y", stale, old, secretID{})
	if proven, _ := s.standing("y", a); !proven {
		t.Fatal("an older read forgot a newer proof")
	}
	// A proof by the previous secret says nothing newer than the read under way, which is applied.
	s.use("z", s.reading("z"), next, old)
	current := s.reading("z")
	s.prove("z", a, old, "m1", now)
	s.use("z", current, next, secretID{})
	if proven, _ := s.standing("z", a); proven {
		t.Fatal("a proof by the previous secret held off a newer read")
	}
}

// An address proven by the current secret that then uses one not read yet is labelled with the newer one, so that the next
// read does not forget it.
func TestProofByAnUnreadSecret(t *testing.T) {
	s, now := newSources(), time.Unix(1000, 0)
	a := client(netip.MustParseAddr("192.0.2.1"))
	old, next := fingerprint("signing", []byte("one")), fingerprint("signing", []byte("two"))
	s.use("x", s.reading("x"), old, secretID{})
	s.prove("x", a, old, "m1", now)
	s.prove("x", a, next, "m2", now)
	s.use("x", s.reading("x"), next, secretID{})
	if proven, _ := s.standing("x", a); !proven {
		t.Fatal("the sender is a stranger after using the new secret")
	}
}

// Message IDs are swept by the new time after the clock is set back, not only once it has caught up.
func TestProversSweptAfterTheClockIsSetBack(t *testing.T) {
	s, now := newSources(), time.Unix(100000, 0)
	a := client(netip.MustParseAddr("192.0.2.1"))
	secret := fingerprint("signing", []byte("one"))
	s.prove("x", a, secret, "before", now)
	back := now.Add(-3 * time.Hour)
	s.prove("x", a, secret, "m1", back)
	s.prove("x", a, secret, "m2", back.Add(2*maxClockSkew+limitWindow))
	if _, held := s.m["x"].provers["m1"]; held {
		t.Fatal("an expired message ID is still held")
	}
}

// unreadable fails the reads of the secrets while failing is set, after offering none.
type unreadable struct {
	*events.Service
	failing *atomic.Bool
}

func (u unreadable) MatchWebhookSecret(ctx context.Context, id string, match func(string, []byte) bool) (bool, error) {
	if u.failing.Load() {
		return false, errors.New("broken")
	}
	return u.Service.MatchWebhookSecret(ctx, id, match)
}

// A failure to read the secrets says nothing about which are accepted, so it forgets no address.
func TestUnreadableSecretsForgetNobody(t *testing.T) {
	const sender = "198.51.100.7"
	e := newEnv(t)
	src, secret := e.source("main", events.WebhookSigning)
	e.want("the sender proves itself", e.signed(src, secret, "m1", body("push")), 200)
	failing := new(atomic.Bool)
	e.h.intake = unreadable{e.svc, failing}
	failing.Store(true)
	e.want("while the secrets cannot be read", e.signed(src, secret, "m2", body("push")), 503)
	e.standing("after the failure", src, sender, true)
}

// pausing holds one read of the secrets after it was made and before it is used.
type pausing struct {
	*events.Service
	calls  *atomic.Int32
	at     int32
	paused chan struct{}
	resume chan struct{}
}

func (p pausing) MatchWebhookSecret(ctx context.Context, id string, match func(string, []byte) bool) (bool, error) {
	n, waited := p.calls.Add(1), false
	return p.Service.MatchWebhookSecret(ctx, id, func(mode string, key []byte) bool {
		if n == p.at && !waited {
			waited = true
			close(p.paused)
			<-p.resume
		}
		return match(mode, key)
	})
}

// A request that read the old secret just before a rotation does not undo what the sender proved with the new one, whether
// it was about to look up who is proven or to verify.
func TestReadAcrossARotation(t *testing.T) {
	for name, at := range map[string]int32{"before the slot": 1, "verifying": 2} {
		t.Run(name, func(t *testing.T) {
			const sender, other = "198.51.100.7", "203.0.113.9"
			e := newEnv(t)
			src, old := e.source("main", events.WebhookSigning)
			e.want("the sender proves itself", e.signed(src, old, "m0", body("push")), 200)
			e.standing("first", src, sender, true) // or the reads below are not the ones counted
			p := pausing{Service: e.svc, calls: new(atomic.Int32), at: at, paused: make(chan struct{}), resume: make(chan struct{})}
			e.h.intake = p
			// Also when the test fails, or the server would wait for the held request for ever.
			resume := sync.OnceFunc(func() { close(p.resume) })
			t.Cleanup(resume)
			r := e.signed(src, old, "m1", body("push"))
			r.from = other
			got := make(chan int, 1)
			go func() {
				code, err := e.try(r)
				if err != nil {
					t.Error(err)
				}
				got <- code
			}()
			<-p.paused
			none := time.Duration(0)
			_, next, err := e.svc.RotateWebhookSecret(e.ctx, admin, src.ID, src.Version, events.WebhookRotation{Overlap: &none})
			must(t, err)
			e.want("the new secret", e.signed(src, next, "m2", body("push")), 200)
			resume()
			<-got
			e.standing("after the old read", src, sender, true)
			e.want("the sender", e.signed(src, next, "m3", body("push")), 200)
			e.standing("at the next request", src, other, false)
		})
	}
}
