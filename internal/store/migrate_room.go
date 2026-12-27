package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/aurimasniekis/go-spaceman/internal/obs/fsstat"
)

// runsRebuild is the migration that copies the table of runs, the largest rebuild there is.
const runsRebuild = "0089_runs_inquiry.sql"

var diskUsage = fsstat.Stat // replaced in tests

// checkRunsRoom refuses to start the migrations while the disk is too full for the copy of runs, which is written to the
// WAL first and then to the database file. Without it the migration would fail partway: safely, but with SQLite's bare
// "database or disk is full". The snapshots about to be pruned count as free: they are removed before the copy. A size
// or a free space it can't read, or a filesystem that reports no size at all, refuses nothing.
func checkRunsRoom(ctx context.Context, d *sql.DB, fsys fs.FS, dir string, keep int, cur int64) error {
	if _, err := fs.Stat(fsys, runsRebuild); errors.Is(err, fs.ErrNotExist) || cur >= 89 {
		return nil
	}
	// The pages of runs and its indexes, so neither small rows nor overflow pages mislead. A database from before the
	// table of runs has none.
	var size int64
	if err := d.QueryRowContext(ctx, `SELECT coalesce(sum(pgsize), 0) FROM dbstat WHERE aggregate = TRUE
		AND name IN (SELECT name FROM sqlite_schema WHERE tbl_name = 'runs')`).Scan(&size); err != nil {
		return nil //nolint:nilerr // a size it can't read refuses nothing
	}
	u, err := diskUsage(dir)
	if err != nil || u.Total == 0 {
		return nil //nolint:nilerr // unknown free space refuses nothing
	}
	backups := filepath.Join(dir, BackupsDir)
	free := u.Avail
	for _, name := range prunableSnapshots(backups, keep) {
		if fi, err := os.Stat(filepath.Join(backups, name)); err == nil {
			free += uint64(fi.Size()) //nolint:gosec // a file size
		}
	}
	// Twice the size, and 2 % for what the WAL adds to every page and for the indexes' new layout.
	if need := uint64(size) * 2 * 102 / 100; free < need { //nolint:gosec // a sum of page sizes
		return fmt.Errorf("not enough free disk space for migration 0089, which copies the table of runs: it needs about %d MiB in %s and %d MiB are free; "+
			"nothing was changed: free some space, for example by deleting old pre-migration snapshots in %s, and start again",
			need>>20+1, dir, free>>20, backups)
	}
	return nil
}
