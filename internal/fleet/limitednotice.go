package fleet

import (
	"context"
	"database/sql"
	"errors"
)

// LimitScheduled reports whether something already handles a live run's open usage limit: it has a wait (parked), its
// space's control is parked, or an account switch is armed for it. The watchdog's notice that a control run stays
// limited past its reset leaves such a run alone.
func (svc *Service) LimitScheduled(ctx context.Context, r *Run) (bool, error) {
	if lw, err := svc.LimitWaitForRun(ctx, r.ID); err != nil || lw != nil {
		return lw != nil, err
	}
	if r.Kind == "control" {
		if parked, err := svc.ControlParked(ctx, r.SpaceID); err != nil || parked {
			return parked, err
		}
	}
	return svc.armedSwitch(ctx, svc.s.R(), r.ID)
}

// AccountName is the display name of an account (its ID when it is gone): the notice names the account, nothing secret.
func (svc *Service) AccountName(ctx context.Context, id string) (string, error) {
	a, err := svc.s.R().GetAccount(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return id, nil
	}
	return a.Name, err
}
