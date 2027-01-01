package attachments

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

func confirmed() error { return nil }

func (f *fx) openURL(t *testing.T, g UploadGrant) (*UploadGrant, string) {
	t.Helper()
	if g.SpaceID == "" {
		g.SpaceID = "spc_a"
	}
	if g.TokenID == "" {
		g.TokenID = "atk_1"
	}
	g.UserID = actor.ID
	out, secret, err := f.svc.OpenUploadURL(f.ctx, actor, g)
	if err != nil {
		t.Fatal(err)
	}
	return out, secret
}

func (f *fx) exec(t *testing.T, q string) {
	t.Helper()
	if err := f.s.W().TxNamed(f.ctx, "test.exec", func(tx *store.Tx) error {
		_, err := tx.SQL.ExecContext(f.ctx, q)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func (f *fx) count(t *testing.T, q string, args ...any) (n int) {
	t.Helper()
	if err := f.s.ReadDB().QueryRowContext(f.ctx, q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// ADR-0134: an upload URL is found by its ID and secret only, records what it is for, and the stored row does not hold the
// secret. The file it uploads belongs to the user and token it was opened with.
func TestUploadURL(t *testing.T) {
	f := newFx(t, Options{})
	body := []byte("a,b\n1,2\n")
	g, secret := f.openURL(t, UploadGrant{Name: "../dir/re'port.csv", Size: int64(len(body)), ContentType: "text/csv"})
	if g.Name != "re'port.csv" || !g.ExpiresAt.Equal(f.clk.Now().Add(UploadURLTTL)) || !strings.HasPrefix(secret, UploadSecretPrefix) {
		t.Fatalf("opened %+v", g)
	}
	if n := f.count(t, "SELECT count(*) FROM attachment_uploads WHERE instr(secret_hash, CAST(? AS BLOB)) > 0 OR instr(id || name || channel, ?) > 0", secret, secret); n != 0 {
		t.Fatal("the secret is stored")
	}
	if n := f.count(t, "SELECT count(*) FROM audit_events WHERE action = 'attachment.upload_url_created' AND instr(details_json, ?) = 0", secret); n != 1 {
		t.Fatalf("%d audit events without the secret", n)
	}
	other, _ := f.openURL(t, UploadGrant{Name: "x", Size: 1})
	for why, c := range map[string][2]string{
		"another URL's ID": {other.ID, secret}, "no ID": {"", secret}, "no secret": {g.ID, ""}, "the ID as secret": {g.ID, g.ID},
		"a wrong secret": {g.ID, UploadSecretPrefix + strings.Repeat("A", 43)}, "another prefix": {g.ID, "spaceman_at_" + strings.TrimPrefix(secret, UploadSecretPrefix)},
	} {
		if _, err := f.svc.FindUploadURL(f.ctx, c[0], c[1]); !errors.Is(err, ErrUploadURL) {
			t.Errorf("%s: %v", why, err)
		}
	}
	found, err := f.svc.FindUploadURL(f.ctx, g.ID, secret)
	if err != nil || *found != *g {
		t.Fatalf("found %+v %v, want %+v", found, err, g)
	}
	a, err := f.svc.UploadWithURL(f.ctx, actor, found, bytes.NewReader(body), confirmed)
	if err != nil {
		t.Fatal(err)
	}
	if a.Name != g.Name || a.MIME != "text/csv; charset=utf-8" || a.UploadedBy != actor.ID {
		t.Fatalf("uploaded %+v", a)
	}
	if err := CheckOwn(f.ctx, f.s.R(), "spc_a", actor.ID, "atk_1", false, []string{a.ID}); err != nil {
		t.Fatalf("not the token's own: %v", err)
	}
	if err := CheckOwn(f.ctx, f.s.R(), "spc_a", actor.ID, "atk_2", false, []string{a.ID}); err == nil {
		t.Fatal("another token's own")
	}
	if _, err := f.svc.FindUploadURL(f.ctx, g.ID, secret); !errors.Is(err, ErrUploadURL) {
		t.Fatalf("found after its use: %v", err)
	}
	if _, err := f.svc.UploadWithURL(f.ctx, actor, found, bytes.NewReader(body), confirmed); !errors.Is(err, ErrUploadURL) {
		t.Fatalf("used twice: %v", err)
	}
}

// Whatever goes wrong once the upload began, the URL is used up and nothing is recorded.
func TestUploadURLFailedUploadUsesItUp(t *testing.T) {
	f := newFx(t, Options{})
	for why, c := range map[string]struct {
		body    io.Reader
		sha     string
		confirm func() error
	}{
		"broken off":      {body: io.MultiReader(strings.NewReader("ab"), iotest.ErrReader(io.ErrUnexpectedEOF))},
		"too short":       {body: strings.NewReader("abc")},
		"too long":        {body: strings.NewReader("abcde")},
		"another content": {body: strings.NewReader("abcd"), sha: strings.Repeat("0", 64)},
		"not allowed now": {body: strings.NewReader("abcd"), confirm: func() error { return apperr.New(apperr.CodeForbidden, "no") }},
	} {
		g, secret := f.openURL(t, UploadGrant{Name: "x", Size: 4, SHA256: c.sha, TokenID: "atk_" + strings.ReplaceAll(why, " ", "_")})
		if c.confirm == nil {
			c.confirm = confirmed
		}
		if _, err := f.svc.UploadWithURL(f.ctx, actor, g, c.body, c.confirm); err == nil {
			t.Errorf("%s: accepted", why)
		}
		if _, err := f.svc.FindUploadURL(f.ctx, g.ID, secret); !errors.Is(err, ErrUploadURL) {
			t.Errorf("%s: the URL still works: %v", why, err)
		}
	}
	if n := f.count(t, "SELECT count(*) FROM attachments"); n != 0 {
		t.Fatalf("%d attachments", n)
	}
	// A SHA-256 in capitals is the same one.
	g, _ := f.openURL(t, UploadGrant{Name: "x", Size: 4, SHA256: "88D4266FD4E6338D13B845FCF289579D209C897823B9217DA3E161936F031589"})
	if _, err := f.svc.UploadWithURL(f.ctx, actor, g, strings.NewReader("abcd"), confirmed); err != nil {
		t.Fatal(err)
	}
}

func TestUploadURLParallel(t *testing.T) {
	f := newFx(t, Options{})
	g, _ := f.openURL(t, UploadGrant{Name: "x", Size: 4})
	var ok atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			_, err := f.svc.UploadWithURL(f.ctx, actor, g, strings.NewReader("abcd"), confirmed)
			if err == nil {
				ok.Add(1)
			} else if !errors.Is(err, ErrUploadURL) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := f.count(t, "SELECT count(*) FROM attachments"); ok.Load() != 1 || n != 1 {
		t.Fatalf("%d uploads succeeded, %d attachments", ok.Load(), n)
	}
}

// An expired URL is unusable at once, also between finding and using it, and the clean-up removes it; a token has at most
// MaxOpenUploadURLs open; a purged space takes its URLs along; what can't be uploaded anyway gets no URL.
func TestUploadURLExpiryAndLimits(t *testing.T) {
	f := newFx(t, Options{MaxBytes: 100, QuotaBytes: 150})
	g, secret := f.openURL(t, UploadGrant{Name: "x", Size: 4})
	for range MaxOpenUploadURLs - 1 {
		f.openURL(t, UploadGrant{Name: "x", Size: 4})
	}
	open := func(g UploadGrant) error {
		_, _, err := f.svc.OpenUploadURL(f.ctx, actor, g)
		return err
	}
	if err := open(UploadGrant{SpaceID: "spc_b", UserID: actor.ID, TokenID: "atk_1", Name: "x", Size: 4}); code(err) != "rate_limited" {
		t.Fatalf("over the limit: %v", err)
	}
	_, purged := f.openURL(t, UploadGrant{SpaceID: "spc_b", TokenID: "atk_2", Name: "x", Size: 4})
	f.clk.Advance(UploadURLTTL - time.Second)
	if _, err := f.svc.FindUploadURL(f.ctx, g.ID, secret); err != nil {
		t.Fatal(err)
	}
	f.exec(t, "DELETE FROM spaces WHERE id = 'spc_b'")
	if n := f.count(t, "SELECT count(*) FROM attachment_uploads WHERE space_id = 'spc_b'"); n != 0 || purged == "" {
		t.Fatalf("%d URLs of a purged space", n)
	}
	f.clk.Advance(time.Second)
	if _, err := f.svc.FindUploadURL(f.ctx, g.ID, secret); !errors.Is(err, ErrUploadURL) {
		t.Fatalf("expired: %v", err)
	}
	if _, err := f.svc.UploadWithURL(f.ctx, actor, g, strings.NewReader("abcd"), confirmed); !errors.Is(err, ErrUploadURL) {
		t.Fatalf("used when expired: %v", err)
	}
	fresh, _ := f.openURL(t, UploadGrant{Name: "x", Size: 4}) // the expired ones don't count
	if _, _, err := f.svc.GC(f.ctx); err != nil {
		t.Fatal(err)
	}
	if n := f.count(t, "SELECT count(*) FROM attachment_uploads"); n != 1 || f.count(t, "SELECT count(*) FROM attachment_uploads WHERE id = ?", fresh.ID) != 1 {
		t.Fatalf("%d URLs after the clean-up, want the open one", n)
	}

	if err := open(UploadGrant{SpaceID: "spc_a", UserID: actor.ID, TokenID: "atk_3", Name: "x", Size: 101}); code(err) != "validation_failed" {
		t.Fatalf("over the size limit: %v", err)
	}
	if err := open(UploadGrant{SpaceID: "spc_a", UserID: actor.ID, Name: "x", Size: 1}); code(err) != "forbidden" {
		t.Fatalf("without a token: %v", err)
	}
	f.exec(t, "UPDATE spaces SET state = 'archived' WHERE id = 'spc_a'")
	if err := open(UploadGrant{SpaceID: "spc_a", UserID: actor.ID, TokenID: "atk_3", Name: "x", Size: 1}); code(err) != "precondition_failed" {
		t.Fatalf("archived space: %v", err)
	}
}
