package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/runner"
)

// Without the guard's note (a guard of an earlier release, or a full disk) the guard's own terminal tells that it ended
// by itself; a lease central revoked, a guard that was killed and a program that ended by itself say nothing of it.
func TestEndedByGuardWithoutANote(t *testing.T) {
	a, f := ccAgent(t, t.TempDir(), nil, nil)
	ctx := context.Background()
	past := time.Now().Add(-time.Hour)
	for name, c := range map[string]struct {
		lease       *LeaseFile
		guardReason string
		childReason string
		want        string
	}{
		"expired":        {&LeaseFile{ValidUntil: past}, "exited", "killed", "lease expired at " + past.Format(time.RFC3339)},
		"renewed since":  {&LeaseFile{ValidUntil: time.Now().Add(time.Hour)}, "exited", "killed", "lease expired (it has been renewed since)"},
		"unreadable":     {nil, "exited", "killed", "lease file unreadable"},
		"revoked":        {&LeaseFile{ValidUntil: past, Revoked: true}, "exited", "killed", ""},
		"guard killed":   {&LeaseFile{ValidUntil: past}, "killed", "killed", ""},
		"program exited": {&LeaseFile{ValidUntil: past}, "exited", "exited", ""},
	} {
		t.Run(name, func(t *testing.T) {
			space := "spc_" + name
			file := a.leaseFile(space)
			if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
				t.Fatal(err)
			}
			if c.lease != nil {
				if err := writeJSONFile(file, c.lease); err != nil {
					t.Fatal(err)
				}
			}
			g, err := f.Start(ctx, runner.Spec{Name: "g-" + name, Argv: []string{"guard"}, Labels: map[string]string{"spaceman.guard": space}})
			if err != nil {
				t.Fatal(err)
			}
			p, err := f.Start(ctx, runner.Spec{Name: "r-" + name, Argv: []string{"run"}, Parent: g.ID})
			if err != nil {
				t.Fatal(err)
			}
			f.Exit(g.ID, 1, c.guardReason)
			got, err := f.Get(ctx, p.ID)
			if err != nil {
				t.Fatal(err)
			}
			got.Reason = c.childReason
			why, _, ok := a.endedByGuard(ctx, space, *got)
			if why != c.want || ok != (c.want != "") {
				t.Fatalf("why %q (%v), want %q", why, ok, c.want)
			}
		})
	}
}
