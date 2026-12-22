package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/api"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/auth"
	"github.com/aurimasniekis/go-spaceman/internal/authz"
	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// ADR-0127, simulated with a scripted node: an operator restarts a working run through the API. The run keeps working
// until its turn ends, is then stopped, and continues as a new run of the same instance with its session and task. A
// viewer may not restart it.
func TestRestartRunThroughAPI(t *testing.T) {
	t.Parallel()
	clk := clock.NewFake(time.Now().UTC().Truncate(time.Second))
	e := newFleetEnvClock(t, clk)
	e.enroll()
	ctx := context.Background()
	n, sp := hvNode(t, e, "restartrun", proto.MinorUsageLimit, false)
	runLimitWaits(t, e)
	w1, gen, task := assignedWorker(t, e, n, sp.ID, "Survive a restart", "")
	report := func(state, status string, turn uint64) {
		t.Helper()
		n.send(t, proto.TypeRunReport, proto.RunReport{RunID: w1.ID, SpaceID: sp.ID, Generation: gen, State: state, Status: status, Turn: turn,
			SessionID: "ses-restart", ObservedAt: time.Now().UTC()})
	}
	report(proto.RunRunning, "working", 1)
	eventually(t, "working", func() bool { r := e.run1(w1.ID); return r.Status == "working" && r.Turn == 1 })

	restart := func(email string, role authz.Role, body any) (int, []byte) {
		t.Helper()
		grants := []auth.GrantInput{{Role: role, Domain: sp.ID}}
		u, err := e.c.Auth.Create(ctx, audit.System, auth.CreateInput{Email: email, DisplayName: string(role), Grants: grants})
		if err != nil {
			t.Fatal(err)
		}
		u, _ = e.c.Auth.Get(ctx, u.ID)
		_, tok, err := e.c.Auth.CreateAPIToken(ctx, &auth.Principal{User: u}, "restart", grants, 24*time.Hour, false)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest(http.MethodPost, e.srv.URL+api.Prefix+"/spaces/"+sp.ID+"/runs/"+w1.ID+"/restart", bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		out, _ := io.ReadAll(res.Body)
		return res.StatusCode, out
	}
	if code, b := restart("vera@example.com", authz.RoleViewer, map[string]string{}); code != http.StatusForbidden {
		t.Fatalf("viewer: %d %s", code, b)
	}
	code, b := restart("oscar@example.com", authz.RoleOperator, map[string]string{"when": "idle", "reason": "new harness version"})
	var wait fleet.LimitWait
	if err := json.Unmarshal(b, &wait); err != nil || code != http.StatusAccepted || wait.Cause != fleet.WaitCausePlannedRestart ||
		wait.LastError != fleet.WaitForIdle || wait.RunID != w1.ID {
		t.Fatalf("restart: %d %s", code, b)
	}
	if r := e.run1(w1.ID); r.Desired != "running" {
		t.Fatal("a working run was stopped at once")
	}

	report(proto.RunRunning, "idle", 2)
	n.command(t, w1.ID, proto.CmdStop)
	report(proto.RunExited, "", 2)
	cmd, p := n.launchFor(t, w1.InstanceID, w1.ID)
	if !p.Resume || p.SessionID != "ses-restart" {
		t.Fatalf("launch %+v", p)
	}
	eventually(t, "task re-pointed", func() bool { return e.task(sp.ID, task.ID).AssigneeRun == cmd.RunID })
	if w, err := e.c.Fleet.LimitWaitForRun(ctx, w1.ID); err != nil || w.State != fleet.WaitResumed || w.NewRunID != cmd.RunID {
		t.Fatalf("wait %+v %v", w, err)
	}
	if r := e.run1(w1.ID); r.EndReason != fleet.EndPlannedRestart {
		t.Fatalf("end reason %q", r.EndReason)
	}
	eventually(t, "control told", func() bool { return systemToControl(t, e, sp.ID, "operator restart or node drain") == 1 })
}
