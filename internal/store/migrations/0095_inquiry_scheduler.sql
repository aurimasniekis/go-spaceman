-- 0095_inquiry_scheduler: what running inquiries needs to keep (ADR-0130). An ordinary migration.
--
-- inquiry_accounts                    the account an installation administrator confirmed for a space's inquiries, and what
--                                     it was checked with. It is the space's reserved pool `inquiry`: no other run uses it
--                                     because of this row, and no other account serves the space's inquiries.
-- inquiry_runs.recorded_at            when the run recorded its result; it should end soon after.
-- inquiry_runs.settled_at, settings   when central took the run's end into account, and its settings check then.
-- ix_runs_inquiry_*                   every launch asks whether an inquiry run has its instance or session, in any letter
--                                     case. ix_runs_inquiry could not answer that without reading all of it.

-- +goose Up
CREATE TABLE inquiry_accounts (
  space_id        TEXT PRIMARY KEY REFERENCES spaces (id) ON DELETE CASCADE,
  account_id      TEXT NOT NULL REFERENCES accounts (id) ON DELETE CASCADE,
  secret_version  INTEGER NOT NULL,
  node_id         TEXT NOT NULL,
  harness_version TEXT NOT NULL,
  -- Whether the administrator accepted that the account also serves normal work.
  shared          INTEGER NOT NULL DEFAULT 0 CHECK (shared IN (0, 1)),
  confirmed_at    INTEGER NOT NULL,
  confirmed_by    TEXT NOT NULL
) STRICT, WITHOUT ROWID;

CREATE INDEX ix_inquiry_accounts_account ON inquiry_accounts (account_id);

ALTER TABLE inquiry_runs ADD COLUMN recorded_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE inquiry_runs ADD COLUMN settled_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE inquiry_runs ADD COLUMN settings TEXT NOT NULL DEFAULT '';

CREATE INDEX ix_inquiry_runs_unsettled ON inquiry_runs (run_id) WHERE settled_at = 0;
CREATE INDEX ix_inquiry_runs_account ON inquiry_runs (account_id, settled_at);

DROP INDEX ix_runs_inquiry;
CREATE INDEX ix_runs_inquiry_instance ON runs (instance_id COLLATE NOCASE) WHERE kind = 'inquiry';
CREATE INDEX ix_runs_inquiry_session ON runs (session_id COLLATE NOCASE) WHERE kind = 'inquiry';

-- +goose Down
SELECT 'forward-only migrations: restore the pre-migration snapshot instead';
