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
	"strings"
	"testing"

	"github.com/aurimasniekis/go-x/netpolicy"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/keyring"
)

// service is a Service that fetches documents from a TLS server answering with serve. Access can't be approved with it.
func service(t *testing.T, serve http.HandlerFunc, policy func(*netpolicy.Policy)) (*Service, string, *bytes.Buffer) {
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
	svc, err := New(st, kr, nil, audit.NewWriter(kr), Options{PublicURL: "https://spaceman.example", ResourcePath: "/api/v1/mcp", MetadataURLs: []string{srv.URL + "/client.json"},
		Fetch: p, Log: slog.New(slog.NewTextHandler(&logs, nil))})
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
			req, redirect, err := svc.Open(context.Background(), "192.0.2.1", query(id))
			if c.ok {
				if err != nil || req == nil || req.ClientID != id || redirect != "" {
					t.Fatalf("%+v %q %v", req, redirect, err)
				}
				// A client that isn't listed is refused before anything is fetched.
				before := hits
				if _, _, err := svc.Open(context.Background(), "192.0.2.1", query(strings.Replace(id, "client.json", "evil.json", 1))); !errors.Is(err, apperr.ErrForbidden) || hits != before {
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
