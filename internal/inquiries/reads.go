package inquiries

import (
	"context"
	"database/sql"
	"errors"
	"regexp"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/pathpolicy"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// Read records (ADR-0130 point 6). A tool call is one read, whatever it finds: its records are numbered from the next
// multiple of readStep. So the numbers go on in an inquiry's second run, and the last one says how many calls there were.
// A listing and a search without a hit are recorded without a path, which nothing can cite.
const (
	readStep = 1000
	// maxCallBytes is more than one tool result can hold.
	maxCallBytes = 1 << 20
)

var reObject = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

var (
	errRunOver   = apperr.New(apperr.CodeForbidden, "this inquiry is over or may no longer read anything")
	errReadsUsed = apperr.New(apperr.CodeRateLimited, "the inquiry has used up what it may read; answer with what you have, or decline")
	errChanged   = apperr.New(apperr.CodeConflict, "what may be read has changed; try again")
)

// NodeCall answers what the node asks for an authenticated inquiry run. Every call looks at the inquiry and its settings
// as they are then, so nothing is read on what held when the run started.
func (svc *Service) NodeCall(ctx context.Context, runID string, call proto.InquiryCall) (proto.InquiryReply, error) {
	var out proto.InquiryReply
	err := svc.s.W().TxNamed(ctx, "inquiries.node_call", func(tx *store.Tx) error {
		out = proto.InquiryReply{}
		r, err := tx.Q.GetInquiryByRun(ctx, runID)
		if errors.Is(err, sql.ErrNoRows) {
			return errRunOver
		} else if err != nil {
			return err
		}
		if _, err := current(ctx, tx, Ref{InquiryID: r.ID, RunID: runID}); errors.Is(err, ErrStale) {
			return errRunOver
		} else if err != nil {
			return err
		}
		set, ok, err := allowed(ctx, tx, r)
		if err != nil {
			return err
		}
		if !ok {
			return errRunOver
		}
		pins, err := pinsOf(ctx, tx, r.ID)
		if err != nil {
			return err
		}
		switch call.Op {
		case proto.InquirySources:
			out.Sources, err = sources(ctx, tx, set, pins)
		case proto.InquiryPin:
			err = pin(ctx, tx, r.ID, set, pins, call.Pins)
		case proto.InquiryScopeOp:
			out.Scope, err = scope(ctx, tx, r, set, pins)
		case proto.InquiryRecord:
			if call.Record == nil {
				return apperr.New(apperr.CodeInvalid, "nothing to record")
			}
			out.ReadID, err = recordReads(ctx, tx, r, runID, set, pins, *call.Record)
		default:
			err = apperr.New(apperr.CodeInvalid, "unknown operation")
		}
		return err
	})
	if err != nil {
		return proto.InquiryReply{}, err
	}
	return out, nil
}

func pinsOf(ctx context.Context, tx *store.Tx, id string) (map[string]string, error) {
	rows, err := tx.Q.ListInquiryRevisions(ctx, id)
	if err != nil {
		return nil, err
	}
	pins := map[string]string{}
	for _, r := range rows {
		pins[r.RepositoryID] = r.CommitID
	}
	return pins, nil
}

func (s Settings) repository(id string) (Repository, bool) {
	for _, r := range s.Repositories {
		if r.RepositoryID == id {
			return r, true
		}
	}
	return Repository{}, false
}

func sources(ctx context.Context, tx *store.Tx, set Settings, pins map[string]string) ([]proto.InquirySource, error) {
	out := []proto.InquirySource{}
	for _, r := range set.Repositories {
		c, err := tx.Q.GetSpaceRepository(ctx, db.GetSpaceRepositoryParams{ID: r.RepositoryID, SpaceID: set.SpaceID})
		if errors.Is(err, sql.ErrNoRows) {
			return nil, errChanged
		} else if err != nil {
			return nil, err
		}
		out = append(out, proto.InquirySource{Branch: r.Branch, Commit: pins[r.RepositoryID], Repository: proto.RepoSource{ID: c.ID, Name: c.Name,
			Path: c.Path, URL: c.Url, DefaultBranch: c.DefaultBranch, ClonePolicy: c.ClonePolicy, KnownHosts: c.KnownHosts}})
	}
	return out, nil
}

// pin keeps the commits an inquiry reads. A commit it is pinned to already never changes.
func pin(ctx context.Context, tx *store.Tx, id string, set Settings, pins map[string]string, revs []proto.InquiryRev) error {
	for _, v := range revs {
		if _, ok := set.repository(v.RepositoryID); !ok {
			return errChanged
		}
		if !reObject.MatchString(v.Commit) {
			return apperr.New(apperr.CodeInvalid, "not a commit ID")
		}
		if have := pins[v.RepositoryID]; have != "" && have != v.Commit {
			return apperr.New(apperr.CodeConflict, "the inquiry is pinned to another commit")
		}
		if err := tx.Q.PinInquiryRevision(ctx, db.PinInquiryRevisionParams{InquiryID: id, RepositoryID: v.RepositoryID, CommitID: v.Commit}); err != nil {
			return err
		}
		pins[v.RepositoryID] = v.Commit
	}
	return nil
}

func scope(ctx context.Context, tx *store.Tx, r db.Inquiry, set Settings, pins map[string]string) (*proto.InquiryScope, error) {
	t, err := tx.Q.InquiryReadTotals(ctx, r.ID)
	if err != nil {
		return nil, err
	}
	out := &proto.InquiryScope{Version: set.Version, Level: r.Level, DeniedPaths: set.DeniedPaths, Repositories: []proto.InquiryRepository{},
		ReadsLeft: max(set.Limits.Reads-t.LastSeq/readStep, 0), BytesLeft: max(set.Limits.ReadBytes-t.Bytes, 0)}
	for _, p := range set.Repositories {
		if commit := pins[p.RepositoryID]; commit != "" {
			out.Repositories = append(out.Repositories, proto.InquiryRepository{ID: p.RepositoryID, Label: p.PublicLabel, Commit: commit, ListedPaths: p.SummaryPaths})
		}
	}
	return out, nil
}

// recordReads records one tool call's reads, all of them or none, and returns the number of the first.
func recordReads(ctx context.Context, tx *store.Tx, r db.Inquiry, runID string, set Settings, pins map[string]string, in proto.InquiryReads) (int64, error) {
	repo, ok := set.repository(in.RepositoryID)
	if !ok || in.Version != set.Version {
		return 0, errChanged
	}
	if in.Commit == "" || pins[in.RepositoryID] != in.Commit {
		return 0, apperr.New(apperr.CodeForbidden, "not the commit the inquiry is pinned to")
	}
	policy, err := pathpolicy.New(r.Level, repo.SummaryPaths, set.DeniedPaths)
	if err != nil {
		return 0, err
	}
	bad := apperr.New(apperr.CodeInvalid, "not a read that can be recorded")
	kind, items := in.Kind, in.Items
	switch kind {
	case proto.ReadListing:
		if len(items) > 0 {
			return 0, bad
		}
		kind, items = proto.ReadFile, []proto.InquiryRead{{Bytes: in.Bytes}}
	case proto.ReadFile:
		if len(items) != 1 {
			return 0, bad
		}
	case proto.ReadSearch:
		if len(items) == 0 {
			items = []proto.InquiryRead{{}}
		}
	default:
		return 0, bad
	}
	if len(items) > readStep {
		return 0, bad
	}
	var bytes int64
	for _, it := range items {
		if it.Bytes < 0 || it.Bytes > maxCallBytes {
			return 0, bad
		}
		bytes += it.Bytes
		if len(in.Items) == 0 {
			continue
		}
		if err := policy.Check(it.Path); err != nil {
			return 0, apperr.New(apperr.CodeForbidden, "%s", err)
		}
		// An empty file has no lines: 0 to 0.
		if !reObject.MatchString(it.BlobID) || it.LineFrom < 0 || it.LineTo < it.LineFrom || it.LineFrom == 0 && it.LineTo != 0 {
			return 0, bad
		}
	}
	t, err := tx.Q.InquiryReadTotals(ctx, r.ID)
	if err != nil {
		return 0, err
	}
	calls := t.LastSeq / readStep
	if calls >= set.Limits.Reads || t.Bytes+bytes > set.Limits.ReadBytes {
		return 0, errReadsUsed
	}
	first := (calls + 1) * readStep
	for i, it := range items {
		if err := tx.Q.InsertInquiryRead(ctx, db.InsertInquiryReadParams{InquiryID: r.ID, Seq: first + int64(i), RunID: runID, Kind: kind,
			RepositoryID: in.RepositoryID, Path: it.Path, CommitID: in.Commit, BlobID: it.BlobID, LineFrom: it.LineFrom, LineTo: it.LineTo,
			Bytes: it.Bytes, CreatedAt: tx.NowMicros()}); err != nil {
			return 0, err
		}
	}
	return first, nil
}
