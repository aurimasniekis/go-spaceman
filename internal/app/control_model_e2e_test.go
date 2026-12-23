package app_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/catalog"
	"github.com/aurimasniekis/go-spaceman/internal/config"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
)

// ADR-0125: a control SpaceMan starts again follows its role's profile as it is now, also when it resumes its session;
// only what a launch chose over the profile (model, settings) is carried to the next one.
func TestControlRestartFollowsProfile(t *testing.T) {
	t.Parallel()
	e := newFleetEnv(t, func(c *config.Config) { c.Limits.ControlAutostart = 1 })
	e.enroll()
	e.startAgent()
	ctx := context.Background()
	admin := audit.Actor{Type: audit.ActorUser, ID: "usr_admin"}
	nodes, _ := e.c.Fleet.ListNodes(ctx)
	eventually(t, "node connected", func() bool { n, _ := e.c.Fleet.GetNode(ctx, nodes[0].ID); return n.Connected })
	sp, err := e.c.Fleet.CreateSpace(ctx, admin, fleet.CreateSpaceInput{Slug: "model", Name: "Model", NodeID: nodes[0].ID, StarterRoles: true})
	if err != nil {
		t.Fatal(err)
	}
	bindStubAccounts(t, e.c, sp.ID)
	eventually(t, "lease granted", func() bool { s, _ := e.c.Fleet.GetSpace(ctx, sp.ID); return s.Lease != nil && s.Lease.Valid })

	// setProfile moves the control role's profile to another model and permission mode.
	setProfile := func(model, mode string) {
		t.Helper()
		roles, err := e.c.Catalog.ListSpaceRoles(ctx, sp.ID)
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(roles, func(r *catalog.SpaceRole) bool { return r.Name == "control" })
		tpls, err := e.c.Catalog.ListTemplates(ctx)
		if err != nil {
			t.Fatal(err)
		}
		j := slices.IndexFunc(tpls, func(tp *catalog.RoleTemplate) bool { return tp.ID == roles[i].TemplateID })
		p, err := e.c.Catalog.GetProfile(ctx, tpls[j].ProfileID)
		if err != nil {
			t.Fatal(err)
		}
		p.Model, p.Settings = model, map[string]string{"permission_mode": mode}
		if _, err := e.c.Catalog.SaveProfile(ctx, admin, p.ID, p.Version, *p); err != nil {
			t.Fatal(err)
		}
	}
	// started waits for a control run other than prev and finishes a turn on it, so its session can be resumed.
	started := func(prev string) *fleet.Run {
		t.Helper()
		var run *fleet.Run
		eventually(t, "control running", func() bool {
			r, err := e.c.Fleet.LatestControlRun(ctx, sp.ID)
			run = r
			return err == nil && r.ID != prev && r.Observed == "running"
		})
		e.run.SetStatus(run.TerminalID, "working")
		e.run.SetStatus(run.TerminalID, "done")
		eventually(t, "turn counted", func() bool { r := e.run1(run.ID); run = r; return r.Turn > 0 && r.SessionID != "" })
		return run
	}
	stop := func(r *fleet.Run) {
		t.Helper()
		if _, err := e.c.Fleet.StopRun(ctx, admin, r.ID, "kill", "test"); err != nil {
			t.Fatal(err)
		}
		eventually(t, "control stopped", func() bool { return e.run1(r.ID).Observed == "exited" })
	}
	check := func(r *fleet.Run, model, mode, modelOverride, modeOverride string) {
		t.Helper()
		if r.Launch.Model != model || r.Launch.Settings["permission_mode"] != mode || r.Launch.ModelOverride != modelOverride ||
			r.Launch.SettingsOverride["permission_mode"] != modeOverride {
			t.Fatalf("launched %+v; want model %s, mode %s, overrides %q %q", r.Launch, model, mode, modelOverride, modeOverride)
		}
		p, err := e.run.Get(ctx, r.TerminalID)
		if err != nil {
			t.Fatal(err)
		}
		argv := strings.Join(p.Argv, " ")
		if !strings.Contains(argv, "--model "+model+" ") || !strings.Contains(argv, "--permission-mode "+mode) {
			t.Fatalf("argv %q, want model %s and mode %s", argv, model, mode)
		}
	}

	setProfile("model-a", "default")
	e.c.Supervisor.ControlWanted(ctx, sp.ID)
	first := started("")
	check(first, "model-a", "default", "", "")
	stop(first)

	// The profile moves on: the auto-start resumes the session on the new model and settings.
	setProfile("model-b", "plan")
	e.c.Supervisor.ControlWanted(ctx, sp.ID)
	second := started(first.ID)
	check(second, "model-b", "plan", "", "")
	p, err := e.run.Get(ctx, second.TerminalID)
	if err != nil || !slices.Contains(p.Argv, "--resume") || second.SessionID != first.SessionID {
		t.Fatalf("auto-start did not resume %s: %v %v", first.SessionID, p.Argv, err)
	}
	// A relaunch after a crash follows the profile too: nothing was chosen, so nothing is carried from the last run.
	setProfile("model-b2", "default")
	e.run.Exit(second.TerminalID, 1, "crashed")
	relaunched := started(second.ID)
	if relaunched.CreatedBy != "system:control-supervisor" {
		t.Fatalf("relaunched by %s", relaunched.CreatedBy)
	}
	check(relaunched, "model-b2", "default", "", "")
	second = relaunched
	stop(second)

	// A person's choice stays through a relaunch after a crash and through an auto-start.
	chosen, err := e.c.Fleet.LaunchRun(ctx, admin, sp.ID, fleet.LaunchInput{Role: "control", InstanceID: second.InstanceID, Model: "model-mine",
		Settings: map[string]string{"permission_mode": "acceptEdits"}, Prompt: "work"})
	if err != nil {
		t.Fatal(err)
	}
	third := started(second.ID)
	if third.ID != chosen.ID {
		t.Fatalf("latest control %s, launched %s", third.ID, chosen.ID)
	}
	setProfile("model-c", "default")
	e.run.Exit(third.TerminalID, 1, "crashed")
	fourth := started(third.ID)
	if fourth.CreatedBy != "system:control-supervisor" {
		t.Fatalf("relaunched by %s", fourth.CreatedBy)
	}
	check(fourth, "model-mine", "acceptEdits", "model-mine", "acceptEdits")
	stop(fourth)
	e.c.Supervisor.ControlWanted(ctx, sp.ID)
	check(started(fourth.ID), "model-mine", "acceptEdits", "model-mine", "acceptEdits")
}
