package fleet

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// An instance's home account (ADR-0118, amending ADR-0105). A run can be on a stand-in account for two reasons: a
// usage-limit switch moved it there (ADR-0090), or failover or the headroom gate chose it at the launch in place of the
// account the launch resolved to (ADR-0079 decision 8). Its home is the account it stands in for: the switch chain's
// origin, or the launch's resolved account (recorded as the manifest's account_failover). SpaceMan's own restarts and
// resumes carry the instance's account forward by name, so the evidence is looked for along the instance's runs on the
// same account, back to the first one a person or an agent launched.

// homeWalkMax bounds how many of an instance's runs homeAccount reads.
const homeWalkMax = 25

// homeAccount returns the home account of an instance whose runs are on current, or "" when current is not a stand-in
// (or nothing says what it stands in for). Evidence, newest first:
//   - the instance's newest switch that moved something is a settled usage-limit switch to current: its chain's origin;
//   - a run of the instance on current whose launch recorded failover from another account to current: that account.
//
// The walk over the instance's runs stops at the first run on another account (or through a gateway), and after the
// first run on current that a person or an agent launched (its account was chosen, not stood in): only SpaceMan's own
// launches (restarts, resumes, switches, auto-start) carry a stand-in forward.
func homeAccount(ctx context.Context, q *db.Queries, spaceID, instanceID, current string) (string, error) {
	if current == "" || instanceID == "" {
		return "", nil
	}
	runs, err := q.ListRecentRunsOfInstance(ctx, db.ListRecentRunsOfInstanceParams{SpaceID: spaceID, InstanceID: instanceID, Limit: homeWalkMax})
	if err != nil {
		return "", err
	}
	sw, err := q.GetNewestAccountSwitchOfInstance(ctx, db.GetNewestAccountSwitchOfInstanceParams{SpaceID: spaceID, InstanceID: instanceID})
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return "", err
	case sw.Cause == SwitchCauseUsageLimit && (sw.State == SwitchSucceeded || sw.State == SwitchFailed) && sw.ToAccountID == current &&
		sw.OriginAccountID != "" && sw.OriginAccountID != current && !namedSince(runs, current, sw.CreatedAt):
		return sw.OriginAccountID, nil
	}
	for _, r := range runs {
		scope, account, _, ok := limitScope(r, "")
		if !ok || scope != LimitScopeAccount || account != current {
			return "", nil
		}
		if from := launchFailoverFrom(r.ManifestJson, current); from != "" {
			return from, nil
		}
		if !automaticLaunch(r.CreatedBy) {
			return "", nil
		}
	}
	return "", nil
}

// namedSince reports whether a person or an agent launched a run on account after at (Unix microseconds): the account
// was chosen then, so a switch before it no longer says what the account stands in for.
func namedSince(runs []db.Run, account string, at int64) bool {
	for _, r := range runs {
		if scope, a, _, ok := limitScope(r, ""); ok && scope == LimitScopeAccount && a == account && r.CreatedAt > at && !automaticLaunch(r.CreatedBy) {
			return true
		}
	}
	return false
}

// launchFailoverFrom is the account a run's launch resolved to before failover or the headroom gate put it on to, from
// its manifest's account_failover record, or "".
func launchFailoverFrom(manifest, to string) string {
	var m struct {
		Failover *struct {
			From string `json:"from"`
			To   string `json:"to"`
		} `json:"account_failover"`
	}
	if json.Unmarshal([]byte(manifest), &m) != nil || m.Failover == nil || m.Failover.To != to || m.Failover.From == to {
		return ""
	}
	return m.Failover.From
}

// automaticLaunch reports whether a run's created_by names SpaceMan itself (a job, the control supervisor, a policy)
// rather than a person, a token or an agent.
func automaticLaunch(createdBy string) bool {
	for _, t := range []string{audit.ActorSystem, audit.ActorPolicy} {
		if createdBy == t || strings.HasPrefix(createdBy, t+":") {
			return true
		}
	}
	return false
}
