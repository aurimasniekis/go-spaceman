-- A list or count filtered by correlation ID read the whole space: about a second at 50,000 items.

-- +goose Up
CREATE INDEX ix_inbox_correlation ON inbox_items (space_id, correlation_id, received_at DESC, id DESC);

-- +goose Down
DROP INDEX ix_inbox_correlation;
