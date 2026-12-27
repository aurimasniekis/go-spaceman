package inquiries

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/harness"
	"github.com/aurimasniekis/go-spaceman/internal/pathpolicy"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// Review modes.
const (
	ReviewHeld  = "held"  // a person reviews the answers the scan holds
	ReviewEvery = "every" // a person reviews every answer
)

// Limits bound a space's inquiries.
type Limits struct {
	Running     int64 `json:"running"`
	Unfinished  int64 `json:"unfinished"`
	Held        int64 `json:"held"`
	HeldToken   int64 `json:"held_per_token"`
	HourlyToken int64 `json:"hourly_per_token"`
	Daily       int64 `json:"daily"`
	RunMinutes  int64 `json:"run_minutes"`
	OpenMinutes int64 `json:"open_minutes"`
	ReviewHours int64 `json:"review_hours"`
	Reads       int64 `json:"reads"`
	ReadBytes   int64 `json:"read_bytes"`
	// DailyTokens has no default: 0 is not set, and the switch can't be turned on.
	DailyTokens int64 `json:"daily_tokens" doc:"Tokens the space's inquiries may use in 24 hours, applied late. 0: not set, and inquiries can't be turned on"`
}

// DefaultLimits are ADR-0130's.
func DefaultLimits() Limits {
	return Limits{Running: 1, Unfinished: 10, Held: 5, HeldToken: 2, HourlyToken: 10, Daily: 30, RunMinutes: 10, OpenMinutes: 60,
		ReviewHours: 72, Reads: 80, ReadBytes: 600 << 10}
}

// runningPerNode is the installation's limit of inquiries running on one node.
const runningPerNode = 2

// Repository is one the space's inquiries may read.
type Repository struct {
	RepositoryID string   `json:"repository_id"`
	Branch       string   `json:"branch"`
	PublicLabel  string   `json:"public_label" doc:"The name answers and evidence use instead of the repository's"`
	SummaryPaths []string `json:"summary_paths" doc:"Files and folders readable at every level: * and ? within a name, a folder for everything in it. A folder opens the configuration files in it too"`
}

// Settings are a space's inquiry settings.
type Settings struct {
	SpaceID      string       `json:"space_id"`
	Enabled      bool         `json:"enabled"`
	MaxLevel     Level        `json:"max_level" enum:"project_summary,documentation,technical_read_only"`
	ReviewMode   string       `json:"review_mode" enum:"held,every"`
	Limits       Limits       `json:"limits"`
	Repositories []Repository `json:"repositories"`
	ExtraText    string       `json:"extra_text"`
	DeniedPaths  []string     `json:"denied_paths"`
	PublicNames  []string     `json:"public_names"`
	LinkHosts    []string     `json:"link_hosts"`
	Model        string       `json:"model"`
	// Version is 0 while nothing was ever set.
	Version int64 `json:"version"`
}

// DefaultSettings are those of a space nobody has set up: off.
func DefaultSettings(spaceID string) Settings {
	return Settings{SpaceID: spaceID, MaxLevel: ProjectSummary, ReviewMode: ReviewHeld, Limits: DefaultLimits(),
		Repositories: []Repository{}, DeniedPaths: []string{}, PublicNames: []string{}, LinkHosts: []string{}}
}

var linkHost = regexp.MustCompile(`^(?i)(?:[a-z0-9](?:[a-z0-9-]*[a-z0-9])?\.)+[a-z][a-z0-9-]*$`)

var publicLabel = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)

const (
	maxRepositories = 20
	maxListEntries  = 200
	maxEntry        = 500
	maxExtraText    = 8000
)

func (s *Settings) validate() error {
	var v apperr.Validation
	if s.MaxLevel.rank() == 0 {
		v.Add("max_level", "is not a level")
	}
	if s.ReviewMode != ReviewHeld && s.ReviewMode != ReviewEvery {
		v.Add("review_mode", "must be held or every")
	}
	l := s.Limits
	for _, f := range []struct {
		name   string
		n, max int64
	}{
		{"running", l.Running, 10}, {"unfinished", l.Unfinished, 100}, {"held", l.Held, 100}, {"held_per_token", l.HeldToken, 100},
		{"hourly_per_token", l.HourlyToken, 1000}, {"daily", l.Daily, 10_000}, {"run_minutes", l.RunMinutes, 60},
		{"open_minutes", l.OpenMinutes, 24 * 60}, {"review_hours", l.ReviewHours, 30 * 24}, {"reads", l.Reads, 1000},
		{"read_bytes", l.ReadBytes, 10 << 20},
	} {
		if f.n < 1 || f.n > f.max {
			v.Add("limits."+f.name, "must be between 1 and %d", f.max)
		}
	}
	if l.DailyTokens < 0 {
		v.Add("limits.daily_tokens", "must not be negative")
	}
	if utf8.RuneCountInString(s.ExtraText) > maxExtraText {
		v.Add("extra_text", "at most %d characters", maxExtraText)
	}
	if s.Model != "" && !harness.ClaudeInquiryModelOK(s.Model) {
		v.Add("model", "is not a model name")
	}
	list := func(field string, l []string) {
		if len(l) > maxListEntries {
			v.Add(field, "at most %d entries", maxListEntries)
			return
		}
		for _, e := range l {
			if strings.TrimSpace(e) == "" || len(e) > maxEntry {
				v.Add(field, "an entry is empty or longer than %d bytes", maxEntry)
				return
			}
		}
	}
	list("denied_paths", s.DeniedPaths)
	list("public_names", s.PublicNames)
	list("link_hosts", s.LinkHosts)
	for _, h := range s.LinkHosts {
		if !linkHost.MatchString(h) {
			v.Add("link_hosts", "an entry is a host name such as docs.example.com, without a scheme, port or path")
			break
		}
	}
	paths := func(field string, l []string) {
		for _, e := range l {
			if err := pathpolicy.ValidEntry(e); err != nil {
				v.Add(field, "%s", err)
				return
			}
		}
	}
	paths("denied_paths", s.DeniedPaths)
	if len(s.Repositories) > maxRepositories {
		v.Add("repositories", "at most %d", maxRepositories)
	}
	ids, labels := map[string]bool{}, map[string]bool{}
	for _, r := range s.Repositories {
		if r.Branch == "" || len(r.Branch) > 200 || strings.HasPrefix(r.Branch, "-") {
			v.Add("repositories", "a branch is empty, too long or starts with a dash")
		}
		label := strings.ToLower(r.PublicLabel)
		if !publicLabel.MatchString(r.PublicLabel) || labels[label] {
			v.Add("repositories", "public labels are unique and made of letters, digits, '.', '_' and '-'")
		}
		if ids[r.RepositoryID] {
			v.Add("repositories", "a repository is listed twice")
		}
		ids[r.RepositoryID], labels[label] = true, true
		list("repositories.summary_paths", r.SummaryPaths)
		paths("repositories.summary_paths", r.SummaryPaths)
	}
	return v.Err()
}

func jsonList(l []string) string {
	if l == nil {
		l = []string{}
	}
	b, _ := json.Marshal(l)
	return string(b)
}

func parseList(s string) []string {
	l := []string{}
	_ = json.Unmarshal([]byte(s), &l)
	return l
}

func settingsFrom(r db.InquirySetting, repos []db.InquiryRepository) Settings {
	s := Settings{SpaceID: r.SpaceID, Enabled: r.Enabled == 1, MaxLevel: Level(r.MaxLevel), ReviewMode: r.ReviewMode,
		Limits: Limits{Running: r.RunningMax, Unfinished: r.UnfinishedMax, Held: r.HeldMax, HeldToken: r.HeldTokenMax,
			HourlyToken: r.HourlyTokenMax, Daily: r.DailyMax, RunMinutes: r.RunMinutes, OpenMinutes: r.OpenMinutes,
			ReviewHours: r.ReviewHours, Reads: r.ReadsMax, ReadBytes: r.ReadBytesMax, DailyTokens: r.DailyTokensMax.Int64},
		Repositories: []Repository{}, ExtraText: r.ExtraText, DeniedPaths: parseList(r.DeniedPathsJson),
		PublicNames: parseList(r.PublicNamesJson), LinkHosts: parseList(r.LinkHostsJson), Model: r.Model, Version: r.Version}
	for _, p := range repos {
		s.Repositories = append(s.Repositories, Repository{RepositoryID: p.RepositoryID, Branch: p.Branch, PublicLabel: p.PublicLabel,
			SummaryPaths: parseList(p.SummaryPathsJson)})
	}
	return s
}

func settingsOf(ctx context.Context, q *db.Queries, spaceID string) (Settings, error) {
	r, err := q.GetInquirySettings(ctx, spaceID)
	if errors.Is(err, sql.ErrNoRows) {
		return DefaultSettings(spaceID), nil
	} else if err != nil {
		return Settings{}, err
	}
	repos, err := q.ListInquiryRepositories(ctx, spaceID)
	if err != nil {
		return Settings{}, err
	}
	return settingsFrom(r, repos), nil
}

// GetSettings returns a space's settings.
func (svc *Service) GetSettings(ctx context.Context, spaceID string) (Settings, error) {
	return settingsOf(ctx, svc.s.R(), spaceID)
}

// SetSettings replaces a space's settings; in.Version is the version being replaced. Only an installation
// administrator may call it (SM-INQ-001). Turning inquiries off ends every unfinished one; lowering the level ends the
// running and held ones above it and lowers the queued ones; removing a repository, its branch or a listed path, or
// denying a further path, ends the running ones and the held ones that may draw on it; a queued one forgets the commit
// it was pinned to of a repository so narrowed. All of it happens in the one transaction. The gate is asked to turn inquiries on or to widen them, never to narrow them or turn them off.
func (svc *Service) SetSettings(ctx context.Context, actor audit.Actor, in Settings) (Settings, error) {
	if err := in.validate(); err != nil {
		return Settings{}, err
	}
	err := svc.s.W().TxNamed(ctx, "inquiries.settings", func(tx *store.Tx) error {
		sp, err := tx.Q.GetSpace(ctx, in.SpaceID)
		if errors.Is(err, sql.ErrNoRows) {
			return apperr.New(apperr.CodeNotFound, "space not found")
		} else if err != nil {
			return err
		}
		cur, err := settingsOf(ctx, tx.Q, in.SpaceID)
		if err != nil {
			return err
		}
		if cur.Version != in.Version {
			return apperr.New(apperr.CodeConflict, "the inquiry settings changed (version %d, not %d)", cur.Version, in.Version)
		}
		for _, r := range in.Repositories {
			n, err := tx.Q.CountSpaceRepository(ctx, db.CountSpaceRepositoryParams{ID: r.RepositoryID, SpaceID: in.SpaceID})
			if err != nil {
				return err
			}
			if n == 0 {
				return apperr.New(apperr.CodeInvalid, "repository %q is not one of the space's", r.RepositoryID)
			}
		}
		if in.Enabled {
			if sp.State == "archived" {
				return apperr.New(apperr.CodePrecondition, "the space is archived")
			}
			if in.Limits.DailyTokens <= 0 {
				return apperr.New(apperr.CodePrecondition, "set the daily token allowance before turning inquiries on")
			}
			if in.Model == "" {
				return apperr.New(apperr.CodePrecondition, "choose the model before turning inquiries on")
			}
			if !cur.Enabled || !narrows(cur, in) {
				if err := svc.gate(ctx, tx, in.SpaceID, ""); err != nil {
					return err
				}
			}
		}
		l := in.Limits
		enabled := int64(0)
		if in.Enabled {
			enabled = 1
		}
		if err := tx.Q.UpsertInquirySettings(ctx, db.UpsertInquirySettingsParams{SpaceID: in.SpaceID, Enabled: enabled,
			MaxLevel: string(in.MaxLevel), ReviewMode: in.ReviewMode, RunningMax: l.Running, UnfinishedMax: l.Unfinished, HeldMax: l.Held,
			HeldTokenMax: l.HeldToken, HourlyTokenMax: l.HourlyToken, DailyMax: l.Daily, RunMinutes: l.RunMinutes,
			OpenMinutes: l.OpenMinutes, ReviewHours: l.ReviewHours, ReadsMax: l.Reads, ReadBytesMax: l.ReadBytes,
			DailyTokensMax: sql.NullInt64{Int64: l.DailyTokens, Valid: l.DailyTokens > 0}, ExtraText: in.ExtraText,
			DeniedPathsJson: jsonList(in.DeniedPaths), PublicNamesJson: jsonList(in.PublicNames), LinkHostsJson: jsonList(in.LinkHosts),
			Model: in.Model, Version: cur.Version + 1, UpdatedAt: tx.NowMicros(), UpdatedBy: actor.ID}); err != nil {
			return err
		}
		if err := tx.Q.DeleteInquiryRepositories(ctx, in.SpaceID); err != nil {
			return err
		}
		for _, r := range in.Repositories {
			if err := tx.Q.InsertInquiryRepository(ctx, db.InsertInquiryRepositoryParams{SpaceID: in.SpaceID, RepositoryID: r.RepositoryID,
				Branch: r.Branch, PublicLabel: r.PublicLabel, SummaryPathsJson: jsonList(r.SummaryPaths)}); err != nil {
				return err
			}
		}
		open, err := tx.Q.ListOpenInquiriesBySpace(ctx, in.SpaceID)
		if err != nil {
			return err
		}
		kept := open[:0]
		for _, r := range open {
			above := Level(r.Level).rank() > in.MaxLevel.rank()
			switch {
			case !in.Enabled || (above && State(r.State) != Queued):
				if err := svc.fail(ctx, tx, actor, &r, Withdrawn); err != nil {
					return err
				}
			case above:
				r.Level = string(in.MaxLevel)
				if err := save(ctx, tx, &r); err != nil {
					return err
				}
				kept = append(kept, r)
			default:
				kept = append(kept, r)
			}
		}
		if err := svc.endReaders(ctx, tx, actor, kept, removedRepositories(cur.Repositories, in.Repositories),
			!subset(in.DeniedPaths, cur.DeniedPaths)); err != nil {
			return err
		}
		_, err = svc.audit.Append(ctx, tx, audit.Event{Actor: actor, Action: "inquiry.settings_updated", Target: audit.Target{Type: "space", ID: in.SpaceID},
			Details: map[string]any{"enabled": in.Enabled, "max_level": string(in.MaxLevel), "review_mode": in.ReviewMode,
				"repositories": len(in.Repositories)}})
		return err
	})
	if err != nil {
		return Settings{}, err
	}
	return svc.GetSettings(ctx, in.SpaceID)
}
