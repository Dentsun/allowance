-- Reads never select signed_payment, except GetPurchaseSignedPayment: only the checkout reconciler reads the sealed
-- payment token back, to replay the complete call it was sent with.

-- name: GetPurchase :one
select id, agent_id, task_id, seller_host, rail, source, dedupe_key, amount_micro, currency, items, status, reason, payment_ref, order_id, raw, created_at, updated_at
from purchases where id = $1;

-- name: GetPurchaseByRequest :one
select id, agent_id, task_id, seller_host, rail, source, dedupe_key, amount_micro, currency, items, status, reason, payment_ref, order_id, raw, created_at, updated_at, request_hash
from purchases where agent_id = $1 and dedupe_key = $2;

-- A paying checkout is due only once its token has expired, so rows not yet due never fill the batch. The reconciler
-- pages with the last row's (updated_at, id); a zero cursor starts from the beginning.
-- name: ListDuePurchases :many
select id, agent_id, task_id, seller_host, rail, source, dedupe_key, amount_micro, currency, items, status, reason, payment_ref, order_id, raw, created_at, updated_at
from purchases where status in ('reserved', 'paying') and updated_at < sqlc.arg(updated_before)
  and (updated_at, id) > (sqlc.arg(after_updated_at)::timestamptz, sqlc.arg(after_id)::uuid)
  and (rail = 'x402' or status = 'reserved'
    or (raw->'checkout'->>'token_expires_at')::timestamptz < sqlc.arg(token_expired_before)::timestamptz)
order by updated_at, id limit 100;

-- Card purchases the shop may since have refunded: approved with an order, no longer ago than the window. No limit: a
-- fixed one would re-read the same rows every pass and never reach the rest.
-- name: ListRefundCandidates :many
select id, order_id, payment_ref, (raw->'checkout'->>'origin')::text as origin
from purchases
where rail = 'checkout' and source = 'card' and status = 'approved' and order_id <> ''
  and updated_at >= sqlc.arg(approved_after)::timestamptz and raw->'checkout'->>'origin' is not null
order by updated_at, id;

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

-- No row means another settler moved the purchase first. The row it returns is the one the event reports.
-- name: FinishPurchase :one
update purchases set status = sqlc.arg(new_status), reason = sqlc.arg(reason), payment_ref = sqlc.arg(payment_ref),
  order_id = sqlc.arg(order_id), raw = raw || sqlc.arg(raw)::jsonb, updated_at = sqlc.arg(updated_at)
where id = sqlc.arg(id) and status = sqlc.arg(old_status) returning *;

-- Stores the seller's reply on a purchase still paying, before settlement (ADR 0068). 0 rows means another settler
-- finished it.
-- name: StorePurchaseReply :execrows
update purchases set raw = raw || sqlc.arg(raw)::jsonb where id = sqlc.arg(id) and status = 'paying';

-- Moves a paying purchase whose replay stayed unclear to the back of the reconciler's queue.
-- name: TouchPayingPurchase :exec
update purchases set updated_at = sqlc.arg(updated_at) where id = sqlc.arg(id) and status = 'paying';

-- name: GetPurchaseSignedPayment :one
select signed_payment from purchases where id = $1;

-- name: GetAllowedSellerPayee :one
select payee_address from allowed_sellers where agent_id = $1 and host = $2;

-- name: GetWalletKey :one
select key_enc from wallet_keys where ref = $1;
