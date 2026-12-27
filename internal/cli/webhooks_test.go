package cli

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ADR-0129: the webhook commands send what the API takes; a generated secret goes to --secret-file and a signing token is
// read from a file, never a flag value.
func TestWebhookCommands(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	f.json("GET /spaces", 200, map[string]any{"items": []any{map[string]any{"id": spaceID, "slug": "pay"}}})
	e := f.env()
	src := map[string]any{"id": "ecn_1", "name": "acme", "gitlab_url": "https://gitlab.example.com", "enabled": true, "version": 3,
		"allowed_projects": []any{"acme/"}, "allowed_addresses": []any{}, "auth_mode": "signing", "hook_id": "h"}
	f.on("POST /webhook-sources", func(w http.ResponseWriter, _ *http.Request, body map[string]any) {
		reply(w, 201, map[string]any{"source": src, "secret": "whsec_generated"})
	})
	f.json("GET /webhook-sources/ecn_1", 200, src)
	f.on("PUT /webhook-sources/ecn_1", func(w http.ResponseWriter, _ *http.Request, body map[string]any) { reply(w, 200, body) })
	f.on("POST /webhook-sources/ecn_1/rotate-secret", func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		reply(w, 200, map[string]any{"source": src})
	})
	f.on("POST /webhook-sources/ecn_1/grants", func(w http.ResponseWriter, _ *http.Request, body map[string]any) { reply(w, 201, body) })

	out := filepath.Join(t.TempDir(), "secret")
	shown := e.ok(t, "event", "webhook", "create", "--name", "acme", "--gitlab-url", "https://gitlab.example.com", "--owner-space", "pay",
		"--secret-file", out)
	if b, err := os.ReadFile(out); err != nil || string(b) != "whsec_generated\n" || strings.Contains(shown, "whsec_generated") {
		t.Fatalf("secret file %q (%v), output %s", b, err, shown)
	}
	if b := f.last("POST", "/webhook-sources").body; b["space_id"] != spaceID {
		t.Fatalf("create %v", b)
	}
	// An update keeps what was not given.
	e.ok(t, "event", "webhook", "disable", "ecn_1")
	r := f.last("PUT", "/webhook-sources/ecn_1")
	if r.header.Get("If-Match") != `"3"` || r.body["enabled"] != false || r.body["name"] != "acme" || len(r.body["allowed_projects"].([]any)) != 1 || r.body["hook_id"] != nil {
		t.Fatalf("disable %v %v", r.header, r.body)
	}
	token := writeFile(t, "token", "whsec_given\n", 0o600)
	e.code(t, ExitUsage, "event", "webhook", "rotate", "ecn_1", "--signing-token-file", token, "--secret-file", out+"2")
	e.ok(t, "event", "webhook", "rotate", "ecn_1", "--signing-token-file", token, "--overlap-seconds", "0")
	if b := f.last("POST", "/webhook-sources/ecn_1/rotate-secret").body; b["signing_token"] != "whsec_given" || b["overlap_seconds"] != float64(0) {
		t.Fatalf("rotate %v", b)
	}
	e.ok(t, "event", "webhook", "grant", "add", "ecn_1", "--space", "pay", "--path", "acme/")
	if b := f.last("POST", "/webhook-sources/ecn_1/grants").body; b["space_id"] != spaceID || b["path"] != "acme/" {
		t.Fatalf("grant %v", b)
	}
	e.code(t, ExitUsage, "event", "webhook", "delete", "ecn_1")
}
