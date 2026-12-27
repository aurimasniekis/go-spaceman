package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"

	"github.com/aurimasniekis/go-spaceman/internal/obs/fsstat"
)

// runsRebuild is the migration that copies the table of runs, the largest rebuild there is.
const runsRebuild = "0089_runs_inquiry.sql"

var diskUsage = fsstat.Stat // replaced in tests

// checkRunsRoom refuses to start the migrations while the disk is too full for the copy of runs, which is written to the
// WAL first and then to the database file. Without it the migration would fail partway: safely, but with SQLite's bare
// "database or disk is full". A size or a free space it can't read refuses nothing.
func checkRunsRoom(ctx context.Context, d *sql.DB, fsys fs.FS, dir string, cur int64) error {
	if _, err := fs.Stat(fsys, runsRebuild); errors.Is(err, fs.ErrNotExist) || cur >= 89 {
		return nil
	}
	var size int64
	if err := d.QueryRowContext(ctx, `SELECT coalesce(sum(octet_length(launch_json) + octet_length(manifest_json) + 1024), 0) FROM runs`).Scan(&size); err != nil {
		return nil //nolint:nilerr // a database from before the table of runs has nothing to copy
	}
	u, err := diskUsage(dir)
	if need := uint64(size) * 2; err == nil && u.Avail < need { //nolint:gosec // a sum of lengths
		return fmt.Errorf("not enough free disk space for migration 0089, which copies the table of runs: it needs about %d MiB in %s and %d MiB are free; "+
			"nothing was changed, free some space and start again", need>>20+1, dir, u.Avail>>20)
	}
	return nil
}
