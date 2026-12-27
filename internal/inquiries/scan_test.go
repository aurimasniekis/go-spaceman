package inquiries_test

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/inquiries"
)

func randomHex(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	_, err := rand.Read(b)
	must(t, err)
	return hex.EncodeToString(b)
}

// SM-INQ-014: every class of ADR-0130 point 9 holds an answer, wherever it stands and however it is written, and the finding
// names the class only. Names the operator made public don't.
func TestScan(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	f.exec("UPDATE nodes SET name = 'build-host'")
	f.exec("UPDATE spaces SET name = 'Blue Falcon', slug = 'falcon-space'")
	for _, r := range [][3]string{{"rep_1", "inner-app", "git@git.acme-corp.example:platform-team/inner-app.git"}, {"rep_2", "sidecar", "https://github.com/somebody/hidden-repo"},
		{"rep_3", "widget", "/srv/git/widget-src"}} {
		f.exec("INSERT INTO space_repositories (id, space_id, name, path, url, created_at, created_by, updated_at, updated_by) VALUES (?, ?, ?, ?, ?, 0, 't', 0, 't')", r[0], space, r[1], r[0], r[2])
	}
	f.configure(space, func(s *inquiries.Settings) {
		s.Repositories = []inquiries.Repository{{RepositoryID: "rep_3", Branch: "main", PublicLabel: "widget"}}
		s.PublicNames = []string{"my-sidecar"}
	})
	scan := inquiries.NewScan(f.s)
	commit := randomHex(t, 20)
	evidence := []inquiries.Evidence{{Kind: "file", Reference: "widget:docs/setup.md#L1-L20", Revision: commit}}
	token := "gh" + "p_" + strings.Repeat("a1B2", 9)
	raw := make([]byte, 45)
	_, err := rand.Read(raw)
	must(t, err)
	for text, class := range map[string]string{
		"use " + token:                   "token",
		"use g\U0000200bhp_" + token[4:]: "token",
		"use g**h**p\\_" + token[4:]:     "token",
		"-----BEGIN " + "PRIVATE KEY-----\nabc\n-----END " + "PRIVATE KEY-----": "private_key",
		"password: correcthorse":                   "assignment",
		"the hash " + randomHex(t, 32):             "random",
		"data " + strings.Repeat("abcdefgh", 5):    "encoded",
		"bytes %70%61%73%73%77%64":                 "encoded",
		"it runs on 10.1.2.3":                      "ip_address",
		"it runs on 10\\.1\\.2\\.3:80":             "ip_address",
		"it runs on 10&#46;1&#46;2&#46;3":          "ip_address",
		"it runs on 10&#xff0e;1&#65294;2&#x3002;3": "ip_address",
		"it runs on 10.1&ZeroWidthSpace;.2.3":      "ip_address",
		"it runs on 10.1&#1;.2.3":                  "unreadable",
		"it runs on fe80::1.":                      "ip_address",
		"it runs on [2001:db8::1]:443":             "ip_address",
		"at 52:54:00:12:34:56":                     "ip_address",
		"ask db.corp":                              "internal_host",
		"ask vault.prod.internal, then":            "internal_host",
		"ask DB.HOME.ARPA":                         "internal_host",
		"open http://grafana:3000/x":               "internal_host",
		"open https://vault":                       "internal_host",
		"on build-host":                            "real_name",
		"on Build_Host":                            "real_name",
		"on buildhost":                             "real_name",
		"in the blue falcon space":                 "real_name",
		"in `BlueFalconClient`":                    "real_name",
		"in falcon-space":                          "real_name",
		"inner app":                                "real_name",
		"by the Platform Team":                     "real_name",
		"on git.acme-corp.example":                 "real_name",
		"hidden_repo":                              "real_name",
		"by somebody":                              "real_name",
		"the sidecar":                              "real_name",
		"the widget-src":                           "real_name",
		"in b**uild**-host":                        "real_name",
		"see /home/me/x":                           "local_path",
		"see (/etc/app.conf)":                      "local_path",
		"see ~/x":                                  "local_path",
		"see $HOME/x":                              "local_path",
		"see C:\\Users\\x":                         "local_path",
		"see \\\\server\\share":                    "local_path",
		"Linux 6.8.0-41-generic":                   "system_details",
		"kernel version 6.8":                       "system_details",
		"on Ubuntu 24.04":                          "system_details",
		"Platform: linux":                          "system_details",
		"OS Version: x":                            "system_details",
		"Primary working directory: x":             "system_details",
		"ask me@example.com":                       "email_address",
		"ask me＠example.com":                       "email_address",
		"it is \x01":                               "unreadable",
		"it is \xff":                               "unreadable",
		"it is \U0000e000":                         "unreadable",
	} {
		hold, found, err := scan(f.ctx, space, text, evidence)
		if err != nil || !hold || !strings.Contains(", "+found+",", ", "+class+",") {
			t.Errorf("%q: held %v for %q, %v; want %s", text, hold, found, err, class)
		}
		if err == nil && strings.ContainsAny(found, "0123456789/@") {
			t.Errorf("the finding tells the text: %q", found)
		}
	}
	for _, text := range []string{
		"The widget reads docs/setup.md and calls `store.Open(ctx)` once.", "Version 1.2.3 of std::string, at 10:30:00, 3/4 of them, and/or none.",
		"It is my-sidecar, MySidecar for short.", "See https://docs.example.com/a and the route /spaces/{id}/inquiries.", "At commit " + commit + ".", "It needs Linux and a shell.",
		"The internal package internal/store/migrations/0088_inquiries.sql has it.", "",
	} {
		if hold, found, err := scan(f.ctx, space, text, evidence); err != nil || hold {
			t.Errorf("%q: held for %q, %v", text, found, err)
		}
	}
	// Evidence is scanned as well, and only its own commit is no random string.
	for _, e := range []inquiries.Evidence{{Reference: "widget:inner-app/README.md"}, {Reference: "widget:hosts/10.1.2.3.md#L1"}, {Reference: "widget:me@example.com/README.md"}} {
		if hold, _, err := scan(f.ctx, space, "fine", []inquiries.Evidence{e}); err != nil || !hold {
			t.Errorf("%s: held %v, %v", e.Reference, hold, err)
		}
	}
	if hold, _, _ := scan(f.ctx, space, "At commit "+randomHex(t, 20), evidence); !hold {
		t.Error("another commit is let through")
	}
	if hold, _, _ := scan(f.ctx, space, base64.StdEncoding.EncodeToString(raw), nil); !hold {
		t.Error("base64 is let through")
	}
	// In doubt it holds.
	ctx, cancel := context.WithCancel(f.ctx)
	cancel()
	if hold, _, err := scan(ctx, space, "fine", nil); !hold || err == nil {
		t.Errorf("an ended scan: held %v, %v", hold, err)
	}
}

// The finding stays inside: the model hears "recorded", and the asker sees that a person looks at it, no more.
func TestScanHoldsTheAnswer(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	scan := inquiries.NewScan(f.s)
	f.scanWith = scan
	f.configure(space, nil)
	secret := "gh" + "p_" + strings.Repeat("a1B2", 9)
	ref := f.start(f.ask(alice, "k").ID)
	must(t, f.answers(ref.RunID, "It is "+secret))
	must(t, f.svc.Finish(f.ctx, ref, inquiries.RunCompleted))
	in := f.get(ref.InquiryID)
	if in.State != inquiries.AwaitingReview || in.Answer != "" || f.column("SELECT scan_result FROM inquiries") != "token" {
		t.Errorf("%+v", in)
	}
	ref = f.start(f.ask(alice, "k2").ID)
	must(t, f.answers(ref.RunID, "It is a library."))
	must(t, f.svc.Finish(f.ctx, ref, inquiries.RunCompleted))
	if in := f.get(ref.InquiryID); in.State != inquiries.Answered {
		t.Errorf("a harmless answer: %+v", in)
	}
}

// SM-INQ-014: a character that shows nothing holds the answer, whichever it is and however it is written. An emoji's own
// selector and joiner don't.
func TestScanHoldsHiddenCharacters(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	scan := inquiries.NewScan(f.s)
	for _, text := range []string{
		"a\U0000fe00b", "a\U0000fe0fb", "\U0000263a\U0000fe0f\U0000fe0f", "1\U0000fe0f", "a\U000e0100", "a\U000e01ef", "a\U000e0041",
		"a\U0000034fb", "a\U00003164b", "a\U0000115fb", "a\U00001160b", "a\U0000ffa0b", "a\U00002800b", "a\U0000200bb", "a\U0000200db",
		"\U0001f469\U0000200db", "a\U000000adb", "a\U0000202eb", "a\U0000180bb", "a\U000017b4b", "a&#xfe01;b", "a&#x2800;b", "a&ZeroWidthSpace;b",
	} {
		hold, found, err := scan(f.ctx, space, text, nil)
		if err != nil || !hold || found != "hidden_characters" {
			t.Errorf("%+q: %v, %q, %v", text, hold, found, err)
		}
	}
	for _, text := range []string{
		"done \U00002714\U0000fe0f", "love \U00002764\U0000fe0f", "\U000000a9\U0000fe0f", "1\U0000fe0f\U000020e3",
		"\U0001f469\U0000200d\U0001f4bb", "\U0001f469\U0001f3fd\U0000200d\U0001f4bb", "\U0001f3f3\U0000fe0f\U0000200d\U0001f308",
		"caf\U000000e9, na\U000000efve, \U000065e5\U0000672c\U00008a9e", "a\tb\r\nc",
	} {
		if hold, found, err := scan(f.ctx, space, text, nil); err != nil || hold {
			t.Errorf("%+q: held for %q, %v", text, found, err)
		}
	}
}
