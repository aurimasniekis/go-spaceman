-- +goose Up
-- What the operator was asked before a relocation deletes the source folder: the repositories in ignored folders that
-- are deleted with it (internal/fleet relocation_ignored.go). Empty: nothing was asked.
ALTER TABLE relocations ADD COLUMN ignored_asked TEXT NOT NULL DEFAULT '';
