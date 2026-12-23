-- 0082_node_capacity_override: an admin's central limit on a node's workers, in place of the capacity its agent reports
-- in the hello (SM-LIMIT-001). NULL: no override. A hello writes only nodes.capacity.

-- +goose Up
ALTER TABLE nodes ADD COLUMN capacity_override INTEGER CHECK (capacity_override IS NULL OR capacity_override BETWEEN 1 AND 256);

-- +goose Down
SELECT 'forward-only migrations: restore the pre-migration snapshot instead';
