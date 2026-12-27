-- 0090_runs_inquiry_settings: what the log of an ended inquiry run says about settings of the account's organisation, as its
-- node reported it (ADR-0130, SM-INQ-009): one of proto.InquirySettings*. Empty for every other run, and while no check was
-- reported; an inquiry whose run has none is never answered. An ordinary migration.

-- +goose Up
ALTER TABLE runs ADD COLUMN inquiry_settings TEXT NOT NULL DEFAULT '';

-- +goose Down
SELECT 'forward-only migrations: restore the pre-migration snapshot instead';
