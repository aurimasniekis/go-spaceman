// Package instanceprune answers a node that asks which ended agent instances' folders it may delete (ADR-0126,
// instance.prune_check). It only reads. Every doubt keeps a folder: an instance central has no run of (a restored backup,
// a folder of another space), a transcript that is not stored whole, an error.
package instanceprune

import (
	"context"
	"database/sql"
	"log/slog"
	"slices"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/dream"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// Service answers prune checks.
type Service struct {
	s   *store.Store
	log *slog.Logger
}

// New returns the service.
func New(s *store.Store, log *slog.Logger) *Service { return &Service{s: s, log: log} }

// Check decides about every instance of a validated check from node nodeID.
func (svc *Service) Check(ctx context.Context, nodeID string, req proto.InstancePruneCheck) proto.InstancePruneVerdict {
	out := proto.InstancePruneVerdict{CheckID: req.CheckID, SpaceID: req.SpaceID, Instances: make([]proto.InstanceVerdict, 0, len(req.Instances))}
	keepAll := func(reason string) proto.InstancePruneVerdict {
		for _, id := range req.Instances {
			out.Instances = append(out.Instances, proto.InstanceVerdict{InstanceID: id, Reason: reason})
		}
		return out
	}
	placed, err := svc.placed(ctx, req.SpaceID, nodeID)
	if err != nil {
		svc.log.Warn("instance prune check", slog.String("space.id", req.SpaceID), slog.Any("error", err))
		return keepAll(proto.PruneKeepError)
	}
	if !placed {
		return keepAll(proto.PruneKeepNotPlaced)
	}
	dreams, err := svc.s.R().ListDreamConfigs(ctx, req.SpaceID)
	if err != nil {
		return keepAll(proto.PruneKeepError)
	}
	readers, err := dream.ScheduledReaders(ctx, svc.s.R(), dreams)
	if err != nil {
		return keepAll(proto.PruneKeepError)
	}
	cutoff := svc.s.Now().Add(-time.Duration(req.RetentionNS)).UnixMicro()
	for _, id := range req.Instances {
		v, err := svc.instance(ctx, req.SpaceID, id, cutoff, req.Scratch, dreams, readers)
		if err != nil {
			svc.log.Warn("instance prune check", slog.String("space.id", req.SpaceID), slog.String("instance.id", id), slog.Any("error", err))
			v = proto.InstanceVerdict{Reason: proto.PruneKeepError}
		}
		v.InstanceID = id
		if !v.Prune {
			v.Transcripts, v.Dreams, v.DreamIntervalHours = nil, nil, 0
		}
		out.Instances = append(out.Instances, v)
	}
	return out
}

// placed reports whether the space is pinned to the node, not about to move, and leased to it.
func (svc *Service) placed(ctx context.Context, spaceID, nodeID string) (bool, error) {
	var n int
	err := svc.s.ReadDB().QueryRowContext(ctx, `SELECT count(*) FROM spaces s JOIN execution_leases l ON l.space_id = s.id
		WHERE s.id = ? AND s.node_id = ? AND coalesce(s.desired_node_id, s.node_id) = s.node_id AND l.node_id = s.node_id AND l.state = 'active'`,
		spaceID, nodeID).Scan(&n)
	return n == 1, err
}

func keep(reason string) (proto.InstanceVerdict, error) {
	return proto.InstanceVerdict{Reason: reason}, nil
}

func (svc *Service) instance(ctx context.Context, spaceID, id string, cutoff int64, scratch bool, dreams []db.DreamConfig, readers []dream.Reader) (proto.InstanceVerdict, error) {
	// The end check of event waits (ADR-0123 §9.3) says whether the instance has ended for good.
	c, err := svc.s.R().InstanceEndCheck(ctx, db.InstanceEndCheckParams{SpaceID: spaceID, InstanceID: id})
	switch {
	case err != nil:
		return proto.InstanceVerdict{}, err
	case c.Control > 0:
		return keep(proto.PruneKeepControl)
	case c.Live > 0 || c.LimitWaits > 0 || c.Switches > 0 || c.Relocations > 0:
		return keep(proto.PruneKeepActive)
	case c.KbSessions > 0:
		return keep(proto.PruneKeepKB)
	case slices.ContainsFunc(dreams, func(d db.DreamConfig) bool { return d.InstanceID == id }):
		return keep(proto.PruneKeepDreamer)
	}
	var tasks int
	if err := svc.s.ReadDB().QueryRowContext(ctx, `SELECT count(*) FROM tasks WHERE space_id = ? AND status NOT IN ('done', 'failed', 'cancelled')
		AND assignee_run IN (SELECT id FROM runs WHERE space_id = ? AND instance_id = ?)`, spaceID, spaceID, id).Scan(&tasks); err != nil {
		return proto.InstanceVerdict{}, err
	}
	if tasks > 0 {
		return keep(proto.PruneKeepTask)
	}
	if scratch {
		return svc.ended(ctx, spaceID, id, cutoff)
	}
	return svc.runs(ctx, spaceID, id, cutoff, readers)
}

// ended answers a scratch check of an instance nothing of SpaceMan's will resume and no unfinished task holds: whether
// its work is over for good. Unlike a folder's deletion it waits for no retention once the task is done or cancelled.
func (svc *Service) ended(ctx context.Context, spaceID, id string, cutoff int64) (proto.InstanceVerdict, error) {
	var runs, finished int
	var last int64
	if err := svc.s.ReadDB().QueryRowContext(ctx, `SELECT count(*), coalesce(max(coalesce(ended_at, updated_at)), 0),
		(SELECT count(*) FROM tasks WHERE space_id = ? AND status IN ('done', 'cancelled')
			AND assignee_run IN (SELECT id FROM runs WHERE space_id = ? AND instance_id = ?))
		FROM runs WHERE space_id = ? AND instance_id = ?`, spaceID, spaceID, id, spaceID, id).Scan(&runs, &last, &finished); err != nil {
		return proto.InstanceVerdict{}, err
	}
	if runs == 0 {
		return keep(proto.PruneKeepUnknown)
	}
	return proto.InstanceVerdict{Prune: true, Final: finished > 0 || last < cutoff}, nil
}

// runs checks when the instance's last run ended and that central holds the transcripts of its runs. A run without a
// transcript record is no reason to keep the folder by itself (it may have failed before its session began): the node keeps
// a folder with a transcript that is not in the verdict.
func (svc *Service) runs(ctx context.Context, spaceID, id string, cutoff int64, readers []dream.Reader) (proto.InstanceVerdict, error) {
	rows, err := svc.s.ReadDB().QueryContext(ctx, `SELECT r.role, r.harness, r.session_id, coalesce(r.ended_at, r.updated_at), t.state, t.size, t.truncated, t.sha256
		FROM runs r LEFT JOIN run_transcripts t ON t.run_id = r.id WHERE r.space_id = ? AND r.instance_id = ? LIMIT ?`,
		spaceID, id, proto.InstancePruneMaxRuns+1)
	if err != nil {
		return proto.InstanceVerdict{}, err
	}
	defer rows.Close()
	out := proto.InstanceVerdict{Prune: true}
	var n int
	var last int64
	reason := ""
	stored := map[string]int64{}
	for rows.Next() {
		var role, harness, session string
		var ended int64
		var state, sha sql.NullString
		var size, truncated sql.NullInt64
		if err := rows.Scan(&role, &harness, &session, &ended, &state, &size, &truncated, &sha); err != nil {
			return proto.InstanceVerdict{}, err
		}
		n++
		last = max(last, ended)
		switch {
		case harness != "claude-code":
			reason = proto.PruneKeepUnsupported
		case truncated.Int64 == 1:
			reason = proto.PruneKeepTruncated
		case state.Valid && sha.String == "", state.String == "receiving", state.String == "failed":
			// Not whole at central. A deleted one keeps the hash it got when it was stored: retention or an operator deleted it.
			reason = proto.PruneKeepTranscript
		case state.Valid:
			stored[session] = max(stored[session], size.Int64)
		}
		for _, d := range readers {
			if d.Reads(role) && !slices.Contains(out.Dreams, d.ConfigID) {
				out.Dreams = append(out.Dreams, d.ConfigID)
				out.DreamIntervalHours = max(out.DreamIntervalHours, d.IntervalHours)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return proto.InstanceVerdict{}, err
	}
	switch {
	case n == 0:
		return keep(proto.PruneKeepUnknown)
	case n > proto.InstancePruneMaxRuns:
		return keep(proto.PruneKeepTooManyRuns)
	case last >= cutoff:
		return keep(proto.PruneKeepRecent)
	case reason != "":
		return keep(reason)
	}
	for s, size := range stored {
		if s != "" {
			out.Transcripts = append(out.Transcripts, proto.StoredTranscript{SessionID: s, Bytes: size})
		}
	}
	return out, nil
}
