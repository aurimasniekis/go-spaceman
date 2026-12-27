package inquiries

import (
	"context"
	"log/slog"
	"slices"

	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// subset reports whether every entry of a is in b.
func subset(a, b []string) bool {
	return !slices.ContainsFunc(a, func(e string) bool { return !slices.Contains(b, e) })
}

// removedRepositories returns the repositories of cur of which something that could be read can't be any more: gone, on
// another branch or with a listed path less.
func removedRepositories(cur, next []Repository) []string {
	var out []string
	for _, c := range cur {
		if !slices.ContainsFunc(next, func(n Repository) bool {
			return n.RepositoryID == c.RepositoryID && n.Branch == c.Branch && subset(c.SummaryPaths, n.SummaryPaths)
		}) {
			out = append(out, c.RepositoryID)
		}
	}
	return out
}

// narrows reports whether next allows nothing that cur, which is on, did not. Anything it can't judge is not narrower,
// so that the gate is asked.
func narrows(cur, next Settings) bool {
	for _, r := range next.Repositories {
		if !slices.ContainsFunc(cur.Repositories, func(c Repository) bool {
			return c.RepositoryID == r.RepositoryID && c.Branch == r.Branch && c.PublicLabel == r.PublicLabel &&
				subset(r.SummaryPaths, c.SummaryPaths)
		}) {
			return false
		}
	}
	a, b := cur.Limits, next.Limits
	for _, l := range [][2]int64{
		{a.Running, b.Running}, {a.Unfinished, b.Unfinished}, {a.Held, b.Held}, {a.HeldToken, b.HeldToken},
		{a.HourlyToken, b.HourlyToken}, {a.Daily, b.Daily}, {a.RunMinutes, b.RunMinutes}, {a.OpenMinutes, b.OpenMinutes},
		{a.ReviewHours, b.ReviewHours}, {a.Reads, b.Reads}, {a.ReadBytes, b.ReadBytes}, {a.DailyTokens, b.DailyTokens},
	} {
		if l[1] > l[0] {
			return false
		}
	}
	return next.MaxLevel.rank() <= cur.MaxLevel.rank() && (next.ReviewMode == cur.ReviewMode || next.ReviewMode == ReviewEvery) &&
		subset(cur.DeniedPaths, next.DeniedPaths) && subset(next.PublicNames, cur.PublicNames) &&
		subset(next.LinkHosts, cur.LinkHosts) && (next.ExtraText == cur.ExtraText || next.ExtraText == "") && next.Model == cur.Model
}

// mayHaveRead reports whether a held answer may draw on one of the repositories. When nothing says what it could read,
// it may.
func mayHaveRead(ctx context.Context, tx *store.Tx, inquiryID string, repositories []string) (bool, error) {
	if len(repositories) == 0 {
		return false, nil
	}
	n, err := tx.Q.CountInquiryRepositoryUse(ctx, db.CountInquiryRepositoryUseParams{InquiryID: inquiryID,
		RepositoriesJson: jsonList(repositories)})
	return n.Known == 0 || n.Touched > 0, err
}

// endReaders ends the running inquiries of a space and closes its held answers that may draw on what is removed:
// the repositories, or, with denied, a path that may be in any of them. A running one may read whatever was allowed.
// A queued one stays, without its commits of those repositories: its next run pins them as they are then.
func (svc *Service) endReaders(ctx context.Context, tx *store.Tx, actor audit.Actor, open []db.Inquiry, removed []string, denied bool) error {
	if !denied && len(removed) == 0 {
		return nil
	}
	for _, r := range open {
		end := false
		switch State(r.State) {
		case Queued:
			if len(removed) > 0 {
				if err := tx.Q.DeleteInquiryRepositoryRevisions(ctx, db.DeleteInquiryRepositoryRevisionsParams{InquiryID: r.ID,
					RepositoriesJson: jsonList(removed)}); err != nil {
					return err
				}
			}
		case Running:
			end = true
		case AwaitingReview:
			var err error
			if end = denied; !end {
				if end, err = mayHaveRead(ctx, tx, r.ID, removed); err != nil {
					return err
				}
			}
		}
		if end {
			if err := svc.fail(ctx, tx, actor, &r, Withdrawn); err != nil {
				return err
			}
		}
	}
	return nil
}

// RepositoryRemovedTx is for a repository that is removed from its space, inside that transaction and before the row
// goes: the running inquiries of a space whose inquiries could read it end, and so do the held answers that may draw on
// it. closeReview may be nil: a release checks the state, so nothing is released either way. stop stops the runs that
// were running, after the commit; nil, or a stop that fails, leaves them to whoever stops the ones RunsNotAlive lists.
func RepositoryRemovedTx(ctx context.Context, tx *store.Tx, aw *audit.Writer, actor audit.Actor, spaceID, repositoryID string,
	closeReview CloseReview, stop StopRun,
) error {
	set, err := settingsOf(ctx, tx.Q, spaceID)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(set.Repositories, func(r Repository) bool { return r.RepositoryID == repositoryID }) {
		return nil
	}
	open, err := tx.Q.ListOpenInquiriesBySpace(ctx, spaceID)
	if err != nil {
		return err
	}
	svc := &Service{audit: aw, o: Options{CloseReview: closeReview, Log: slog.Default()}, stopRun: stop}
	return svc.endReaders(ctx, tx, actor, open, []string{repositoryID}, false)
}
