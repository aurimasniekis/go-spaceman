package agent

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// Finding a dream's evidence (ADR-0027). A busy space has far more instance folders than one dream can look at, so the
// journal says where to look: a transcript changes only while its run does, so the instances are walked in the order of
// their runs' last change, those with a run that has not ended first, until nothing older can be newer than what was
// already found. With an age limit (dream_unread_retention), a transcript no dream has read that is older is skipped: its
// position moves to its end, it no longer holds the instance's folder, and the dream says how many there were.
//
// A transcript's age counts from its last write, but never from before the limit was first applied on this journal, so
// that an upgrade, or turning the limit on, does not skip the whole backlog at once. Time the agent did not run does not
// count either: the journal notes that it runs, and after a gap of more than a day the count starts anew. And the limit
// is never shorter than two of the dream's intervals plus a day, where the node knows the interval, so that one failed
// dream of a long schedule costs nothing.

// The bounds of the walk. Variables for tests.
var (
	// dreamInstanceEntries bounds the entries looked at in one instance's folder.
	dreamInstanceEntries = 5000
	// dreamWalkEntries bounds the entries one dream looks at for evidence, and once more for transcripts to skip.
	dreamWalkEntries = 100000
)

// dreamClockSlack allows a transcript to be written a little after its run's last journaled change.
const dreamClockSlack = 10 * time.Minute

// dreamLimitGap is the longest time between two notes of the running agent after which the age limit's count goes on. A
// longer one is time the agent did not run, or a clock that jumped ahead.
const dreamLimitGap = 24 * time.Hour

type evidenceFile struct {
	role, rel, abs string
	from, size     int64
	mod            int64
}

type evidenceInstance struct {
	id, role string
	last     int64 // the last change of its runs, microseconds
	live     bool  // a run of it has not ended
}

// evidenceInstances lists the space's instances by their journaled runs, live ones first and then the last changed first.
// An instance that had an inquiry run is not among them: its transcripts are never evidence, whatever roles a dream reads
// (SM-INQ-019).
func (j *Journal) evidenceInstances(ctx context.Context, spaceID string) ([]evidenceInstance, error) {
	rows, err := j.s.ReadDB().QueryContext(ctx, `SELECT instance_id, role, max(updated_at), sum(state NOT IN ('exited', 'failed', 'lost'))
		FROM runs WHERE space_id = ? AND instance_id != '' AND instance_id NOT IN (SELECT instance_id FROM runs WHERE kind = ?)
		GROUP BY instance_id ORDER BY sum(state NOT IN ('exited', 'failed', 'lost')) > 0 DESC, max(updated_at) DESC, instance_id`, spaceID, proto.KindInquiry)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []evidenceInstance
	for rows.Next() {
		var i evidenceInstance
		var live int
		if err := rows.Scan(&i.id, &i.role, &i.last, &live); err != nil {
			return nil, err
		}
		i.live = live > 0
		out = append(out, i)
	}
	return out, rows.Err()
}

// walkTranscripts calls f for the transcripts in an instance's folder under instances, level by level, so the sessions'
// own transcripts come before what lies deeper. It follows no link. It returns the entries it looked at and whether it
// saw all of them.
func walkTranscripts(ctx context.Context, instances *os.Root, id string, limit int, f func(rel string, fi fs.FileInfo)) (seen int, complete bool) {
	var queue []string
	complete = true
	for _, sub := range [][2]string{{"claude", "projects"}, {"codex", "sessions"}} {
		switch there, err := plainDirs(instances, id, sub[0], sub[1]); {
		case err != nil:
			complete = false
		case there:
			queue = append(queue, path.Join(id, sub[0], sub[1]))
		}
	}
	for i := 0; i < len(queue); i++ {
		entries, err := readFolder(instances, queue[i])
		if err != nil {
			complete = false
			continue
		}
		for _, e := range entries {
			if seen >= limit || ctx.Err() != nil {
				return seen, false
			}
			seen++
			name := path.Join(queue[i], e.Name())
			switch {
			case e.IsDir(): // false for a link
				if e.Name() != "tool-results" && e.Name() != "memory" { // saved tool output and auto memory, never a transcript
					queue = append(queue, name)
				}
			case e.Type().IsRegular() && strings.HasSuffix(e.Name(), ".jsonl"):
				if fi, err := e.Info(); err == nil {
					f(filepath.FromSlash(name), fi)
				}
			}
		}
	}
	return seen, complete
}

// unreadAge is the age limit of unread transcripts for a dream that runs every intervalHours (0: not known, or only by
// hand); 0 is none.
func (a *Agent) unreadAge(intervalHours int64) time.Duration {
	age := a.o.DreamUnreadRetention
	if age <= 0 || intervalHours <= 0 {
		return max(age, 0)
	}
	return max(age, 2*time.Duration(intervalHours)*time.Hour+24*time.Hour)
}

// expired reports whether an unread transcript last written at mod is too old to be read by such a dream. While it is
// not journaled since when the limit holds, nothing is too old, nor while the last note of the running agent is so long
// ago that the next one starts the count anew.
func (a *Agent) expired(mod time.Time, intervalHours int64) bool {
	seen := a.dreamLimitSeen.Load() // first: a new start of the count is stored before it
	age, since := a.unreadAge(intervalHours), a.dreamLimitSince.Load()
	if age <= 0 || since == 0 || a.now().Sub(time.UnixMicro(seen)) > dreamLimitGap {
		return false
	}
	before := a.now().Add(-age)
	return mod.Before(before) && time.UnixMicro(since).Before(before)
}

// noteDreamLimit journals that the agent runs with an age limit of unread transcripts, and reads since when the count
// holds; without a limit it forgets that, so turning it on starts anew. It runs at the start and then every pruneEvery.
func (a *Agent) noteDreamLimit(ctx context.Context) {
	since, seen, err := a.j.dreamLimit(ctx, a.o.DreamUnreadRetention > 0)
	if err != nil {
		a.log.Warn("dreams: the journal does not say since when the age limit of unread transcripts holds", obs.Err(err))
		return
	}
	a.dreamLimitSince.Store(since)
	a.dreamLimitSeen.Store(seen)
}

// dreamLimit notes now as the last time the agent ran with the age limit, and returns that time and since when the count
// holds: the first note, or the first one after a gap of more than dreamLimitGap. It is never later than now: after a
// clock that was ahead is set right, the count starts anew. off forgets both and returns 0.
func (j *Journal) dreamLimit(ctx context.Context, on bool) (since, seen int64, err error) {
	err = j.s.W().TxNamed(ctx, "journal.dream_limit", func(tx *store.Tx) error {
		if !on {
			_, err := tx.SQL.ExecContext(ctx, `DELETE FROM dream_limit`)
			return err
		}
		seen = tx.NowMicros()
		return tx.SQL.QueryRowContext(ctx, `INSERT INTO dream_limit (id, since, seen) VALUES (1, ?1, ?1)
			ON CONFLICT (id) DO UPDATE SET since = CASE WHEN excluded.seen - seen > ?2 OR since > excluded.seen THEN excluded.seen ELSE since END, seen = excluded.seen
			RETURNING since`, seen, dreamLimitGap.Microseconds()).Scan(&since)
	})
	return since, seen, err
}

// dreamEvidence finds transcript files with bytes past the configuration's position, newest first, and skips the unread
// ones that are too old on the way.
func (a *Agent) dreamEvidence(ctx context.Context, spaceID, space string, d proto.DreamSpec) ([]evidenceFile, error) {
	instances, err := a.j.evidenceInstances(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	positions, err := a.j.dreamPositions(ctx, d.ConfigID)
	if err != nil {
		return nil, err
	}
	done, err := a.j.dreamDone(ctx, d.ConfigID)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(filepath.Join(space, "instances"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer root.Close()
	instances = slices.DeleteFunc(instances, func(i evidenceInstance) bool {
		allowed := !slices.Contains(d.ExcludeRoles, i.role) && (slices.Contains(d.TranscriptRoles, "*") || slices.Contains(d.TranscriptRoles, i.role))
		return !allowed || (!i.live && done[i.id] == i.last)
	})

	var out []evidenceFile
	var skipped []unreadFile
	var finished []evidenceInstance
	// look adds an instance's new transcripts to out, or to skipped, and returns the entries it took.
	look := func(i evidenceInstance) int {
		fresh := false
		seen, complete := walkTranscripts(ctx, root, i.id, dreamInstanceEntries, func(rel string, fi fs.FileInfo) {
			from := positions[rel]
			if fi.Size() < from {
				from = 0 // rewritten from scratch
			}
			switch {
			case fi.Size() <= from:
			case a.expired(fi.ModTime(), d.IntervalHours):
				skipped = append(skipped, unreadFile{path: rel, size: fi.Size()})
			default:
				fresh = true
				out = append(out, evidenceFile{role: i.role, rel: rel, abs: filepath.Join(space, "instances", rel), from: from, size: fi.Size(), mod: fi.ModTime().UnixNano()})
			}
		})
		// Not right after a run ended: its program may still be writing out the transcript.
		if complete && !fresh && !i.live && a.now().Sub(time.UnixMicro(i.last)) > dreamClockSlack {
			finished = append(finished, i)
		}
		return seen + 1
	}
	// enough reports whether what was found fills the dream with nothing an instance last changed at last could beat.
	enough := func(last int64) bool {
		newer := time.UnixMicro(last).Add(dreamClockSlack).UnixNano()
		files, size := 0, int64(0)
		for _, f := range out {
			if f.mod > newer {
				files, size = files+1, size+f.size-f.from
			}
		}
		return files >= d.MaxFiles || size >= d.MaxBytes
	}
	// old reports whether every transcript of an instance is past the age limit.
	old := func(i evidenceInstance) bool {
		return !i.live && a.expired(time.UnixMicro(i.last).Add(dreamClockSlack), d.IntervalHours)
	}

	walked := 0
	for _, i := range instances {
		if old(i) {
			continue
		}
		if walked >= dreamWalkEntries || (!i.live && enough(i.last)) {
			break
		}
		walked += look(i)
	}
	walked = 0
	for _, i := range instances {
		if walked >= dreamWalkEntries {
			break
		}
		if old(i) {
			walked += look(i)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := a.j.skipUnread(ctx, []string{d.ConfigID}, skipped); err != nil {
		return nil, err
	}
	if err := a.j.setDreamDone(ctx, d.ConfigID, finished); err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(x, y evidenceFile) int { return cmp.Compare(y.mod, x.mod) })
	return out, nil
}

// skipUnread moves each configuration's position to the end of the transcripts it has not read and notes them for its
// next report.
func (j *Journal) skipUnread(ctx context.Context, configs []string, files []unreadFile) error {
	if len(files) == 0 || len(configs) == 0 {
		return nil
	}
	return j.s.W().TxNamed(ctx, "journal.dream_skip", func(tx *store.Tx) error {
		for _, c := range configs {
			for _, f := range files {
				var at int64
				if err := tx.SQL.QueryRowContext(ctx, `SELECT coalesce((SELECT offset FROM dream_positions WHERE config_id = ? AND path = ?), 0)`,
					c, f.path).Scan(&at); err != nil {
					return err
				}
				if at == f.size {
					continue
				}
				if _, err := tx.SQL.ExecContext(ctx, `INSERT INTO dream_positions (config_id, path, offset, updated_at) VALUES (?, ?, ?, ?)
					ON CONFLICT (config_id, path) DO UPDATE SET offset = excluded.offset, updated_at = excluded.updated_at`, c, f.path, f.size, tx.NowMicros()); err != nil {
					return err
				}
				if _, err := tx.SQL.ExecContext(ctx, `INSERT INTO dream_skips (config_id, path) VALUES (?, ?) ON CONFLICT DO NOTHING`, c, f.path); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// claimSkips gives the configuration's unreported skips to the dream runID and counts them.
func (j *Journal) claimSkips(ctx context.Context, configID, runID string) (n int, err error) {
	err = j.s.W().TxNamed(ctx, "journal.dream_claim", func(tx *store.Tx) error {
		res, err := tx.SQL.ExecContext(ctx, `UPDATE dream_skips SET run_id = ? WHERE config_id = ?`, runID, configID)
		if err != nil {
			return err
		}
		c, err := res.RowsAffected()
		n = int(c)
		return err
	})
	return n, err
}

func (j *Journal) dreamDone(ctx context.Context, configID string) (map[string]int64, error) {
	rows, err := j.s.ReadDB().QueryContext(ctx, `SELECT instance_id, last_change FROM dream_done WHERE config_id = ?`, configID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var id string
		var last int64
		if err := rows.Scan(&id, &last); err != nil {
			return nil, err
		}
		out[id] = last
	}
	return out, rows.Err()
}

func (j *Journal) setDreamDone(ctx context.Context, configID string, instances []evidenceInstance) error {
	if len(instances) == 0 {
		return nil
	}
	return j.s.W().TxNamed(ctx, "journal.dream_done", func(tx *store.Tx) error {
		for _, i := range instances {
			if _, err := tx.SQL.ExecContext(ctx, `INSERT INTO dream_done (config_id, instance_id, last_change) VALUES (?, ?, ?)
				ON CONFLICT (config_id, instance_id) DO UPDATE SET last_change = excluded.last_change`, configID, i.id, i.last); err != nil {
				return err
			}
		}
		return nil
	})
}
