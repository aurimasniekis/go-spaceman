package webhooks

import (
	"context"
	"crypto/sha256"
	"maps"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/obs/metrics"
)

// The limits of ADR-0129 decision 4. All are in memory and start anew with central.
const (
	// maxFailures is how many failed requests a minute one address may send to one source before they get 429.
	maxFailures = 30
	// maxAccepted is how many verified requests a minute one source may send.
	maxAccepted = 3000
	// maxFailingClients bounds the addresses one source remembers. Beyond it a new one counts as failing.
	maxFailingClients = 1000
	// maxProvenClients bounds the addresses one source remembers as having sent a verified request. Beyond it the one
	// longest without such a request is forgotten.
	maxProvenClients = 1000
	// maxWaitingStrangers and maxWaitingProven bound the requests of one source that wait for a body slot, from unproven
	// and from proven addresses. They are apart, so that strangers cannot fill the queue of the source's sender.
	maxWaitingStrangers = 100
	maxWaitingProven    = 500

	// Besides a slot of its own, every source shares sharedSlots, at most sharedPerSource of them for one source and
	// sharedPerClient for one address.
	sharedSlots     = 8
	sharedPerSource = 2
	sharedPerClient = 4

	// maxNormalising is how many bodies are normalised at once, each of another source. The worst body of MaxBodyBytes
	// takes about 0.8 s and allocates 264 MiB.
	maxNormalising = 2

	limitWindow = time.Minute
)

// address is where a request comes from: ip as it is, and the key its limits are kept under. One client can use a whole
// IPv6 /64, so that is one key.
type address struct{ ip, key netip.Addr }

func client(ip netip.Addr) address {
	a := address{ip: ip, key: ip}
	if ip.Is6() {
		if p, err := ip.WithZone("").Prefix(64); err == nil {
			a.key = p.Addr()
		}
	}
	return a
}

func (a address) allowed(list []netip.Prefix) bool {
	return len(list) == 0 || slices.ContainsFunc(list, func(p netip.Prefix) bool { return p.Contains(a.ip) })
}

// window counts within one minute from its first event.
type window struct {
	start time.Time
	n     int
}

// current reports whether now is in the window. A time shortly before its start counts as in it: requests that run side
// by side read the clock in one order and may be counted in another, and that must not restart a window.
func (w *window) current(now time.Time) bool {
	d := now.Sub(w.start)
	return d < limitWindow && d > -limitWindow
}

func (w *window) add(now time.Time) int {
	if !w.current(now) {
		*w = window{start: now}
	}
	w.n++
	return w.n
}

// ResultCount is how often a result occurred since central started, and when last.
type ResultCount struct {
	Count int64
	Last  time.Time
}

// secretID tells a source's secrets apart without holding them.
type secretID [sha256.Size]byte

func fingerprint(mode string, key []byte) secretID {
	h := sha256.New()
	h.Write([]byte(mode + "\x00"))
	h.Write(key)
	return secretID(h.Sum(nil))
}

// proof of an address: when it last sent a verified request, and which secret verified it.
type addressProof struct {
	at     time.Time
	secret secretID
}

type source struct {
	// current and previous are the secrets the source accepted when last read; previous is zero outside a rotation's
	// overlap. changes counts what made them out of date, so that an older read is not applied after a newer one.
	current, previous secretID
	changes           uint64
	// proven holds the addresses that have sent a verified request.
	proven map[netip.Addr]addressProof
	// provers holds the IDs of the messages that proved an address, until when they could be sent again, so that a repeat
	// proves nothing.
	provers      map[string]time.Time
	proversSwept time.Time

	failures map[netip.Addr]*window
	swept    time.Time
	accepted window
	results  map[metrics.WebhookResult]ResultCount
	// streak counts the failed requests since the last one that succeeded, streakSince is the first of them and streakLast
	// the latest.
	streak                  int
	streakSince, streakLast time.Time
}

// sources holds the counters of every known source. A request for an unknown hook ID never gets here.
type sources struct {
	mu sync.Mutex
	m  map[string]*source
}

func newSources() *sources { return &sources{m: map[string]*source{}} }

func (s *sources) get(id string) *source {
	src := s.m[id]
	if src == nil {
		src = &source{proven: map[netip.Addr]addressProof{}, provers: map[string]time.Time{}, failures: map[netip.Addr]*window{}, results: map[metrics.WebhookResult]ResultCount{}}
		s.m[id] = src
	}
	return src
}

// reading is called before the source's secrets are read, and returns what use needs to tell whether the read is still
// good.
func (s *sources) reading(id string) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.get(id).changes
}

// use notes the secrets the source accepts, the current one and during an overlap the previous one, and forgets the
// addresses proven by any other. A read that something newer has overtaken since reading is ignored: a request that read
// the secrets just before a rotation must not bring the old ones back.
func (s *sources) use(id string, reading uint64, current, previous secretID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	src := s.get(id)
	if src.changes != reading {
		return
	}
	if src.current != current || src.previous != previous {
		src.current, src.previous = current, previous
		src.changes++
	}
	maps.DeleteFunc(src.proven, func(_ netip.Addr, p addressProof) bool {
		return p.secret != current && p.secret != previous
	})
}

// forget drops the source's proven addresses.
func (s *sources) forget(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if src := s.m[id]; src != nil {
		clear(src.proven)
	}
}

// any reports whether an address is remembered as proven for the source.
func (s *sources) any(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	src := s.m[id]
	return src != nil && len(src.proven) > 0
}

// prove remembers that the address has sent the source the message, verified with the secret, for as long as the source
// accepts that secret. It does nothing when the message has proved an address before: a captured request that is sent again
// from many addresses must not push the sender's out.
func (s *sources) prove(id string, from address, secret secretID, message string, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	src := s.get(id)
	if until, ok := src.provers[message]; ok && !now.After(until) {
		return
	}
	// Also after the clock is set back, or nothing would be swept until it catches up.
	if d := now.Sub(src.proversSwept); d >= limitWindow || d <= -limitWindow {
		src.proversSwept = now
		maps.DeleteFunc(src.provers, func(_ string, until time.Time) bool { return now.After(until) })
	}
	// A signed time may be maxClockSkew ahead, and stays acceptable for as long again.
	src.provers[message] = now.Add(2 * maxClockSkew)
	// A secret that was not read yet is newer than what was, or about to be forgotten by the next read. Either way a read
	// under way may be older than this request's.
	if secret != src.current && secret != src.previous {
		src.changes++
	}
	old, known := src.proven[from.key]
	switch {
	case known && old.secret == src.current && secret == src.previous:
		// It stays proven as long as the newest secret it has used. A secret that is neither of the two read is newer.
		secret = old.secret
	case !known && len(src.proven) >= maxProvenClients && !src.makeRoom(secret):
		return
	}
	src.proven[from.key] = addressProof{at: now, secret: secret}
}

// makeRoom forgets one proven address for one that the secret proved, and reports whether it did. Addresses of a secret
// that is not the current one go first, the longest without a verified request first among equals. An address of the
// previous secret never takes the place of one of the current secret, so that its holder cannot push out a sender that
// uses the new one.
func (src *source) makeRoom(secret secretID) bool {
	var victim netip.Addr
	var worst addressProof
	for a, p := range src.proven {
		older := p.secret != src.current
		if !victim.IsValid() || older && worst.secret == src.current ||
			older == (worst.secret != src.current) && p.at.Before(worst.at) {
			victim, worst = a, p
		}
	}
	if worst.secret == src.current && secret != src.current && secret == src.previous {
		return false
	}
	delete(src.proven, victim)
	return true
}

// standing reports whether the address has sent the source a verified request, and whether any address has.
func (s *sources) standing(id string, from address) (proven, some bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	src := s.get(id)
	_, proven = src.proven[from.key]
	return proven, len(src.proven) > 0
}

// fail counts a failed request and reports whether the address is over its limit for the source.
func (s *sources) fail(id string, from address, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	src := s.get(id)
	w := src.failures[from.key]
	if w == nil {
		if len(src.failures) >= maxFailingClients && (now.Sub(src.swept) >= time.Second || now.Before(src.swept)) {
			src.swept = now
			maps.DeleteFunc(src.failures, func(_ netip.Addr, w *window) bool { return !w.current(now) })
		}
		if len(src.failures) >= maxFailingClients {
			return true
		}
		w = &window{}
		src.failures[from.key] = w
	}
	return w.add(now) > maxFailures
}

// failing reports whether the address has used up its failed requests for the source.
func (s *sources) failing(id string, from address, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	src := s.get(id)
	w := src.failures[from.key]
	if w == nil {
		return len(src.failures) >= maxFailingClients
	}
	return w.current(now) && w.n >= maxFailures
}

// accept counts a verified request and reports whether it is within the source's limit.
func (s *sources) accept(id string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.get(id).accepted.add(now) <= maxAccepted
}

func (s *sources) count(id string, r metrics.WebhookResult, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	src := s.get(id)
	src.results[r] = ResultCount{Count: src.results[r].Count + 1, Last: now}
	switch r {
	case metrics.WebhookStored, metrics.WebhookRepeat, metrics.WebhookUnsupported, metrics.WebhookNoProject:
		src.streak = 0
	case metrics.WebhookInactive: // a disabled source is not failing
	case metrics.WebhookBadMethod: // GitLab only posts: a browser or a crawler found the address
	default:
		if src.streak == 0 || now.Sub(src.streakLast) >= failingFor {
			src.streak, src.streakSince = 0, now
		}
		src.streak++
		src.streakLast = now
	}
}

// failingAfter is how many requests in a row must fail before a source counts as failing; GitLab disables a webhook
// that keeps failing.
const failingAfter = 5

// failingFor is how long a source counts as failing after its latest failed request: on a quiet source nothing else would
// show that the cause is gone, and anyone who knows the address can send requests that fail.
const failingFor = 24 * time.Hour

// allFailing returns the sources whose latest requests all failed, the latest of them within failingFor, with the first
// failure of the run.
func (s *sources) allFailing(now time.Time) map[string]time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]time.Time{}
	for id, src := range s.m {
		if src.streak >= failingAfter && now.Sub(src.streakLast) < failingFor {
			out[id] = src.streakSince
		}
	}
	return out
}

func (s *sources) results(id string) map[metrics.WebhookResult]ResultCount {
	s.mu.Lock()
	defer s.mu.Unlock()
	if src := s.m[id]; src != nil {
		return maps.Clone(src.results)
	}
	return nil
}

// gate hands out places. Who may have one is up to take, which runs under mu: it takes a place and returns how to give it
// back, or returns nil when there is none for this request. A place that is given back goes to the request waiting longest
// that may have it, so one that may not does not hold up the others.
type gate struct {
	mu      sync.Mutex
	waiting []*waiter
	queued  map[queue]int // how many of waiting are in each queue
}

// queue names the waiting requests that are limited together.
type queue struct {
	source string
	proven bool
}

type waiter struct {
	queue queue
	take  func() (undo func())
	got   chan func()
}

// acquire waits at most wait for a place, and not at all when limit requests of its queue wait already. release must be
// called once when ok.
func (g *gate) acquire(ctx context.Context, wait time.Duration, in queue, limit int, take func() (undo func())) (release func(), ok bool) {
	g.mu.Lock()
	if undo := take(); undo != nil {
		g.mu.Unlock()
		return g.releaser(undo), true
	}
	if g.queued[in] >= limit {
		g.mu.Unlock()
		return nil, false
	}
	if g.queued == nil {
		g.queued = map[queue]int{}
	}
	g.queued[in]++
	w := &waiter{queue: in, take: take, got: make(chan func(), 1)}
	g.waiting = append(g.waiting, w)
	g.mu.Unlock()

	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case undo := <-w.got:
		return g.releaser(undo), true
	case <-t.C:
	case <-ctx.Done():
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	select {
	case undo := <-w.got: // given at the last moment
		return g.releaser(undo), true
	default:
	}
	g.waiting = slices.DeleteFunc(g.waiting, func(o *waiter) bool { return o == w })
	give(g.queued, in)
	return nil, false
}

func (g *gate) releaser(undo func()) func() {
	return func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		undo()
		g.waiting = slices.DeleteFunc(g.waiting, func(w *waiter) bool {
			next := w.take()
			if next == nil {
				return false
			}
			give(g.queued, w.queue)
			w.got <- next
			return true
		})
	}
}

// holder is a source and an address together, as the failed-attempt limit counts them.
type holder struct {
	source string
	from   netip.Addr
}

// bodySlots bound how many bodies are read and kept in memory at once.
type bodySlots struct {
	gate
	own      map[string]bool // sources whose own slot is taken
	shared   int
	bySource map[string]int     // shared slots
	byClient map[netip.Addr]int // shared slots
	byHolder map[holder]int     // all slots
}

func newBodySlots() *bodySlots {
	return &bodySlots{own: map[string]bool{}, bySource: map[string]int{}, byClient: map[netip.Addr]int{}, byHolder: map[holder]int{}}
}

// slotRequest is what a request for a body slot brings.
type slotRequest struct {
	source string
	from   address
	// proven picks the queue the request waits in, and with it how many may wait there.
	proven bool
	// mayOwn reports whether the address may take the source's own slot, failing whether it has used up its failed
	// requests. Both are asked again each time a place is offered.
	mayOwn, failing func() bool
}

// acquire takes the source's own slot, if the request may have it, or a shared one. While failing reports true, the source
// and address together hold one slot at most.
func (b *bodySlots) acquire(ctx context.Context, wait time.Duration, r slotRequest) (release func(), ok bool) {
	who := holder{r.source, r.from.key}
	source, from := r.source, r.from
	limit := maxWaitingStrangers
	if r.proven {
		limit = maxWaitingProven
	}
	return b.gate.acquire(ctx, wait, queue{source, r.proven}, limit, func() func() {
		if b.byHolder[who] > 0 && r.failing() {
			return nil
		}
		if !b.own[source] && r.mayOwn() {
			b.own[source] = true
			b.byHolder[who]++
			return func() {
				delete(b.own, source)
				give(b.byHolder, who)
			}
		}
		if b.shared >= sharedSlots || b.bySource[source] >= sharedPerSource || b.byClient[from.key] >= sharedPerClient {
			return nil
		}
		b.shared++
		b.bySource[source]++
		b.byClient[from.key]++
		b.byHolder[who]++
		return func() {
			b.shared--
			give(b.bySource, source)
			give(b.byClient, from.key)
			give(b.byHolder, who)
		}
	})
}

// give returns one of the key's places and forgets a key without any.
func give[K comparable](m map[K]int, k K) {
	if m[k]--; m[k] <= 0 {
		delete(m, k)
	}
}

// normalisers bound how many bodies are normalised at once: one per source, so that a source of costly bodies cannot take
// every place.
type normalisers struct {
	gate
	running map[string]bool
}

func newNormalisers() *normalisers { return &normalisers{running: map[string]bool{}} }

func (n *normalisers) acquire(ctx context.Context, wait time.Duration, source string) (release func(), ok bool) {
	// Each waiting request holds a body slot, so the slots bound them.
	return n.gate.acquire(ctx, wait, queue{source: source}, 1+sharedPerSource, func() func() {
		if n.running[source] || len(n.running) >= maxNormalising {
			return nil
		}
		n.running[source] = true
		return func() { delete(n.running, source) }
	})
}
