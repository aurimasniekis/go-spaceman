// Package webhooks is central's public endpoint for webhook sources (ADR-0129 decisions 3 to 6, SM-EVT-023, SM-EVT-024):
// POST /webhooks/gitlab/<hook id>, reachable from the internet without a sign-in. It authenticates a request, bounds what
// one may cost before and after that, normalises the body and hands the event to the durable intake
// (events.Service.AcceptWebhook). It answers 200 only once the event is committed.
package webhooks

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/netip"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/events"
	"github.com/aurimasniekis/go-spaceman/internal/httpguard"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/obs/metrics"
	"github.com/aurimasniekis/go-spaceman/internal/webhooks/gitlab"
)

// Path is the route prefix; the full path is Path + the hook ID. Central serves it on the main host, outside the API
// handler, and never on the Mini App host.
const Path = gitlab.EndpointPath

// MaxBodyBytes bounds one request body.
const MaxBodyBytes = 4 << 20

const (
	// readTimeout bounds reading one body, on the real clock; bodyWait and provenBodyWait waiting for a slot to read it,
	// and normaliseWait waiting for its turn to be normalised. GitLab waits 10 s for an answer, so a sender that has
	// proven itself may wait most of that, which leaves 4 s to read, normalise and store.
	readTimeout    = 10 * time.Second
	bodyWait       = 2 * time.Second
	provenBodyWait = 6 * time.Second
	normaliseWait  = 5 * time.Second
	// storeTimeout bounds normalising and storing a verified event. It does not end with the request: an event GitLab
	// stopped waiting for is stored all the same, and a resend of it is a repeat.
	storeTimeout = 20 * time.Second
	// touchEvery is how often a source's last event is updated by events that are not stored.
	touchEvery = time.Minute
)

// reHookID is 16 random bytes as unpadded base64url.
var reHookID = regexp.MustCompile(`^[A-Za-z0-9_-]{22}$`)

// IsPath reports whether a request path belongs to the endpoint, also when it is not clean or lacks the hook ID. Such a
// request must reach the Handler and not a ServeMux, which answers it with a redirect: GitLab counts that as success, so
// every event would be lost unnoticed.
// The same holds for a path that starts with the prefix and leads out of it (Path + "../.."): a proxy that lets the prefix
// through without sign-in must reach nothing else that way.
func IsPath(p string) bool {
	return strings.HasPrefix(p, Path) || strings.HasPrefix(path.Clean("/"+p)+"/", Path)
}

// Intake is the part of events.Service the endpoint uses.
type Intake interface {
	WebhookEndpoint(ctx context.Context, hookID string) (*events.WebhookEndpoint, error)
	MatchWebhookSecret(ctx context.Context, id string, match func(mode string, key []byte) bool) (bool, error)
	TouchWebhookSource(ctx context.Context, sourceID string) error
	AcceptWebhook(ctx context.Context, sourceID string, id events.WebhookMessageID, ev *gitlab.Event) (events.AcceptedWebhook, error)
}

// sender is what differs between senders of webhooks (ADR-0129 decision 12): how a request proves itself and what its body
// means. GitLab is the only one.
type sender interface {
	// proof reads the headers that authenticate a request to a source of the mode. A result other than "" refuses it.
	proof(h http.Header, mode string, now time.Time) (*proof, metrics.WebhookResult)
	normalise(body []byte, ep *events.WebhookEndpoint) (*gitlab.Event, error)
}

// Options configure a Handler.
type Options struct {
	// TrustedProxies may set X-Forwarded-For; other peers' headers are ignored (central's http.trusted_proxies).
	TrustedProxies []netip.Prefix
	Clock          clock.Clock
	Metrics        *metrics.Metrics
	Log            *slog.Logger
}

// Handler serves POST Path<hook ID>. The checks run in this order, and a refusal ends the request before anything later
// happens:
//
//  1. the hook ID names an enabled source;
//  2. method, content type and the source's allowed addresses;
//  3. the headers that authenticate; in secret-token mode also the token itself;
//  4. the declared length (413) and a body slot (503), then the body: at most MaxBodyBytes within readTimeout;
//  5. the signature, or again the token;
//  6. the source's accepted requests per minute (429);
//  7. normalising, a few bodies at a time, before the write transaction;
//  8. the commit, then 200.
//
// Every refusal is the same empty 404, except 413, 429 and 503, which only the hook ID of an active source can produce, and
// closes the connection. The reason is counted for the metrics and for Results. It is never in the answer or the log.
type Handler struct {
	intake  Intake
	sender  sender
	trusted []netip.Prefix
	clock   clock.Clock
	metrics *metrics.Metrics
	log     *slog.Logger

	sources     *sources
	bodies      *bodySlots
	normalisers *normalisers
	// The constants of these names; changed by tests only.
	readTimeout, bodyWait, provenBodyWait, normaliseWait time.Duration
}

// New returns the handler of the endpoint.
func New(intake Intake, o Options) *Handler {
	if o.Clock == nil {
		o.Clock = clock.System{}
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	return &Handler{intake: intake, sender: gitlabSender{}, trusted: o.TrustedProxies, clock: o.Clock, metrics: o.Metrics, log: o.Log,
		sources: newSources(), bodies: newBodySlots(), normalisers: newNormalisers(), readTimeout: readTimeout, bodyWait: bodyWait,
		provenBodyWait: provenBodyWait, normaliseWait: normaliseWait}
}

// Results returns what became of the source's requests since central started, by result. It says why requests were refused,
// so it is for installation administrators only.
func (h *Handler) Results(sourceID string) map[metrics.WebhookResult]ResultCount {
	return h.sources.results(sourceID)
}

// Failing returns the sources whose latest requests since central started were all refused or failed, the latest within
// failingFor, with the first of them, for the administrators' notice.
func (h *Handler) Failing() map[string]time.Time { return h.sources.allFailing(h.clock.Now()) }

// outcome is how a request ends.
type outcome struct {
	status int
	result metrics.WebhookResult
	// failed marks a request that was not verified: it counts towards the failed-attempt limit.
	failed bool
}

func failed(r metrics.WebhookResult) *outcome { return &outcome{http.StatusNotFound, r, true} }

// ServeHTTP implements http.Handler.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	hook, ok := strings.CutPrefix(r.URL.Path, Path)
	if !ok || !reHookID.MatchString(hook) {
		h.unknown(w, r, metrics.WebhookUnknown)
		return
	}
	ep, err := h.intake.WebhookEndpoint(r.Context(), hook)
	if apperr.CodeOf(err) == apperr.CodeNotFound {
		h.unknown(w, r, metrics.WebhookUnknown)
		return
	} else if err != nil {
		// Whether the source exists is not known, so the answer must not tell.
		h.log.Warn("webhook: reading a source failed", obs.Err(err))
		h.unknown(w, r, metrics.WebhookError)
		return
	}
	o := &outcome{status: http.StatusNotFound, result: metrics.WebhookInactive}
	if ep.Active {
		from := client(httpguard.ClientIP(r, h.trusted))
		o = h.serve(w, r, ep, from)
		// The limit changes the answer of requests that fail, and nothing for one that verifies.
		// The clock is read here: serving can take longer than a window, during which others have been counted.
		if o.failed && h.sources.fail(ep.SourceID, from, h.clock.Now()) {
			o.status = http.StatusTooManyRequests
		}
	} else {
		h.sources.forget(ep.SourceID) // a disabled source keeps nobody as proven
	}
	h.sources.count(ep.SourceID, o.result, h.clock.Now())
	h.metrics.WebhookRequest(o.result)
	respond(w, r, o.status)
}

// unknown refuses a request that no known source is charged for.
func (h *Handler) unknown(w http.ResponseWriter, r *http.Request, result metrics.WebhookResult) {
	h.metrics.WebhookRequest(result)
	respond(w, r, http.StatusNotFound)
}

// respond writes an answer without a body. A refusal closes the connection, and does not wait for a body that was not
// read: net/http would otherwise drain up to 256 KiB of it, for a client that may never send it.
func respond(w http.ResponseWriter, r *http.Request, status int) {
	if status == http.StatusOK {
		w.WriteHeader(status)
		return
	}
	w.Header().Set("Connection", "close")
	w.WriteHeader(status)
	if r.ProtoMajor == 1 { // on HTTP/2 this would reset the stream, and nothing is drained
		_ = http.NewResponseController(w).SetReadDeadline(time.Now())
	}
}

func (h *Handler) serve(w http.ResponseWriter, r *http.Request, ep *events.WebhookEndpoint, from address) *outcome {
	if r.Method != http.MethodPost {
		return failed(metrics.WebhookBadMethod)
	}
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		return failed(metrics.WebhookBadType)
	}
	if !from.allowed(ep.AllowedAddresses) {
		return failed(metrics.WebhookBadAddress)
	}
	p, bad := h.sender.proof(r.Header, ep.AuthMode, h.clock.Now())
	if bad != "" {
		return failed(bad)
	}
	// Without a signature the headers say everything, so the body of a request that fails is never read.
	signed := ep.AuthMode == events.WebhookSigning
	if !signed {
		if o := h.verify(r.Context(), ep, p, nil); o != nil {
			return o
		}
		if p.badID {
			return &outcome{http.StatusNotFound, metrics.WebhookBadMessageID, false}
		}
	}
	// Not a failed attempt: it took no slot, and GitLab itself sends bodies of up to 25 MB.
	if r.ContentLength > MaxBodyBytes {
		return &outcome{http.StatusRequestEntityTooLarge, metrics.WebhookTooLarge, false}
	}
	// The slot is kept until the request is answered, so it bounds the bodies in memory too.
	release, ok := h.bodySlot(r.Context(), ep, from, signed)
	if !ok {
		return &outcome{http.StatusServiceUnavailable, metrics.WebhookBusy, false}
	}
	defer release()
	body, err := h.readBody(w, r)
	if err != nil {
		// In signing mode a request that took a slot and proved nothing is a failed attempt, whatever went wrong.
		if tooLarge := (*http.MaxBytesError)(nil); errors.As(err, &tooLarge) {
			return &outcome{http.StatusRequestEntityTooLarge, metrics.WebhookTooLarge, signed}
		}
		if signed {
			return failed(metrics.WebhookBadRead)
		}
		return &outcome{http.StatusServiceUnavailable, metrics.WebhookBadRead, false}
	}
	// In secret-token mode for the second time: the secret may have been dropped while the body arrived.
	if o := h.verify(r.Context(), ep, p, body); o != nil {
		return o
	}
	if !h.sources.accept(ep.SourceID, h.clock.Now()) {
		return &outcome{http.StatusTooManyRequests, metrics.WebhookRateLimited, false}
	}
	// Only signing mode asks who has proven itself. After the accepted limit, which so bounds the messages remembered.
	if signed {
		h.sources.prove(ep.SourceID, from, p.secret, p.id.Value, h.clock.Now())
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), storeTimeout)
	defer cancel()
	return h.store(ctx, ep, p, body)
}

// bodySlot takes a slot to read the body in. A stalled body keeps one for readTimeout, and in signing mode anyone who
// knows the hook ID can send such requests. So once an address has sent the source a verified request, the source's own
// slot is for such addresses only, as long as the secret that proved them is accepted, and they may wait longer for any. In
// secret-token mode the token is already checked, so every request here is from the sender.
func (h *Handler) bodySlot(ctx context.Context, ep *events.WebhookEndpoint, from address, signed bool) (release func(), ok bool) {
	// The secrets or the mode may have changed since the addresses proved themselves.
	if h.sources.any(ep.SourceID) {
		h.useAcceptedSecrets(ctx, ep.SourceID)
	}
	mayOwn := func() bool {
		proven, some := h.sources.standing(ep.SourceID, from)
		return !signed || proven || !some
	}
	proven, _ := h.sources.standing(ep.SourceID, from)
	proven = proven || !signed
	wait := h.bodyWait
	if proven {
		wait = h.provenBodyWait
	}
	return h.bodies.acquire(ctx, wait, slotRequest{source: ep.SourceID, from: from, proven: proven, mayOwn: mayOwn,
		failing: func() bool { return signed && h.sources.failing(ep.SourceID, from, h.clock.Now()) }})
}

// useAcceptedSecrets reads which secrets are accepted now, without checking a request against one. A failure to read them
// is left to the verification that follows.
func (h *Handler) useAcceptedSecrets(ctx context.Context, sourceID string) {
	reading := h.sources.reading(sourceID)
	var accepted [2]secretID // the current one and the previous one
	n := 0
	_, err := h.intake.MatchWebhookSecret(ctx, sourceID, func(mode string, key []byte) bool {
		if n < len(accepted) {
			accepted[n] = fingerprint(mode, key)
			n++
		}
		return false // so that the next one is offered too
	})
	if err == nil {
		h.sources.use(sourceID, reading, accepted[0], accepted[1])
	}
}

// verify checks the request against the source's secrets; nil means it is authentic.
func (h *Handler) verify(ctx context.Context, ep *events.WebhookEndpoint, p *proof, body []byte) *outcome {
	match := p.matches(body)
	ok, err := h.intake.MatchWebhookSecret(ctx, ep.SourceID, func(mode string, key []byte) bool {
		if !match(mode, key) {
			return false
		}
		p.secret = fingerprint(mode, key)
		return true
	})
	switch {
	case apperr.CodeOf(err) == apperr.CodeNotFound: // deleted meanwhile
		return &outcome{http.StatusNotFound, metrics.WebhookInactive, false}
	case err != nil:
		return h.failure(ep, "verifying a request", err)
	case !ok:
		return failed(metrics.WebhookBadCredentials)
	}
	return nil
}

func (h *Handler) failure(ep *events.WebhookEndpoint, doing string, err error) *outcome {
	h.log.Warn("webhook: "+doing+" failed", slog.String("source_id", ep.SourceID), obs.Err(err))
	return &outcome{http.StatusServiceUnavailable, metrics.WebhookError, false}
}

func (h *Handler) readBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(h.readTimeout)) // real time: it is for the network connection
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBodyBytes))
	if err == nil {
		_ = rc.SetReadDeadline(time.Time{})
	}
	return body, err
}

// store normalises and stores the body of a verified request.
func (h *Handler) store(ctx context.Context, ep *events.WebhookEndpoint, p *proof, body []byte) *outcome {
	release, ok := h.normalisers.acquire(ctx, h.normaliseWait, ep.SourceID)
	if !ok {
		return &outcome{http.StatusServiceUnavailable, metrics.WebhookBusy, false}
	}
	ev, err := func() (*gitlab.Event, error) {
		defer release()
		return h.sender.normalise(body, ep)
	}()
	switch {
	case errors.Is(err, gitlab.ErrUnsupported):
		return h.ignored(ctx, ep, metrics.WebhookUnsupported)
	case errors.Is(err, gitlab.ErrNoProject):
		return h.ignored(ctx, ep, metrics.WebhookNoProject)
	case errors.Is(err, gitlab.ErrInvalid):
		return &outcome{http.StatusNotFound, metrics.WebhookBadBody, false}
	case err != nil:
		return h.failure(ep, "normalising an event", err)
	}
	accepted, err := h.intake.AcceptWebhook(ctx, ep.SourceID, p.messageID(ep.SourceID, body), ev)
	switch {
	case errors.Is(err, events.ErrWebhookInactive):
		return &outcome{http.StatusNotFound, metrics.WebhookInactive, false}
	case errors.Is(err, events.ErrWebhookStoreFull):
		return &outcome{http.StatusServiceUnavailable, metrics.WebhookStoreFull, false}
	case err != nil:
		return h.failure(ep, "storing an event", err)
	case accepted.Repeat:
		return &outcome{http.StatusOK, metrics.WebhookRepeat, false}
	}
	return &outcome{http.StatusOK, metrics.WebhookStored, false}
}

// ignored answers an authentic event that is not delivered: it is only counted, and shows that the source works.
func (h *Handler) ignored(ctx context.Context, ep *events.WebhookEndpoint, result metrics.WebhookResult) *outcome {
	if h.clock.Now().Sub(ep.LastEventAt) >= touchEvery {
		if err := h.intake.TouchWebhookSource(ctx, ep.SourceID); err != nil {
			h.log.Warn("webhook: recording a source's last event failed", slog.String("source_id", ep.SourceID), obs.Err(err))
		}
	}
	return &outcome{http.StatusOK, result, false}
}
