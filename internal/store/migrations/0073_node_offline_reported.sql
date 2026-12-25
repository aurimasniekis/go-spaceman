-- 0073_node_offline_reported: node connection events (ADR-0108). nodes.offline_reported_at is set when central
-- published fleet.node.disconnected for a node (it stayed disconnected past nodes.offline_event_grace) and cleared, with
-- a fleet.node.connected event, by the node's next connection. Kept in the database, not in memory, so a central restart
-- while a node is down neither reports it twice nor loses its recovery event.

-- +goose Up
ALTER TABLE nodes ADD COLUMN offline_reported_at INTEGER;

-- +goose Down
SELECT 'forward-only migrations: restore the pre-migration snapshot instead';
