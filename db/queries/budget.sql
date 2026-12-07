-- name: LockAgent :one
select * from agents where id = $1 for update;

-- name: GetPurchaseByDedupe :one
select * from purchases where agent_id = $1 and dedupe_key = $2;

-- name: SellerAllowed :one
select exists (select 1 from allowed_sellers where agent_id = $1 and host = $2);

-- name: EnsureUsageRow :exec
insert into limit_usage (agent_id, usage_date) values ($1, $2) on conflict do nothing;

-- "used <= limit - amount" says "used + amount <= limit" without the addition that could overflow int64.
-- name: ReserveDaily :execrows
update limit_usage set used_micro = used_micro + sqlc.arg(amount_micro)::bigint
where agent_id = $1 and usage_date = $2 and used_micro <= sqlc.arg(limit_micro)::bigint - sqlc.arg(amount_micro)::bigint;

-- name: GetUsage :one
select used_micro from limit_usage where agent_id = $1 and usage_date = $2;

-- name: LowerUsage :exec
update limit_usage set used_micro = used_micro - sqlc.arg(amount_micro)::bigint where agent_id = $1 and usage_date = $2;

-- Pending and submitted withdrawals hold wallet money as open reservations do (ADR 0045).
-- name: WalletReservedTotal :one
select ((select coalesce(sum(amount_micro), 0) from reservations
         where agent_id = sqlc.arg(agent_id)::uuid and source = 'wallet' and status = 'reserved')
      + (select coalesce(sum(amount_micro), 0) from withdrawals
         where agent_id = sqlc.arg(agent_id)::uuid and status in ('pending', 'submitted')))::bigint;

-- name: InsertPurchase :one
insert into purchases (agent_id, seller_host, rail, source, dedupe_key, amount_micro, currency, status, reason, raw, task_id)
values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11) returning *;

-- name: InsertReservation :one
insert into reservations (agent_id, purchase_id, source, amount_micro, usage_date)
values ($1, $2, $3, $4, $5) returning *;

-- name: CommitReservation :execrows
update reservations set status = 'committed' where purchase_id = $1 and status = 'reserved';

-- name: ReleaseReservation :one
update reservations set status = 'released' where purchase_id = $1 and status = 'reserved' returning *;

-- A refunded purchase's money came back through the issuer, so its committed reservation is let go.
-- name: ReleaseCommittedReservation :one
update reservations set status = 'released' where purchase_id = $1 and status = 'committed' returning *;

-- name: GetReservationByPurchase :one
select * from reservations where purchase_id = $1;
