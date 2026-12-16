-- name: UpsertItem :one
INSERT INTO items (task_id, url, platform, data, in_stock)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (task_id, url) DO UPDATE SET in_stock = EXCLUDED.in_stock, data = EXCLUDED.data, delisted = false
RETURNING *;

-- name: CreatePlaceholderItem :one
-- An item a restock subscription points at before the store's search task
-- has seen it. Delisted, so its first appearance is handled as a reappearance.
INSERT INTO items (task_id, url, platform, data, in_stock, delisted)
VALUES ($1, $2, $3, '{}', false, true)
ON CONFLICT (task_id, url) DO NOTHING
RETURNING *;
