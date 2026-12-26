package app_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/events"
	"github.com/aurimasniekis/go-spaceman/internal/webhooks"
)

// SM-EVT-023: central's public handler serves the webhook sources' endpoint outside the API, without a session, CSRF token
// or Origin. Without a source every request is the bare 404, never a redirect, which GitLab counts as success. A source
// made by the service takes a signed event.
func TestWebhookSourceRoute(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	const body = `{"object_kind":"push","ref":"refs/heads/main","project":{"id":1,"path_with_namespace":"team/app"}}`
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	post := func(path string, hdr ...string) int {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, h.srv.URL, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.URL.Path = path
		req.Header.Set("Content-Type", "application/json")
		for i := 0; i < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	unknown := strings.Repeat("A", 22)
	for _, p := range []string{webhooks.Path + unknown, webhooks.Path, "/webhooks/gitlab", "/webhooks//gitlab/" + unknown, webhooks.Path + unknown + "/", webhooks.Path + "x/../" + unknown} {
		if code := post(p); code != http.StatusNotFound {
			t.Errorf("%s: %d, want 404", p, code)
		}
	}

	src, secret, err := h.c.Events.CreateWebhookSource(t.Context(), audit.System, events.WebhookSourceInput{Name: "gitlab", GitLabURL: "https://gitlab.example.com", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, "whsec_"))
	if err != nil {
		t.Fatal(err)
	}
	ts := strconv.FormatInt(h.c.Clock.Now().Unix(), 10)
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("m1." + ts + "." + body))
	signature := "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
	if code := post(webhooks.Path+src.HookID, "webhook-id", "m1", "webhook-timestamp", ts, "webhook-signature", signature); code != http.StatusOK {
		t.Fatalf("a signed event: %d", code)
	}
	if code := post(webhooks.Path+src.HookID, "webhook-id", "m2", "webhook-timestamp", ts, "webhook-signature", signature); code != http.StatusNotFound {
		t.Fatalf("another message with the same signature: %d", code)
	}
	var n int
	if err := h.c.Store.ReadDB().QueryRowContext(t.Context(), "SELECT count(*) FROM webhook_deliveries WHERE message_id = 'm1'").Scan(&n); err != nil || n != 1 {
		t.Fatalf("%d deliveries (%v)", n, err)
	}
}
