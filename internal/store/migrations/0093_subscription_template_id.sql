-- An update to a version of another template, or to a custom definition, kept the old template_id, so publishing the old
-- template moved a subscription that follows the latest version back to it. The template is that of the pinned version,
-- and none for a custom definition. A subscription already moved back is consistent again and cannot be told apart.

-- +goose Up
UPDATE event_subscriptions SET template_id = (SELECT v.template_id FROM event_template_versions v WHERE v.id = event_subscriptions.template_version_id)
WHERE template_id IS NOT (SELECT v.template_id FROM event_template_versions v WHERE v.id = event_subscriptions.template_version_id);

-- +goose Down
SELECT 1;
