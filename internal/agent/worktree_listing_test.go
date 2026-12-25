package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ADR-0107: a removal's listing of the remote's branches runs outside any repository. It is the main protection against
// a repository's configuration deciding what counts as pushed, so it is checked by itself: the configuration check
// would refuse a redirect first and hide a listing that moved back into the repository.
func TestRemovalListsOutsideTheRepository(t *testing.T) {
	wrapper := newRemoteGit(t)
	e := newRmEnv(t)
	e.worktree(t, "spaceman/pushed", true)
	if _, err := e.remove("spaceman-pushed"); err != nil {
		t.Fatal(err)
	}
	seen := wrapper.listings(t)
	want := os.DevNull + " " + string(filepath.Separator) + " "
	for _, l := range seen {
		if !strings.HasPrefix(l, want) || !strings.Contains(l, " --heads ") {
			t.Fatalf("a listing ran as %q", l)
		}
	}
}

// A listing that fails is refused with the reason it may differ from the fetch.
func TestRemovalRefusalNamesTheListing(t *testing.T) {
	wrapper := newRemoteGit(t)
	e := newRmEnv(t)
	dir := e.worktree(t, "spaceman/pushed", true)
	wrapper.set(t, "faillist", "", true)
	_, err := e.remove("spaceman-pushed")
	wantRefused(t, err, RefuseFetch)
	if msg := err.Error(); !strings.Contains(msg, "listing the remote failed") || !strings.Contains(msg, "node's own git configuration") ||
		strings.Contains(msg, "fetch failed") {
		t.Fatalf("got %q", msg)
	}
	mustExist(t, dir)
}

// The repository report says the same of its listing.
func TestRemoteStateNamesTheListing(t *testing.T) {
	g, err := newProjectGit()
	if err != nil {
		t.Fatal(err)
	}
	rs := g.remoteState(context.Background(), filepath.Join(t.TempDir(), "missing.git"), "main", nil)
	if !strings.Contains(rs.Error, "listing the remote failed (listings use only the node's own git configuration)") {
		t.Fatalf("got %q", rs.Error)
	}
}
