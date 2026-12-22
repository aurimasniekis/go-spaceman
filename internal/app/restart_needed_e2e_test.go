package app_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/api"
	"github.com/aurimasniekis/go-spaceman/internal/app/apptest"
	"github.com/aurimasniekis/go-spaceman/internal/catalog"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
)

// ADR-0127, simulated: a live run of a configured role reports nothing to restart for, also when its launch added text
// of its own, and after the role changes the run reads list the reasons while the run is left alone.
func TestRestartNeededThroughAPI(t *testing.T) {
	t.Parallel()
	e := apptest.New(t)
	e.Enroll()
	e.StartAgent()
	e.Connected()
	ctx := context.Background()
	sp := e.Space("needed", fleet.CreateSpaceInput{})
	if _, err := e.C.Catalog.AddStarterRoles(ctx, apptest.Admin, sp.ID); err != nil {
		t.Fatal(err)
	}
	run, err := e.C.Fleet.LaunchRun(ctx, apptest.Admin, sp.ID, fleet.LaunchInput{Role: "implementor", Prompt: "work", SystemText: "only this launch"})
	if err != nil {
		t.Fatal(err)
	}
	apptest.Eventually(t, "run running", func() bool { return e.Run(run.ID).Observed == "running" })

	token := e.RootToken()
	get := func(path string, into any) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, e.Srv.URL+api.Prefix+"/spaces/"+sp.ID+path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		b, _ := io.ReadAll(res.Body)
		if res.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d %s", path, res.StatusCode, b)
		}
		if err := json.Unmarshal(b, into); err != nil {
			t.Fatal(err)
		}
	}
	needed := func() (one, listed []string) {
		t.Helper()
		var r fleet.Run
		get("/runs/"+run.ID, &r)
		var l struct{ Items []fleet.Run }
		get("/runs", &l)
		for _, it := range l.Items {
			if it.ID == run.ID {
				listed = it.RestartNeeded
			}
		}
		return r.RestartNeeded, listed
	}
	if one, listed := needed(); one != nil || listed != nil {
		t.Fatalf("a fresh run needs %v %v", one, listed)
	}

	roles, err := e.C.Catalog.ListSpaceRoles(ctx, sp.ID)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(roles, func(r *catalog.SpaceRole) bool { return r.Name == "implementor" })
	role := *roles[i]
	role.Model, role.Instructions = "another-model", "Work differently."
	if _, err := e.C.Catalog.SaveSpaceRole(ctx, apptest.Admin, sp.ID, role); err != nil {
		t.Fatal(err)
	}
	want := []string{fleet.RestartModel, fleet.RestartPrompt}
	if one, listed := needed(); !slices.Equal(one, want) || !slices.Equal(listed, want) {
		t.Fatalf("restart_needed %v %v, want %v", one, listed, want)
	}
	if r := e.Run(run.ID); r.Desired != "running" || r.Observed != "running" {
		t.Fatalf("the run was touched: %s %s", r.Desired, r.Observed)
	}
}
