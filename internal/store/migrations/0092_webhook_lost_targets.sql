-- The attention notice for a webhook source that lost events (ADR-0129) reads the expired targets of the last day.

-- +goose Up
CREATE INDEX ix_webhook_targets_lost ON webhook_delivery_targets (finished_at) WHERE state = 'expired';

-- +goose Down
DROP INDEX ix_webhook_targets_lost;
