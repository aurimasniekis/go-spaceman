-- 0013_inquiry_settings: what the log of an ended inquiry run says about settings of the account's organisation (ADR-0130),
-- one of proto.InquirySettings*. Empty for every other run and until the check was made.

-- +goose Up
ALTER TABLE runs ADD COLUMN inquiry_settings TEXT NOT NULL DEFAULT '';

-- +goose Down
SELECT 'forward-only migrations: restore the pre-migration snapshot instead';
