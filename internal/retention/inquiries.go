package retention

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// pruneInquiryRuns deletes central's recordings and transcripts of inquiry runs that ended InquiryDays ago.
func (svc *Service) pruneInquiryRuns(ctx context.Context, counts Counts) error {
	cutoff := sql.NullInt64{Int64: svc.o.Clock.Now().Add(-InquiryDays * 24 * time.Hour).UnixMicro(), Valid: true}
	details := map[string]any{"reason": "retention", "retention_days": InquiryDays}
	var errs []error
	if svc.o.DeleteRecording != nil {
		spaces := map[string]string{}
		n, err := svc.loop(ctx, func() ([]string, error) {
			rows, err := svc.s.R().RetainableInquiryRecordings(ctx, db.RetainableInquiryRecordingsParams{Cutoff: cutoff, Lim: svc.o.Batch})
			ids := make([]string, len(rows))
			for i, r := range rows {
				ids[i], spaces[r.ID] = r.ID, r.SpaceID
			}
			return ids, err
		}, func(id string) error { return svc.o.DeleteRecording(ctx, Actor, spaces[id], id, details) })
		counts[KindRecordings] += n
		errs = append(errs, err)
	}
	if svc.o.DeleteTranscript != nil {
		spaces := map[string]string{}
		n, err := svc.loop(ctx, func() ([]string, error) {
			rows, err := svc.s.R().RetainableInquiryTranscripts(ctx, db.RetainableInquiryTranscriptsParams{Cutoff: cutoff, Lim: svc.o.Batch})
			ids := make([]string, len(rows))
			for i, r := range rows {
				ids[i], spaces[r.RunID] = r.RunID, r.SpaceID
			}
			return ids, err
		}, func(id string) error { return svc.o.DeleteTranscript(ctx, Actor, spaces[id], id) })
		counts[KindTranscripts] += n
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}
