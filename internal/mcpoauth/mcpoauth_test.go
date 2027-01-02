package mcpoauth

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-x/netpolicy"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/keyring"
)

// service is a Service that fetches documents from a TLS server answering with serve. Access can't be approved with it.
func service(t *testing.T, serve http.HandlerFunc, policy func(*netpolicy.Policy), mod ...func(*Options)) (*Service, string, *bytes.Buffer) {
	t.Helper()
	srv := httptest.NewTLSServer(serve)
	t.Cleanup(srv.Close)
	p := netpolicy.Policy{AllowPrivate: true, ExtraRoots: []*x509.Certificate{srv.Certificate()}}
	if policy != nil {
		policy(&p)
	}
	raw, err := keyring.GenerateKEK()
	if err != nil {
		t.Fatal(err)
	}
	kek, err := keyring.NewLocalKEK(raw)
	if err != nil {
		t.Fatal(err)
	}
	st := openStore(t)
	kr, err := keyring.Load(context.Background(), st, kek)
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	o := Options{PublicURL: "https://spaceman.example", ResourcePath: "/api/v1/mcp", MetadataURLs: []string{srv.URL + "/client.json"},
		Fetch: p, Log: slog.New(slog.NewTextHandler(&logs, nil))}
	for _, m := range mod {
		m(&o)
	}
	svc, err := New(st, kr, nil, audit.NewWriter(kr), o)
	if err != nil {
		t.Fatal(err)
	}
	return svc, srv.URL + "/client.json", &logs
}

func query(clientID string) string {
	return url.Values{"response_type": {"code"}, "client_id": {clientID}, "redirect_uri": {"https://app.example/callback"}, "state": {"s"},
		"code_challenge": {"E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"}, "code_challenge_method": {"S256"}}.Encode()
}

// A client's document is fetched only for a listed client, only from a public address, without following redirects, and
// must be small and name its own URL (ADR-0135).
func TestClientMetadataDocuments(t *testing.T) {
	t.Parallel()
	doc := func(id string, pad int) []byte {
		b, _ := json.Marshal(map[string]any{"client_id": id, "client_name": "App", "redirect_uris": []string{"https://app.example/callback"},
			"token_endpoint_auth_method": "none", "client_uri": "https://app.example/" + strings.Repeat("x", pad)})
		return b
	}
	own := func(r *http.Request) string { return "https://" + r.Host + "/client.json" }
	good := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(doc(own(r), 0))
	}
	for name, c := range map[string]struct {
		serve  http.HandlerFunc
		policy func(*netpolicy.Policy)
		ok     bool
	}{
		"good":            {serve: good, ok: true},
		"private address": {serve: good, policy: func(p *netpolicy.Policy) { p.AllowPrivate = false }},
		"redirect": {serve: func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/client.json" {
				http.Redirect(w, r, "/other.json", http.StatusFound)
				return
			}
			good(w, r)
		}},
		"too large": {serve: func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(append(doc(own(r), 0), bytes.Repeat([]byte(" "), 64<<10)...))
		}},
		"another client_id": {serve: func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(doc("https://app.example/client.json", 0))
		}},
		"refused": {serve: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			hits := 0
			svc, id, _ := service(t, func(w http.ResponseWriter, r *http.Request) { hits++; c.serve(w, r) }, c.policy)
			req, redirect, err := svc.Open(context.Background(), "usr_1", "192.0.2.1", query(id))
			if c.ok {
				if err != nil || req == nil || req.ClientID != id || redirect != "" {
					t.Fatalf("%+v %q %v", req, redirect, err)
				}
				// A client that isn't listed is refused before anything is fetched.
				before := hits
				if _, _, err := svc.Open(context.Background(), "usr_1", "192.0.2.1", query(strings.Replace(id, "client.json", "evil.json", 1))); !errors.Is(err, apperr.ErrForbidden) || hits != before {
					t.Fatalf("an unlisted client: %v, %d fetches", err, hits-before)
				}
				return
			}
			if err == nil || req != nil || redirect != "" {
				t.Fatalf("accepted: %+v %q", req, redirect)
			}
			if name == "private address" && hits != 0 {
				t.Fatal("the private address was reached")
			}
		})
	}
}

// What a client asks for bounds what its user can give it.
func TestAskedScopes(t *testing.T) {
	t.Parallel()
	for raw, want := range map[string]string{"spaceman:read": "spaceman:read", "spaceman:read offline_access": "spaceman:read", "": "spaceman:read spaceman:write",
		"offline_access": "spaceman:read spaceman:write", "spaceman:write": "spaceman:read spaceman:write", "openid profile": "spaceman:read spaceman:write"} {
		if got := askedScopes(raw); got != want {
			t.Errorf("%q: %q, want %q", raw, got, want)
		}
	}
}

// A store that fails is logged: the client hears only server_error.
func TestStoreFailureIsLogged(t *testing.T) {
	t.Parallel()
	svc, _, logs := service(t, nil, nil)
	if err := svc.s.Close(); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	form := url.Values{"grant_type": {"authorization_code"}, "code": {"spacemanmcp_ac_" + strings.Repeat("A", 43)}, "redirect_uri": {"https://app.example/callback"},
		"client_id": {"someone"}, "code_verifier": {strings.Repeat("v", 43)}}.Encode()
	r := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(form))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	svc.ServeHTTP(rec, r)
	if rec.Code < 500 || !strings.Contains(logs.String(), "level=ERROR") || strings.Contains(logs.String(), strings.Repeat("A", 43)) {
		t.Fatalf("%d %s\nlog: %s", rec.Code, rec.Body, logs)
	}
}

// tokenRequest posts to the token endpoint from an address.
func tokenRequest(svc *Service, remote string, form url.Values) {
	r := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.RemoteAddr = remote
	svc.ServeHTTP(httptest.NewRecorder(), r)
}

// A refused request's client_id is logged only when it names a listed client: anything can be sent in that field.
func TestRefusalLogsOnlyListedClientIDs(t *testing.T) {
	t.Parallel()
	svc, id, logs := service(t, nil, nil)
	secret := "spacemanmcp_rt_" + strings.Repeat("B", 43)
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {"x"}, "client_id": {secret}}
	tokenRequest(svc, "192.0.2.1:1", form)
	if s := logs.String(); !strings.Contains(s, "client_id=unlisted") || strings.Contains(s, secret) {
		t.Fatalf("log: %s", s)
	}
	form.Set("client_id", id)
	tokenRequest(svc, "192.0.2.1:1", form)
	if !strings.Contains(logs.String(), id) {
		t.Fatalf("a listed client is not named: %s", logs)
	}
}

// The clean-up also forgets the failed client sign-ins that the library keeps in memory, which anyone can add to.
func TestPurgeForgetsFailedSignIns(t *testing.T) {
	t.Parallel()
	clk := clock.NewFake(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
	svc, _, _ := service(t, nil, nil, func(o *Options) { o.Clock = clk })
	// The library's table, which it doesn't export.
	entries := func() int {
		return reflect.ValueOf(svc.srv).Elem().FieldByName("backoffStore").Elem().FieldByName("m").Len()
	}
	for i := range 5 {
		tokenRequest(svc, fmt.Sprintf("192.0.2.%d:1", i+1), url.Values{"grant_type": {"refresh_token"}, "refresh_token": {"x"},
			"client_id": {"made-up"}, "client_secret": {"wrong"}})
	}
	if n := entries(); n != 10 {
		t.Fatalf("%d entries", n)
	}
	clk.Advance(25 * time.Hour)
	if err := Purge(context.Background(), svc.s, svc); err != nil {
		t.Fatal(err)
	}
	if n := entries(); n != 0 {
		t.Fatalf("%d entries after the clean-up", n)
	}
}

// The service owns every well-known path, so that the web UI's page never answers one; the consent page is the web UI's
// while OAuth is on.
func TestHandles(t *testing.T) {
	t.Parallel()
	on, off := &Service{}, (*Service)(nil)
	for path, want := range map[string][2]bool{"/.well-known/anything": {true, true}, "/oauth/token": {true, true}, "/oauth/revoke": {true, true},
		"/oauth/authorize": {false, true}, "/oauth/other": {false, false}, "/": {false, false}, "/api/v1/mcp": {false, false}} {
		if got := [2]bool{on.Handles(path), off.Handles(path)}; got != want {
			t.Errorf("%s: %s, want %s", path, fmt.Sprint(got), fmt.Sprint(want))
		}
	}
}
