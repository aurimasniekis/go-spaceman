package fleet

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/aurimasniekis/go-spaceman/internal/accounts"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// An instance's home account (ADR-0118, amending ADR-0105). A run can be on a stand-in account for two reasons: a
// usage-limit switch moved it there (ADR-0090), or failover or the headroom gate chose it at the launch in place of the
// account the launch resolved to (ADR-0079 decision 8). Its home is the account it stands in for: the switch chain's
// origin, or the launch's resolved account (recorded as the manifest's account_failover). SpaceMan's own restarts and
// resumes carry the instance's account forward by name, so the evidence is looked for along the instance's runs on the
// same account, back to the first one a person or an agent launched.
//
// When no evidence names the home and nobody chose the account (every run of the instance on it was SpaceMan's own
// launch), the home is the account the pool prefers: the space's default, or the role pool's best accounts (ADR-0122,
// operator report 2026-12-12). An account SpaceMan carried forward by itself, with no record of why, never
// pins an instance: the control in that report was auto-started 81 times on the second account, each naming the last run's
// account, while nothing said why it had left the default.

// homeWalkPage is how many of an instance's runs homeAccount reads at a time; homeWalkMax bounds the walk. A walk that
// reaches the bound with nothing decided keeps the account (ADR-0122).
const (
	homeWalkPage = 50
	homeWalkMax  = 2000
)

// homeAccount returns the home account of an instance whose runs are on current, or "" when current is not a stand-in.
// Evidence, newest first:
//   - the instance's newest switch that moved something is a settled usage-limit switch to current: its chain's origin
//     (unless a person or an agent launched a run on current after it);
//   - a run of the instance on current whose launch recorded failover from another account to current: that account.
//
// The walk over the instance's runs stops after the first run on current that a person or an agent launched (its
// account was chosen, not stood in: no home), and at the first run on another account (or through a gateway). When it
// stops there, or runs out of runs, with no evidence and no choice, the account was carried forward by SpaceMan alone and
// the pool's preferred account is home (preferredHome). An operator's switch to current is a choice too.
func homeAccount(ctx context.Context, q *db.Queries, spaceID, instanceID, current string) (string, error) {
	if current == "" || instanceID == "" {
		return "", nil
	}
	w := &instanceRuns{q: q, spaceID: spaceID, instanceID: instanceID}
	sw, err := q.GetNewestAccountSwitchOfInstance(ctx, db.GetNewestAccountSwitchOfInstanceParams{SpaceID: spaceID, InstanceID: instanceID})
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return "", err
	case sw.ToAccountID == current && sw.Cause == switchCauseOperator && settledSwitch(sw.State):
		return "", nil // a person moved it there: chosen
	case sw.Cause == SwitchCauseUsageLimit && settledSwitch(sw.State) && sw.ToAccountID == current &&
		sw.OriginAccountID != "" && sw.OriginAccountID != current:
		named, err := w.namedSince(ctx, current, sw.CreatedAt)
		if err != nil {
			return "", err
		}
		if !named {
			return sw.OriginAccountID, nil
		}
	}
	var newest *db.Run // the newest run of the instance on current
	for {
		r, ok, err := w.next(ctx)
		if err != nil {
			return "", err
		}
		if !ok {
			if w.read >= homeWalkMax {
				return "", nil // too far back to tell: keep the account
			}
			break // the instance's first run: SpaceMan launched it on current by itself
		}
		scope, account, _, ok := limitScope(r, "")
		if !ok || scope != LimitScopeAccount {
			return "", nil
		}
		if account != current {
			break // moved here with no record of why (or the instance isn't on current: newest is nil)
		}
		if newest == nil {
			newest = &r
		}
		if from := launchFailoverFrom(r.ManifestJson, current); from != "" {
			return from, nil
		}
		if !automaticLaunch(r.CreatedBy) {
			return "", nil
		}
	}
	if newest == nil {
		return "", nil
	}
	return preferredHome(ctx, q, spaceID, newest.Harness, newest.Role, current)
}

// switchCauseOperator is the API's cause of a switch a person made (AccountSwitch.Cause).
const switchCauseOperator = "operator"

// settledSwitch is a switch that moved the run (it resumed on its target, verified or not).
func settledSwitch(state string) bool { return state == SwitchSucceeded || state == SwitchFailed }

// preferredHome is the home of an instance on current that nothing recorded a reason for: the account the pool prefers
// (accounts.Preferred) when current is not among those, otherwise none.
func preferredHome(ctx context.Context, q *db.Queries, spaceID, harness, role, current string) (string, error) {
	pref, err := accounts.Preferred(ctx, q, spaceID, harness, role)
	if err != nil || len(pref) == 0 || slices.Contains(pref, current) {
		return "", err
	}
	return pref[0], nil
}

// instanceRuns walks an instance's runs newest first, a page at a time, at most homeWalkMax of them.
type instanceRuns struct {
	q                   *db.Queries
	spaceID, instanceID string
	page                []db.Run
	pos, read           int
	done                bool
	lastCreated         int64
	lastID              string
}

func (w *instanceRuns) next(ctx context.Context) (db.Run, bool, error) {
	if w.pos == len(w.page) {
		if w.done || w.read >= homeWalkMax {
			return db.Run{}, false, nil
		}
		var err error
		if w.read == 0 {
			w.page, err = w.q.ListRecentRunsOfInstance(ctx, db.ListRecentRunsOfInstanceParams{SpaceID: w.spaceID, InstanceID: w.instanceID, Limit: homeWalkPage})
		} else {
			w.page, err = w.q.ListRunsOfInstanceBefore(ctx, db.ListRunsOfInstanceBeforeParams{SpaceID: w.spaceID, InstanceID: w.instanceID,
				AfterCreated: w.lastCreated, AfterID: w.lastID, Lim: homeWalkPage})
		}
		if err != nil {
			return db.Run{}, false, err
		}
		w.pos = 0
		w.done = len(w.page) < homeWalkPage
		if len(w.page) == 0 {
			return db.Run{}, false, nil
		}
	}
	r := w.page[w.pos]
	w.pos++
	w.read++
	w.lastCreated, w.lastID = r.CreatedAt, r.ID
	return r, true, nil
}

// namedSince reports whether a person or an agent launched a run of the instance on account after at (Unix
// microseconds): the account was chosen then, so a switch before it no longer says what the account stands in for. It
// reads the runs newer than at and leaves the walk at the start again.
func (w *instanceRuns) namedSince(ctx context.Context, account string, at int64) (bool, error) {
	defer w.reset()
	for {
		r, ok, err := w.next(ctx)
		if err != nil || !ok || r.CreatedAt <= at {
			return false, err
		}
		if namedSince([]db.Run{r}, account, at) {
			return true, nil
		}
	}
}

func (w *instanceRuns) reset() {
	*w = instanceRuns{q: w.q, spaceID: w.spaceID, instanceID: w.instanceID}
}

// namedSince reports whether a person or an agent launched one of runs on account after at (Unix microseconds).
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
