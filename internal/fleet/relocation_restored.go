package fleet

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/changefeed"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// A restore of central brings back relocations as they were at the backup, while the nodes went on (ADR-0037). A node
// sends its reports of the last week again whenever it connects, so a relocation that was in progress would go on where
// the backup left it: move the assignment to a copy that is old by now and delete a folder with newer work.

// RestoreGenerationStep is how far a restore raises every space's lease generation (backup.LeaseGenerationStep).
const RestoreGenerationStep = 1_000_000

// endedByRestore is the reason recorded on a relocation that a restore ended.
const endedByRestore = "ended by a restore: central was restored from a backup that was taken during this relocation, which may have gone on afterwards"

// RestoreTx ends every relocation that is in progress in the restored data. The space stays on the node it has there, no
// late report is accepted for the relocation, and nothing is sent to either node: both keep their folders, which are listed
// (source state kept) until someone has looked into them. It also notes the lease generation each space had in the backup
// (nodeLastLeasesTx). It runs in the restore's transaction, after the lease generations were raised.
func RestoreTx(ctx context.Context, tx *store.Tx, aw *audit.Writer, ch *changefeed.Recorder) (int64, error) {
	if err := tx.Q.DeleteRestoredSpaces(ctx); err != nil {
		return 0, err
	}
	if err := tx.Q.InsertRestoredSpaces(ctx, RestoreGenerationStep); err != nil {
		return 0, err
	}
	rows, err := tx.Q.ListActiveRelocations(ctx)
	if err != nil {
		return 0, err
	}
	for _, r := range rows {
		if _, err := tx.Q.UpdateRelocationStep(ctx, db.UpdateRelocationStepParams{State: RelocCancelled, Error: endedByRestore, Now: tx.NowMicros(),
			FinishedAt: sql.NullInt64{Int64: tx.NowMicros(), Valid: true}, ID: r.ID, Version: r.Version}); err != nil {
			return 0, err
		}
		if r.Mode != RelocPrecheck { // a precheck moves nothing
			if err := tx.Q.SetRelocationSource(ctx, db.SetRelocationSourceParams{SourceState: "kept", Now: tx.NowMicros(), ID: r.ID}); err != nil {
				return 0, err
			}
			if _, err := tx.Q.SetSpaceDesiredNode(ctx, db.SetSpaceDesiredNodeParams{Now: tx.NowMicros(), ID: r.SpaceID}); err != nil {
				return 0, err
			}
			if err := ch.Record(ctx, tx, r.SpaceID, "space", r.SpaceID, changefeed.Updated, 0); err != nil {
				return 0, err
			}
		}
		if err := ch.Record(ctx, tx, r.SpaceID, "relocation", r.ID, changefeed.Updated, 0); err != nil {
			return 0, err
		}
		if _, err := aw.Append(ctx, tx, audit.Event{Actor: audit.System, Action: "relocation.cancelled", Target: audit.Target{Type: "space", ID: r.SpaceID},
			Details: map[string]any{"relocation_id": r.ID, "mode": r.Mode, "from_state": r.State, "reason": endedByRestore}}); err != nil {
			return 0, err
		}
	}
	return int64(len(rows)), nil
}

// restoredSince reports whether central was restored from a backup after the relocation was started. Moves made after the
// backup, also one that brought the space back to the source, are then unknown here. The start counts and not the end: the
// end may be a late report from before the restore. A notice that can't be read counts.
func restoredSince(ctx context.Context, q *db.Queries, r db.Relocation) (bool, error) {
	s, err := q.GetSetting(ctx, settingRestored)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	var notice struct {
		AppliedAt time.Time `json:"applied_at"`
	}
	if json.Unmarshal([]byte(s.Value), &notice) != nil || notice.AppliedAt.IsZero() {
		return true, nil //nolint:nilerr // without its time, every relocation counts as from before the restore
	}
	return r.CreatedAt <= notice.AppliedAt.UnixMicro(), nil
}

// clearRestoredTx takes a relocation that a restore ended off the list of folders to look into. It asks no node anything.
func (svc *Service) clearRestoredTx(ctx context.Context, tx *store.Tx, r db.Relocation, actor audit.Actor) error {
	if err := tx.Q.SetRelocationSource(ctx, db.SetRelocationSourceParams{Now: tx.NowMicros(), ID: r.ID}); err != nil {
		return err
	}
	if err := svc.record(ctx, tx, r.SpaceID, "relocation", r.ID, "updated", r.Version+1); err != nil {
		return err
	}
	_, err := svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: "relocation.folders_reviewed", Target: audit.Target{Type: "space", ID: r.SpaceID},
		Details: map[string]any{"relocation_id": r.ID}})
	return err
}

// DismissNewerWorkInput names the nodes whose note of newer work is dealt with.
type DismissNewerWorkInput struct {
	NodeIDs []string `json:"node_ids" minItems:"1" maxItems:"100" doc:"Nodes from the space's newer_node_ids"`
}

// DismissNewerWork ends the note that these nodes have newer work of the space, once a person has copied it or found that
// it is not needed. It asks no node anything and touches no folder; a node that reports a later lease is named again.
func (svc *Service) DismissNewerWork(ctx context.Context, actor audit.Actor, spaceID string, in DismissNewerWorkInput) (*Space, error) {
	err := svc.s.W().TxNamed(ctx, "fleet.newer_work_dismiss", func(tx *store.Tx) error {
		if _, err := tx.Q.GetSpace(ctx, spaceID); errors.Is(err, sql.ErrNoRows) {
			return errSpaceNotFound
		} else if err != nil {
			return err
		}
		var dismissed []string
		for _, n := range in.NodeIDs {
			changed, err := tx.Q.DismissRestoredSpaceNode(ctx, db.DismissRestoredSpaceNodeParams{SpaceID: spaceID, NodeID: n})
			if err != nil {
				return err
			}
			if changed > 0 {
				dismissed = append(dismissed, n)
			}
		}
		if len(dismissed) == 0 {
			return apperr.New(apperr.CodeNotFound, "nothing was dismissed: the space has no note of newer work for these nodes (name them by ID, as in newer_node_ids)")
		}
		if err := svc.record(ctx, tx, spaceID, "space", spaceID, "updated", 0); err != nil {
			return err
		}
		_, err := svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: "relocation.newer_work_dismissed", Target: audit.Target{Type: "space", ID: spaceID},
			Details: map[string]any{"node_ids": dismissed}})
		return err
	})
	if err != nil {
		return nil, err
	}
	return svc.GetSpace(ctx, spaceID)
}

// nodeLastLeasesTx learns from a connecting node which spaces it had after the backup that central was restored from. A
// generation above the backup's was granted after it, and one below the restore's step before the restore; the highest one
// is where the space was last. A node names only spaces whose folder it still has, so an entry goes with the folder.
func (svc *Service) nodeLastLeasesTx(ctx context.Context, tx *store.Tx, nodeID string, last []proto.LastLease) error {
	rows, err := tx.Q.ListRestoredSpaces(ctx)
	if err != nil || len(rows) == 0 {
		return err
	}
	had := make(map[string]int64, len(last))
	for _, l := range last {
		had[l.SpaceID] = l.Generation
	}
	for _, r := range rows {
		g, ok := had[r.SpaceID]
		var changed int64
		switch {
		case ok && g > r.Generation && g < r.Generation+RestoreGenerationStep:
			changed, err = tx.Q.SetRestoredSpaceNode(ctx, db.SetRestoredSpaceNodeParams{SpaceID: r.SpaceID, NodeID: nodeID, Generation: g})
		case !ok:
			changed, err = tx.Q.DeleteRestoredSpaceNode(ctx, db.DeleteRestoredSpaceNodeParams{SpaceID: r.SpaceID, NodeID: nodeID})
		}
		if err != nil {
			return err
		}
		if changed == 0 {
			continue
		}
		if err := svc.record(ctx, tx, r.SpaceID, "space", r.SpaceID, "updated", 0); err != nil {
			return err
		}
	}
	return nil
}

// newerNodeMovedTx dismisses where the newer work was once a relocation carried that folder away or its prepare put it aside.
func newerNodeMovedTx(ctx context.Context, tx *store.Tx, r db.Relocation) error {
	nodes := []string{r.DestNodeID}
	if r.Mode == RelocClean { // a source that was not available carried nothing
		nodes = append(nodes, r.SourceNodeID)
	}
	for _, n := range nodes {
		if _, err := tx.Q.DismissRestoredSpaceNode(ctx, db.DismissRestoredSpaceNodeParams{SpaceID: r.SpaceID, NodeID: n}); err != nil {
			return err
		}
	}
	return nil
}

// newerNodes are the nodes that had the space after the backup that central was restored from, and later than the node it
// is on now did; the one with the highest lease generation first. A node can report any generation, so all are named.
func newerNodes(ctx context.Context, q *db.Queries, sp db.Space) []string {
	rows, err := q.ListRestoredSpaceNodes(ctx, sp.ID)
	if err != nil {
		return nil
	}
	var own int64
	for _, r := range rows {
		if r.NodeID == sp.NodeID {
			own = r.Generation
		}
	}
	var ids []string
	for _, r := range rows {
		if r.NodeID != sp.NodeID && r.Dismissed == 0 && r.Generation > own {
			ids = append(ids, r.NodeID)
		}
	}
	return ids
}
