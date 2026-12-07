-- name: InsertWithdrawal :one
insert into withdrawals (id, agent_id, to_address, amount_micro, nonce, idempotency_key, valid_before, updated_at)
values ($1, $2, $3, $4, $5, $6, $7, $8) returning *;

-- name: GetWithdrawalToSubmit :one
select w.*, a.wallet_address, a.wallet_key_ref
from withdrawals w join agents a on a.id = w.agent_id where w.id = $1;

-- 0 rows means the reconciler settled it first.
-- name: MarkWithdrawalSubmitted :execrows
update withdrawals set status = 'submitted', tx_hash = $2, updated_at = $3 where id = $1 and status = 'pending';

-- name: ListOpenWithdrawals :many
select w.*, a.wallet_address
from withdrawals w join agents a on a.id = w.agent_id
where w.status in ('pending', 'submitted') and w.updated_at < $1
order by w.updated_at limit 100;

-- name: FinishWithdrawal :execrows
update withdrawals set status = $2, updated_at = $3 where id = $1 and status in ('pending', 'submitted');

-- name: ListWithdrawalsForAgent :many
select w.* from withdrawals w join agents a on a.id = w.agent_id
where w.agent_id = $1 and a.owner_id = $2 order by w.id desc limit 50;
