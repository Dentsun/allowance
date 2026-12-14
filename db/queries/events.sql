-- The owner and agent come from the purchase, so no caller can name ones that do not match. It reports the rows
-- written: 0 means the purchase does not exist.
-- name: InsertEvent :execrows
insert into events (owner_id, agent_id, purchase_id, type, payload, created_at)
select a.owner_id, a.id, p.id, sqlc.arg(type)::text, sqlc.arg(payload)::jsonb, sqlc.arg(created_at)::timestamptz
from purchases p join agents a on a.id = p.agent_id where p.id = sqlc.arg(purchase_id)::uuid;
