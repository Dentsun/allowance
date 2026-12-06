-- Reads never select signed_payment: the sealed payment is written once and nothing here needs it back.

-- name: GetPurchase :one
select id, agent_id, task_id, seller_host, rail, source, dedupe_key, amount_micro, currency, items, status, reason, payment_ref, order_id, raw, created_at, updated_at
from purchases where id = $1;

-- name: GetPurchaseByRequest :one
select id, agent_id, task_id, seller_host, rail, source, dedupe_key, amount_micro, currency, items, status, reason, payment_ref, order_id, raw, created_at, updated_at
from purchases where agent_id = $1 and dedupe_key = $2;

-- name: ListDuePurchases :many
select id, agent_id, task_id, seller_host, rail, source, dedupe_key, amount_micro, currency, items, status, reason, payment_ref, order_id, raw, created_at, updated_at
from purchases where rail = 'x402' and status in ('reserved', 'paying') and updated_at < $1
order by updated_at, id limit 100;

-- name: ListPurchasesForAgent :many
select p.id, p.agent_id, p.task_id, p.seller_host, p.rail, p.source, p.dedupe_key, p.amount_micro, p.currency, p.items, p.status, p.reason, p.payment_ref, p.order_id, p.raw, p.created_at, p.updated_at
from purchases p join agents a on a.id = p.agent_id
where p.agent_id = $1 and a.owner_id = $2 order by p.id desc limit $3;

-- name: GetPurchaseForOwner :one
select p.id, p.agent_id, p.task_id, p.seller_host, p.rail, p.source, p.dedupe_key, p.amount_micro, p.currency, p.items, p.status, p.reason, p.payment_ref, p.order_id, p.raw, p.created_at, p.updated_at
from purchases p join agents a on a.id = p.agent_id
where p.id = $1 and a.owner_id = $2;

-- 0 rows means another settler moved the purchase first.
-- name: MarkPurchasePaying :execrows
update purchases set status = 'paying', signed_payment = sqlc.arg(signed_payment), raw = raw || sqlc.arg(raw)::jsonb, updated_at = sqlc.arg(updated_at)
where id = sqlc.arg(id) and status = 'reserved';

-- name: FinishPurchase :execrows
update purchases set status = sqlc.arg(new_status), reason = sqlc.arg(reason), payment_ref = sqlc.arg(payment_ref),
  raw = raw || sqlc.arg(raw)::jsonb, updated_at = sqlc.arg(updated_at)
where id = sqlc.arg(id) and status = sqlc.arg(old_status);

-- name: GetAllowedSellerPayee :one
select payee_address from allowed_sellers where agent_id = $1 and host = $2;

-- name: GetWalletKey :one
select key_enc from wallet_keys where ref = $1;
