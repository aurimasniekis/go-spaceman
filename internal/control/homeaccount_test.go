package control

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/accounts"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/ids"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// ADR-0118 (operator report 2026-12-04): control stayed on the fallback account after the default account had reset,
// while new workers started on the default. The supervisor's relaunch and the control auto-start named the last
// control run's account, and a named account was kept, so a control that failover put on a stand-in carried it from
// run to run. They now start on the instance's home account when it can take them.

// newHomeLaunchEnv binds acc_1 (the space default, control's home) and acc_2 (the stand-in) to space A, with failover
// and switching back on and no holds. Control's last run, run_ctl, ran on acc_2, started by the supervisor; evidence
// says why it was there.
func newHomeLaunchEnv(t *testing.T, back bool, evidence func(e *peopleEnv, instance string)) *peopleEnv {
	t.Helper()
	e := newPeopleEnvOpts(t, fleet.Options{
		ResolveAccount: accounts.Resolve,
		UsageLimitSettings: func(context.Context, *db.Queries, string) fleet.UsageLimitSettings {
			return fleet.UsageLimitSettings{Failover: true, SwitchBack: back, SwitchMaxPerDay: 6}
		},
	})
	e.exec(`DELETE FROM usage_limits`)
	e.exec(`INSERT INTO space_accounts (space_id, account_id, harness, is_default, created_at, created_by) VALUES
		('spc_a', 'acc_1', 'claude-code', 1, 0, 't'), ('spc_a', 'acc_2', 'claude-code', 0, 1, 't')`)
	e.exec(`INSERT INTO execution_leases (space_id, node_id, generation, state, granted_at, renewed_at, expires_at) VALUES
		('spc_a', 'nod_1', 1, 'active', 0, 0, ?)`, e.clk.Now().Add(1000*time.Hour).UnixMicro())
	instance := ids.New(ids.Instance)
	e.exec(`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, session_id, turn, desired, observed, launch_json,
		created_at, created_by, updated_at, observed_at) VALUES ('run_ctl', 'spc_a', 'nod_1', 1, 'control', 'control', 'claude-code', ?, 'ses_ctl', 3,
		'running', 'exited', '{"account_ref":"acc_2","prompt":"p"}', 0, 'system:control-supervisor', 0, 0)`, instance)
	evidence(e, instance)
	return e
}

// failedOverAtLaunch: run_ctl's own launch resolved acc_1 and failover put it on acc_2 (acc_1 was held then).
func failedOverAtLaunch(e *peopleEnv, _ string) {
	e.exec(`UPDATE runs SET manifest_json = '{"account_failover":{"from":"acc_1","to":"acc_2","reason":"usage_limit"}}' WHERE id = 'run_ctl'`)
}

// movedByASwitch: a usage-limit switch moved the instance from acc_1 to acc_2 (ADR-0090).
func movedByASwitch(e *peopleEnv, instance string) {
	e.exec(`INSERT INTO account_switches (id, space_id, instance_id, role, run_kind, harness, from_run_id, from_account_id, to_account_id, cause, limit_kind,
		state, origin_account_id, created_at, updated_at) VALUES ('asw_1', 'spc_a', ?, 'control', 'control', 'claude-code', 'run_old', 'acc_1', 'acc_2',
		'usage_limit', 'five_hour', 'succeeded', 'acc_1', 0, 0)`, instance)
}

// chosenByAPerson: an operator launched control naming acc_2; nothing says it stands in for acc_1.
func chosenByAPerson(e *peopleEnv, _ string) {
	e.exec(`UPDATE runs SET created_by = 'user:usr_op' WHERE id = 'run_ctl'`)
}

// noRecord: nothing says why run_ctl is on acc_2; SpaceMan launched it there by itself (ADR-0122).
func noRecord(*peopleEnv, string) {}

// longChain is the shape of the control in the operator's report (2026-12-12): a switch-back put the instance on acc_1,
// then something moved it to acc_2 with no record, and every auto-start since named the last run's account, more times
// than homeAccount used to read.
func longChain(e *peopleEnv, instance string) {
	e.exec(`INSERT INTO account_switches (id, space_id, instance_id, role, run_kind, harness, from_run_id, from_account_id, to_account_id, cause, limit_kind,
		state, origin_account_id, created_at, updated_at) VALUES ('asw_back', 'spc_a', ?, 'control', 'control', 'claude-code', 'run_older', 'acc_2', 'acc_1',
		'switch_back', '', 'succeeded', 'acc_1', -2000, 0)`, instance)
	e.exec(`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, session_id, turn, desired, observed, launch_json,
		created_at, created_by, updated_at, observed_at) VALUES ('run_home', 'spc_a', 'nod_1', 1, 'control', 'control', 'claude-code', ?, 'ses_ctl', 3,
		'stopped', 'exited', '{"account_ref":"acc_1","prompt":"p"}', -1000, 'system:usage-limit', 0, 0)`, instance)
	for i := range 90 {
		e.exec(`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, session_id, turn, desired, observed, launch_json,
			created_at, created_by, updated_at, observed_at) VALUES (?, 'spc_a', 'nod_1', 1, 'control', 'control', 'claude-code', ?, 'ses_ctl', 3,
			'stopped', 'exited', '{"account_ref":"acc_2","prompt":"p"}', ?, 'system:control-autostart', 0, 0)`, fmt.Sprintf("run_auto%02d", i), instance, -900+i)
	}
	e.exec(`UPDATE runs SET created_by = 'system:control-autostart' WHERE id = 'run_ctl'`)
}

func TestControlRestartGoesHome(t *testing.T) {
	for _, c := range []struct {
		name     string
		back     bool
		evidence func(*peopleEnv, string)
		hold     bool
		want     string
	}{
		{"failover at launch, relaunch", true, failedOverAtLaunch, false, "acc_1"},
		{"usage-limit switch, relaunch", true, movedByASwitch, false, "acc_1"},
		{"home still held stays", true, failedOverAtLaunch, true, "acc_2"},
		{"switch-back off stays", false, failedOverAtLaunch, false, "acc_2"},
		{"chosen by a person stays", true, chosenByAPerson, false, "acc_2"},
		{"no record, relaunch", true, noRecord, false, "acc_1"},
		{"long auto-start chain, relaunch", true, longChain, false, "acc_1"},
		{"long auto-start chain, home held stays", true, longChain, true, "acc_2"},
	} {
		for _, how := range []string{"supervisor", "autostart"} {
			t.Run(c.name+"/"+how, func(t *testing.T) {
				e := newHomeLaunchEnv(t, c.back, c.evidence)
				if c.hold {
					e.exec(`INSERT INTO usage_limits (id, space_id, scope, account_id, kind, resets_at, source, seen_at, created_at, updated_at) VALUES
						('ulm_h', 'spc_a', 'account', 'acc_1', 'five_hour', ?, 'transcript', 0, 0, 0)`, e.clk.Now().Add(3*time.Hour).UnixMicro())
				}
				switch how {
				case "supervisor":
					e.sv.Async = false
					e.sv.OnRunEnded("run_ctl")
				case "autostart":
					e.exec(`UPDATE runs SET desired = 'stopped' WHERE id = 'run_ctl'`)
					e.sv.Limit = func(context.Context, string, string) int64 { return 1 }
					e.sv.ControlWanted(e.ctx, "spc_a")
				}
				if got := e.lastAccount(); got != c.want {
					t.Fatalf("control restarted on %q, want %q", got, c.want)
				}
				if c.hold {
					// The stand-in is recorded as failover from home, so the next restart still knows where home is.
					var from string
					if err := e.s.ReadDB().QueryRowContext(e.ctx, `SELECT COALESCE(json_extract(manifest_json, '$.account_failover.from'), '') FROM runs
						WHERE id != 'run_ctl' ORDER BY created_at DESC, id DESC LIMIT 1`).Scan(&from); err != nil || from != "acc_1" {
						t.Fatalf("restart on the stand-in records failover from %q (%v), want acc_1", from, err)
					}
				}
			})
		}
	}
}
