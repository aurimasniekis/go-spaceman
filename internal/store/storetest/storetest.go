// Package storetest opens throwaway stores for tests and enforces the short-transaction rule (Hallpass HP-DB-004).
package storetest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// MaxTxDuration is the longest a write transaction may hold the write lock in tests (Hallpass HP-DB-004). Time spent
// waiting for the writer and SQLITE_BUSY retries does not count (ADR-0070).
// SM_TEST_TX_MAX overrides it for slow runners, and every bound stretches on an oversubscribed machine (effectiveMax); without the race detector the default matches the requirement. On
// GitHub's hosted runners the race steps and coverage steps use 3s, CI's store-tests job 1s, the login-timing jobs 500ms
// and the fuzz jobs 250ms (ADR-0062).
//
// A binary built with the race detector defaults to RaceMaxTxDuration instead: the detector slows the pure-Go SQLite
// several-fold, so a legitimate transaction (purging a space cascades over about forty child tables) takes 60-300 ms
// on a loaded machine while it takes tens of ms without it. scripts/race.sh and `make check` already relax the guard
// this way; the default makes a bare `go test -race` agree with them. The 100 ms requirement stays enforced by the
// non-race runs: `make test`, `make coverage` and bare `go test`. `make check-fast` sets SM_TEST_TX_MAX=500ms, and
// hosted CI uses 3s under the race detector and in the coverage steps, 1s in the store-tests job, and 500ms or 250ms in
// the login-timing and fuzz jobs (ADR-0062).
var MaxTxDuration = func() time.Duration {
	if v, err := time.ParseDuration(os.Getenv("SM_TEST_TX_MAX")); err == nil && v > 0 {
		return v
	}
	if raceEnabled {
		return RaceMaxTxDuration
	}
	return 100 * time.Millisecond
}()

// The bound stretches on an overloaded machine. A hold is wall-clock time, and when more threads are runnable than
// there are CPUs a 20 ms transaction can take 100+ ms without doing anything slow. When a hold exceeds the bound, the
// guard reads the load (load.go) and, if the machine is oversubscribed, compares the hold with the bound times
// loadScale instead. An idle or lightly loaded machine keeps the bound as is, and so does SM_TEST_TX_STRICT=1 (and
// OpenStrict, for the guard's own tests). The scaling applies to an SM_TEST_TX_MAX value too, because `make check` and
// CI set one.
func effectiveMax(strict bool) time.Duration {
	if strict || os.Getenv("SM_TEST_TX_STRICT") == "1" {
		return MaxTxDuration
	}
	return time.Duration(float64(MaxTxDuration) * loadScale())
}

// RaceMaxTxDuration is MaxTxDuration's default in a binary built with the race detector; it is the value scripts/race.sh
// uses.
const RaceMaxTxDuration = 500 * time.Millisecond

// Option customizes Open.
type Option func(*store.Options)

// WithClock sets the store clock.
func WithClock(c clock.Clock) Option { return func(o *store.Options) { o.Clock = c } }

// WithReadObserver reports the SQL text of every query run through the store's R() to observe (store.Options.ReadObserver).
func WithReadObserver(observe func(query string)) Option {
	return func(o *store.Options) { o.ReadObserver = observe }
}

// WithDir uses dir as the data directory instead of a fresh temp dir.
func WithDir(dir string) Option { return func(o *store.Options) { o.DataDir = dir } }

// Readers is the reader pool size of a store opened by Open, unless WithReaders sets another. Every reader connection
// parses the whole schema when it opens (VerifyPragmas opens them all), and under the race detector that is most of a
// store-backed test's CPU: with the production default, max(4, GOMAXPROCS), it starved the write transactions of the
// tests running alongside and tripped the guard on CPU-bound runners. Two readers still let a test read concurrently.
// The production pool size is covered by internal/store's own tests, which open stores with store.Open directly.
const Readers = 2

// WithReaders sets the store's reader pool size (store.Options.Readers; 0 means the production default).
func WithReaders(n int) Option { return func(o *store.Options) { o.Readers = n } }

// WithCommitFault sets store.Options.CommitFault: a non-nil error fails the commit as a busy writer would. Tests only.
func WithCommitFault(f func() error) Option { return func(o *store.Options) { o.CommitFault = f } }

// WithBusyRetry sets store.Options.BusyRetry: it runs after each attempt that failed with ErrBusy. Tests only.
func WithBusyRetry(f func()) Option { return func(o *store.Options) { o.BusyRetry = f } }

// Open opens a store in a new temporary data directory and closes it at test cleanup. Any write transaction that holds
// the write lock for longer than MaxTxDuration fails the test, whether it committed or failed, unless its context was
// canceled or timed out (a canceled callback may hold the lock until it notices).
func Open(t testing.TB, opts ...Option) *store.Store {
	t.Helper()
	return open(t, false, opts)
}

// OpenStrict is Open without the load scaling of the default bound. The guard's own tests use it, because they hold
// the lock on purpose for twice MaxTxDuration.
func OpenStrict(t testing.TB, opts ...Option) *store.Store {
	t.Helper()
	return open(t, true, opts)
}

func open(t testing.TB, strict bool, opts []Option) *store.Store {
	t.Helper()
	var mu sync.Mutex
	o := store.Options{
		DataDir: filepath.Join(t.TempDir(), "data"),
		Readers: Readers,
		TxObserver: func(name string, d time.Duration, err error) {
			if d > MaxTxDuration && d > effectiveMax(strict) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				mu.Lock()
				defer mu.Unlock()
				outcome := ""
				if err != nil {
					outcome = fmt.Sprintf(" and failed (%v)", err)
				}
				t.Errorf("write transaction %q held the write lock for %s (> %s, Hallpass HP-DB-004)%s", name, d, MaxTxDuration, outcome)
			}
		},
	}
	for _, opt := range opts {
		opt(&o)
	}
	Seed(t, o.DataDir)
	s, err := store.Open(context.Background(), o)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// Seed puts a freshly migrated database into dir unless dir already holds one, so that opening a store there (directly
// or through central) finds the schema current and skips the migrations. The template is built once per test binary by
// store.Open itself, through the real migration path; each copy is the same as a fresh install. Applying every
// migration costs seconds per store under the race detector (pure-Go SQLite), which made it the largest part of most
// store-backed tests; migration behavior itself is tested in internal/store with store.Open directly.
func Seed(t testing.TB, dir string) {
	t.Helper()
	path := filepath.Join(dir, store.DBFile)
	if _, err := os.Lstat(path); err == nil {
		return
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("seed store: %v", err)
	}
	b, err := migratedDB()
	if err != nil {
		t.Fatalf("seed store: %v", err)
	}
	if err := store.PrepareDataDir(dir); err != nil {
		t.Fatalf("seed store: %v", err)
	}
	if err := writeSynced(path, b); err != nil {
		t.Fatalf("seed store: %v", err)
	}
}

// writeSynced writes the copy and flushes it and its directory entry to disk. Left dirty in the page cache, the copy
// was flushed by the store's first commit instead: that commit creates the WAL, SQLite fsyncs the new WAL and its
// directory, and on ext4 that wrote out the whole fresh copy while the transaction held the write lock (keyring.load
// held it for seconds on hosted runners). Flushing it here, before the store opens, keeps setup I/O out of the guard.
func writeSynced(path string, b []byte) (err error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // a test's own temp dir
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	if _, err := f.Write(b); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, d.Close()) }()
	return d.Sync()
}

var template struct {
	once sync.Once
	db   []byte
	err  error
}

// migratedDB returns the bytes of a database that store.Open created and fully migrated, then closed (which
// checkpoints and removes the WAL, so the main file is complete).
func migratedDB() ([]byte, error) {
	template.once.Do(func() {
		tmp, err := os.MkdirTemp("", "storetest-template-")
		if err != nil {
			template.err = err
			return
		}
		defer func() { _ = os.RemoveAll(tmp) }()
		dir := filepath.Join(tmp, "data")
		s, err := store.Open(context.Background(), store.Options{DataDir: dir})
		if err != nil {
			template.err = fmt.Errorf("build template: %w", err)
			return
		}
		if err := s.Close(); err != nil {
			template.err = fmt.Errorf("close template: %w", err)
			return
		}
		if _, err := os.Lstat(filepath.Join(dir, store.DBFile+"-wal")); err == nil {
			template.err = errors.New("template WAL left behind after close")
			return
		}
		template.db, template.err = os.ReadFile(filepath.Join(dir, store.DBFile)) //nolint:gosec // our own temp dir
	})
	return template.db, template.err
}
