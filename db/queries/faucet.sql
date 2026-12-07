-- name: EnsureFaucetDay :exec
insert into faucet_days (usage_date) values ($1) on conflict do nothing;

-- 0 rows means the day's cap is reached. The row lock holds until the creating transaction ends.
-- name: TakeFaucetSlot :execrows
update faucet_days set granted = granted + 1 where usage_date = $1 and granted < sqlc.arg(cap)::integer;

-- name: InsertFaucetGrant :exec
insert into faucet_grants (id, agent_id, amount_micro, nonce, usage_date, created_at, updated_at)
values ($1, $2, $3, $4, $5, $6, $6);

-- name: ListOpenFaucetGrants :many
select g.*, a.wallet_address
from faucet_grants g join agents a on a.id = g.agent_id
where g.status in ('pending', 'sent')
order by g.status desc, g.updated_at, g.id limit 100;

-- Claims a pending grant for its one send. 0 rows means another pass claimed it.
-- name: MarkFaucetGrantSent :execrows
update faucet_grants set status = 'sent', valid_before = $2, updated_at = $3 where id = $1 and status = 'pending';

-- name: SetFaucetGrantTxHash :exec
update faucet_grants set tx_hash = $2, updated_at = $3 where id = $1 and status = 'sent';

-- name: ConfirmFaucetGrant :execrows
update faucet_grants set status = 'confirmed', updated_at = $2 where id = $1 and status = 'sent';

-- Gives the slot back to the grant's own day in the same statement, only when this call moved the grant.
-- name: FailFaucetGrant :execrows
with failed as (
  update faucet_grants set status = 'failed', reason = $2, updated_at = $3
  where id = $1 and status in ('pending', 'sent')
  returning usage_date
)
update faucet_days d set granted = d.granted - 1 from failed where d.usage_date = failed.usage_date and d.granted > 0;
