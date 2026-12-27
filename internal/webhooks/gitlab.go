package webhooks

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/events"
	"github.com/aurimasniekis/go-spaceman/internal/obs/metrics"
	"github.com/aurimasniekis/go-spaceman/internal/webhooks/gitlab"
)

// The headers of a GitLab webhook request (docs/contracts/gitlab-webhooks.md).
const (
	headerID          = "webhook-id"
	headerTimestamp   = "webhook-timestamp"
	headerSignature   = "webhook-signature"
	headerToken       = "X-Gitlab-Token" //nolint:gosec // G101: a header name, not a credential
	headerIdempotency = "Idempotency-Key"
	headerEvent       = "X-Gitlab-Event"
)

const (
	// maxClockSkew is how far the signed time may be off, either way.
	maxClockSkew = 5 * time.Minute
	// maxSignatureHeader bounds the signature header, and so the signatures one request has compared.
	maxSignatureHeader = 4 << 10
)

var (
	reMessageID = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
	reTimestamp = regexp.MustCompile(`^[0-9]{1,12}$`)
)

// proof is what the headers of a request offer as its authentication. It holds no secret of the source, and of the token
// only a hash.
type proof struct {
	mode string
	// Signing mode: what is signed before the body, and the signatures of version 1.
	signed     []byte
	signatures [][]byte
	// Secret-token mode.
	token [sha256.Size]byte

	// current is the fingerprint of the source's current secret as the last check read it, and byCurrent whether that
	// secret, not a previous one in its overlap, verified the request.
	current   secretID
	byCurrent bool

	// id is the message ID of the headers; its kind is empty when there is none. badID marks one of a wrong form.
	id    events.WebhookMessageID
	badID bool
	event string
}

// matches is the callback for events.Service.MatchWebhookSecret. A key of another mode never matches, so neither mode
// stands in for the other. Comparisons take the same time wherever the values differ.
func (p *proof) matches(body []byte) func(mode string, key []byte) bool {
	return func(mode string, key []byte) bool {
		if mode != p.mode || len(key) == 0 {
			return false
		}
		switch mode {
		case events.WebhookSigning:
			mac := hmac.New(sha256.New, key)
			mac.Write(p.signed)
			mac.Write(body)
			want := mac.Sum(nil)
			ok := 0
			for _, s := range p.signatures {
				ok |= subtle.ConstantTimeCompare(want, s)
			}
			return ok == 1
		case events.WebhookSecretToken:
			// The hashes have one length, so the comparison does not tell the token's either.
			want := sha256.Sum256(key)
			return subtle.ConstantTimeCompare(want[:], p.token[:]) == 1
		}
		return false
	}
}

// messageID identifies the message: by its header, else by a hash over the source, the event header and the body.
func (p *proof) messageID(sourceID string, body []byte) events.WebhookMessageID {
	if p.id.Kind != "" {
		return p.id
	}
	sum := sha256.New()
	// A header value cannot hold a zero byte, so the three parts cannot run into each other.
	sum.Write([]byte(sourceID + "\x00" + p.event + "\x00"))
	sum.Write(body)
	return events.WebhookMessageID{Kind: events.WebhookIDBodyHash, Hash: sum.Sum(nil)}
}

type gitlabSender struct{}

func (gitlabSender) normalise(body []byte, ep *events.WebhookEndpoint) (*gitlab.Event, error) {
	return gitlab.Normalise(body, gitlab.Options{SourceKey: ep.SourceKey, Address: ep.GitLabURL})
}

func (gitlabSender) proof(h http.Header, mode string, now time.Time) (*proof, metrics.WebhookResult) {
	switch mode {
	case events.WebhookSigning:
		return signatureProof(h, now)
	case events.WebhookSecretToken:
		return tokenProof(h)
	}
	return nil, metrics.WebhookBadHeaders
}

// one returns the value of a header that is sent exactly once.
func one(h http.Header, name string) (string, bool) {
	v := h.Values(name)
	if len(v) != 1 {
		return "", false
	}
	return v[0], true
}

// signatureProof reads the signed headers. A secret token in the same request is not looked at.
func signatureProof(h http.Header, now time.Time) (*proof, metrics.WebhookResult) {
	id, okID := one(h, headerID)
	timestamp, okTime := one(h, headerTimestamp)
	signature, okSignature := one(h, headerSignature)
	if !okID || !okTime || !okSignature || !reTimestamp.MatchString(timestamp) || len(signature) > maxSignatureHeader {
		return nil, metrics.WebhookBadHeaders
	}
	if !reMessageID.MatchString(id) {
		return nil, metrics.WebhookBadMessageID
	}
	p := &proof{mode: events.WebhookSigning, signed: []byte(id + "." + timestamp + "."),
		id: events.WebhookMessageID{Kind: events.WebhookIDHeader, Value: id}}
	// Signatures of other versions are skipped: a sender may add one before a receiver knows it.
	for _, s := range strings.Fields(signature) {
		if enc, ok := strings.CutPrefix(s, "v1,"); ok {
			if sum, err := base64.StdEncoding.DecodeString(enc); err == nil && len(sum) == sha256.Size {
				p.signatures = append(p.signatures, sum)
			}
		}
	}
	if len(p.signatures) == 0 {
		return nil, metrics.WebhookBadHeaders
	}
	seconds, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return nil, metrics.WebhookBadHeaders
	}
	if off := now.Sub(time.Unix(seconds, 0)); off > maxClockSkew || off < -maxClockSkew {
		return nil, metrics.WebhookBadTimestamp
	}
	return p, ""
}

// tokenProof reads the secret token and the message ID. A signature in the same request is not looked at.
func tokenProof(h http.Header) (*proof, metrics.WebhookResult) {
	token, ok := one(h, headerToken)
	if !ok {
		return nil, metrics.WebhookBadHeaders
	}
	p := &proof{mode: events.WebhookSecretToken, token: sha256.Sum256([]byte(token)), event: h.Get(headerEvent)}
	for _, c := range []struct{ header, kind string }{{headerID, events.WebhookIDHeader}, {headerIdempotency, events.WebhookIDIdempotency}} {
		if len(h.Values(c.header)) == 0 {
			continue
		}
		// A header that is there decides: a malformed one is refused, not replaced by the next rule.
		id, ok := one(h, c.header)
		p.id, p.badID = events.WebhookMessageID{Kind: c.kind, Value: id}, !ok || !reMessageID.MatchString(id)
		break
	}
	return p, ""
}
