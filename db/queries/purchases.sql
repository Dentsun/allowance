-- Reads never select signed_payment, except GetPurchaseSignedPayment: only the checkout reconciler reads the sealed
-- payment token back, to replay the complete call it was sent with. Nor do they select confirm_state, the sealed state
-- a waiting purchase resumes from: it is never selected by a read the API or an event serializes. GetConfirmedPurchase
-- reads it for the payment that starts after a confirm, and GetWaitingConfirmState for an owner-held wallet's payment
-- read and signed confirm; neither is serialized.

-- name: GetPurchase :one
select id, agent_id, task_id, seller_host, rail, source, dedupe_key, amount_micro, currency, items, status, reason, payment_ref, order_id, raw, created_at, updated_at, confirm_by
from purchases where id = $1;

-- name: GetPurchaseByRequest :one
select id, agent_id, task_id, seller_host, rail, source, dedupe_key, amount_micro, currency, items, status, reason, payment_ref, order_id, raw, created_at, updated_at, confirm_by, request_hash
from purchases where agent_id = $1 and dedupe_key = $2;

-- A paying checkout is due only once its token has expired, so rows not yet due never fill the batch. The reconciler
-- pages with the last row's (updated_at, id); a zero cursor starts from the beginning.
-- name: ListDuePurchases :many
select id, agent_id, task_id, seller_host, rail, source, dedupe_key, amount_micro, currency, items, status, reason, payment_ref, order_id, raw, created_at, updated_at, confirm_by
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
select p.id, p.agent_id, p.task_id, p.seller_host, p.rail, p.source, p.dedupe_key, p.amount_micro, p.currency, p.items, p.status, p.reason, p.payment_ref, p.order_id, p.raw, p.created_at, p.updated_at, p.confirm_by
from purchases p join agents a on a.id = p.agent_id
where p.agent_id = sqlc.arg(agent_id) and a.owner_id = sqlc.arg(owner_id) and (sqlc.narg(status)::text is null or p.status = sqlc.narg(status))
order by p.id desc limit sqlc.arg(row_limit);

-- name: GetPurchaseForOwner :one
select p.id, p.agent_id, p.task_id, p.seller_host, p.rail, p.source, p.dedupe_key, p.amount_micro, p.currency, p.items, p.status, p.reason, p.payment_ref, p.order_id, p.raw, p.created_at, p.updated_at, p.confirm_by
from purchases p join agents a on a.id = p.agent_id
where p.id = $1 and a.owner_id = $2;

-- 0 rows means another settler moved the purchase first, the purchase needs a confirmation it has not had (P7), or its
-- agent is frozen, closed or at or past its expiry by the gateway's clock, updated_at (P8): this statement is where the
-- database refuses those payments, before the x402 paid request and the card complete call.
-- name: MarkPurchasePaying :execrows
update purchases set status = 'paying', signed_payment = sqlc.arg(signed_payment), raw = raw || sqlc.arg(raw)::jsonb, updated_at = sqlc.arg(updated_at)
where purchases.id = sqlc.arg(id) and purchases.status = 'reserved' and (not needs_confirmation or confirmed_at is not null)
  and exists (select 1 from agents a where a.id = purchases.agent_id and a.status = 'active'
              and (a.expires_at is null or a.expires_at > sqlc.arg(updated_at)));

-- No row means another settler moved the purchase first. The row it returns is the one the event reports.
-- name: FinishPurchase :one
update purchases set status = sqlc.arg(new_status), reason = sqlc.arg(reason), payment_ref = sqlc.arg(payment_ref),
  order_id = sqlc.arg(order_id), raw = raw || sqlc.arg(raw)::jsonb, updated_at = sqlc.arg(updated_at), confirm_state = null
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

-- The purchase waits for its owner (ADR 0090). The reservation is untouched. No row means another settler moved the
-- purchase first.
-- name: ParkPurchase :one
update purchases set status = 'awaiting_confirmation', confirm_by = sqlc.arg(confirm_by)::timestamptz, confirm_state = sqlc.arg(confirm_state),
  updated_at = sqlc.arg(now)::timestamptz
where id = sqlc.arg(id) and status = 'reserved' and needs_confirmation and confirmed_at is null returning *;

-- The owner's yes. The new updated_at keeps the reconciler from expiring the purchase mid-payment. No row means the
-- purchase is not waiting or its wait is over. A signed confirm passes the re-sealed state with the owner's signature in
-- the same statement, so a losing confirm cannot overwrite the winner's; every other caller passes null and keeps the
-- stored state.
-- name: ConfirmPurchase :one
update purchases set status = 'reserved', confirmed_at = sqlc.arg(now)::timestamptz, updated_at = sqlc.arg(now)::timestamptz,
  confirm_state = coalesce(sqlc.narg(confirm_state)::bytea, confirm_state)
where id = sqlc.arg(id) and status = 'awaiting_confirmation' and confirm_by > sqlc.arg(now)::timestamptz returning *;

-- A purchase that was confirmed and is not yet paid, with the sealed state its payment resumes from.
-- name: GetConfirmedPurchase :one
select id, agent_id, amount_micro, confirm_state from purchases
where id = $1 and status = 'reserved' and confirmed_at is not null and confirm_state is not null;

-- The sealed state of a purchase that is waiting. No row means it is not waiting any more.
-- name: GetWaitingConfirmState :one
select confirm_state from purchases where id = $1 and status = 'awaiting_confirmation';

-- Waiting purchases whose wait is over, and those of a closed agent: a purchase parked after the close committed is not
-- in the close's list, so this is where it ends.
-- name: ListExpiredConfirmations :many
select p.id, (a.status = 'closed')::boolean as agent_closed from purchases p join agents a on a.id = p.agent_id
where p.status = 'awaiting_confirmation' and (p.confirm_by <= sqlc.arg(now)::timestamptz or a.status = 'closed')
order by p.confirm_by, p.id limit 100;

-- name: ListWaitingForAgent :many
-- Locked in id order, so closing an agent holds every waiting row before it touches a reservation or a usage row, as a
-- reject or an expiry of one of them does not wait on it the other way round.
select id from purchases where agent_id = $1 and status = 'awaiting_confirmation' order by id for update;
