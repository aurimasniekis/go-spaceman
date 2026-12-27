-- Dreams and old transcripts (ADR-0027). dream_skips are the transcripts a configuration passed over unread for their
-- age and has not reported yet (run_id is the dream that reports them, once it commits); their position in
-- dream_positions is already at their end. dream_done marks an instance whose transcripts a configuration has nothing
-- left to read of, as of its last run's change, so a dream does not walk its folder again. dream_limit's one row is when
-- the age limit (dream_unread_retention) was first applied on this journal, or was taken up again after the agent had not
-- run for over a day (since): no transcript's age counts from before it. seen is when the agent last noted that it runs.

-- +goose Up
CREATE TABLE dream_skips (
  config_id TEXT NOT NULL,
  path      TEXT NOT NULL,
  run_id    TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (config_id, path)
) STRICT;
CREATE TABLE dream_done (
  config_id   TEXT NOT NULL,
  instance_id TEXT NOT NULL,
  last_change INTEGER NOT NULL,
  PRIMARY KEY (config_id, instance_id)
) STRICT;

CREATE TABLE dream_limit (
  id    INTEGER PRIMARY KEY CHECK (id = 1),
  since INTEGER NOT NULL,
  seen  INTEGER NOT NULL
) STRICT;

-- +goose Down
DROP TABLE dream_limit;
DROP TABLE dream_done;
DROP TABLE dream_skips;
