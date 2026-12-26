package webhooks

import (
	"context"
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

func (w *window) current(now time.Time) bool {
	return !now.Before(w.start) && now.Sub(w.start) < limitWindow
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

type source struct {
	failures map[netip.Addr]*window
	swept    time.Time
	accepted window
	results  map[metrics.WebhookResult]ResultCount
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
		src = &source{failures: map[netip.Addr]*window{}, results: map[metrics.WebhookResult]ResultCount{}}
		s.m[id] = src
	}
	return src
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
	results := s.get(id).results
	results[r] = ResultCount{Count: results[r].Count + 1, Last: now}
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
}

type waiter struct {
	take func() (undo func())
	got  chan func()
}

// acquire waits at most wait for a place. release must be called once when ok.
func (g *gate) acquire(ctx context.Context, wait time.Duration, take func() (undo func())) (release func(), ok bool) {
	g.mu.Lock()
	if undo := take(); undo != nil {
		g.mu.Unlock()
		return g.releaser(undo), true
	}
	w := &waiter{take: take, got: make(chan func(), 1)}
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

// acquire takes the source's own slot, or a shared one. While failing reports true, the source and address together hold
// one slot at most.
func (b *bodySlots) acquire(ctx context.Context, wait time.Duration, source string, from address, failing func() bool) (release func(), ok bool) {
	who := holder{source, from.key}
	return b.gate.acquire(ctx, wait, func() func() {
		if b.byHolder[who] > 0 && failing() {
			return nil
		}
		if !b.own[source] {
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
	return n.gate.acquire(ctx, wait, func() func() {
		if n.running[source] || len(n.running) >= maxNormalising {
			return nil
		}
		n.running[source] = true
		return func() { delete(n.running, source) }
	})
}
