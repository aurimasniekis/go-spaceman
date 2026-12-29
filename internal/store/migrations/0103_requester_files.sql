-- 0103_requester_files: attachments an agent handed to the requester of a task (ADR-0132).
--
-- A hand-over belongs to a task. An inbox item shows the files of the task it is linked to when it is read, so nothing here
-- names an item or a token. A row that was taken back stays, so that a worker cannot hand the same file over again. The
-- attachment and the task are of one space; purging the space deletes both, and the hand-over with them.

-- +goose Up
CREATE TABLE requester_files (
  task_id        TEXT NOT NULL REFERENCES tasks (id) ON DELETE CASCADE,
  attachment_id  TEXT NOT NULL REFERENCES attachments (id) ON DELETE CASCADE,
  caption        TEXT NOT NULL DEFAULT '',
  handed_over_by TEXT NOT NULL,
  handed_over_at INTEGER NOT NULL,
  taken_back_by  TEXT NOT NULL DEFAULT '',
  taken_back_at  INTEGER,
  PRIMARY KEY (task_id, attachment_id)
) STRICT, WITHOUT ROWID;

CREATE INDEX ix_requester_files_attachment ON requester_files (attachment_id);

-- The items linked to a task: who sees its files, and whether retention must keep them.
CREATE INDEX ix_inbox_linked_task ON inbox_items (linked_id) WHERE linked_kind = 'task';

-- The API token that uploaded the file; empty when none did (a session, an agent, SpaceMan itself). NULL for uploads from
-- before this column: nobody knows, so they count as nobody's own.
ALTER TABLE attachments ADD COLUMN uploaded_token_id TEXT;

-- +goose Down
SELECT 'forward-only migrations: restore the pre-migration snapshot instead';
