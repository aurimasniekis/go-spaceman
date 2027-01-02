package mcpoauth

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"github.com/aurimasniekis/go-x/auth/oauth"
	"github.com/aurimasniekis/go-x/auth/oauth/oauthtest"

	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/storetest"
)

func openStore(t *testing.T) *store.Store {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "data")
	storetest.Seed(t, dir)
	s, err := store.Open(context.Background(), store.Options{DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func noPayload(int) payload { return payload{} }

// The library's own suite checks our store against its contract, outside and inside a transaction (ADR-0135).
func TestStoreConformance(t *testing.T) {
	t.Parallel()
	oauthtest.Run(t, func(t *testing.T) oauth.Store[payload] { return &dbStore{s: openStore(t)} }, noPayload)
}

func TestStoreConformanceTx(t *testing.T) {
	t.Parallel()
	var cur *store.Store
	oauthtest.RunTx(t, func(t *testing.T) oauth.Store[payload] {
		cur = openStore(t)
		return &dbStore{s: cur}
	}, func(t *testing.T) oauth.Querier { return heldTx(t, cur) }, noPayload)
}

var errRollback = errors.New("roll back")

// heldTx opens a write transaction that stays open until the test ends, and is then rolled back. Waiting while holding
// the writer is the point: the suite runs its steps in that open transaction, and nothing else uses the store.
func heldTx(t *testing.T, s *store.Store) oauth.Querier {
	t.Helper()
	var open, release, ended sync.WaitGroup
	var held *store.Tx
	open.Add(1)
	release.Add(1)
	ended.Go(func() {
		_ = s.W().TxNamed(context.Background(), "test.held", func(tx *store.Tx) error {
			held = tx
			open.Done()
			release.Wait()
			return errRollback
		})
	})
	t.Cleanup(func() { release.Done(); ended.Wait() })
	open.Wait()
	return asQuerier(held)
}
