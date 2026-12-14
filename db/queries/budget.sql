-- No key update: the agent lock excludes every other agent lock, but not the key check of a row that references the agent
-- (an event, an activity row), so a settle never queues behind a payment that holds the agent across a chain read.
-- name: LockAgent :one
select * from agents where id = $1 for no key update;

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
insert into purchases (agent_id, seller_host, rail, source, dedupe_key, amount_micro, currency, status, reason, raw, task_id, created_at, request_hash, needs_confirmation)
values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14) returning *;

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

-- What each of the owner's agents (or the one in agent_id) spent on a UTC day by rail, and how many payments its own
-- rules declined that day (ADR 0058). One statement, so the figures come from one snapshot. The split is derived from
-- the reservations the daily counter is raised by, never stored. A rule decline is the only purchase that is declined
-- with no reservation: later declines by the issuer or seller had one, which was then released. The reason cannot tell
-- them apart, as card response codes map onto the same reasons the rules give. day comes from the clock, not the
-- database, and a purchase's created_at is the clock's too.
-- name: ListTodayForOwner :many
select a.id as agent_id,
  coalesce((select sum(r.amount_micro) from reservations r
            where r.agent_id = a.id and r.usage_date = sqlc.arg(day)::date and r.status <> 'released' and r.source = 'card'), 0)::bigint as card_micro,
  coalesce((select sum(r.amount_micro) from reservations r
            where r.agent_id = a.id and r.usage_date = sqlc.arg(day)::date and r.status <> 'released' and r.source = 'wallet'), 0)::bigint as wallet_micro,
  coalesce((select l.used_micro from limit_usage l where l.agent_id = a.id and l.usage_date = sqlc.arg(day)::date), 0)::bigint as used_micro,
  (select count(*) from purchases p
   where p.agent_id = a.id and p.status = 'declined'
     and p.created_at >= sqlc.arg(day)::date::timestamp at time zone 'UTC'
     and p.created_at < (sqlc.arg(day)::date + 1)::timestamp at time zone 'UTC'
     and not exists (select 1 from reservations r where r.purchase_id = p.id))::bigint as declined
from agents a
where a.owner_id = sqlc.arg(owner_id) and (sqlc.narg(agent_id)::uuid is null or a.id = sqlc.narg(agent_id))
order by a.id;
