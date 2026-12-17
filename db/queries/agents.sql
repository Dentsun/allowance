-- name: CreateAgent :one
-- id is optional: a provider-held agent's ID is made first, to name its account at the provider (ADR 0102).
insert into agents (owner_id, name, key_hash, key_prefix, wallet_address, wallet_key_ref, wallet_custody, expires_at, id)
values (@owner_id, @name, @key_hash, @key_prefix, @wallet_address, @wallet_key_ref, @wallet_custody, @expires_at,
  coalesce(sqlc.narg(id)::uuid, uuidv7())) returning *;

-- name: CreateWalletKey :exec
insert into wallet_keys (ref, agent_id, key_enc) values ($1, $2, $3);

-- name: CreateRules :one
insert into rules (agent_id, per_purchase_micro, daily_micro, any_seller, blocked_categories)
values ($1, $2, $3, $4, $5) returning *;

-- name: AddAllowedSeller :exec
insert into allowed_sellers (agent_id, host) values ($1, $2) on conflict do nothing;

-- name: DeleteAllowedSellers :exec
delete from allowed_sellers where agent_id = $1;

-- name: GetAgentByKeyHash :one
select * from agents where key_hash = $1;

-- name: GetAgentForOwner :one
select * from agents where id = $1 and owner_id = $2;

-- name: LockAgentForOwner :one
select * from agents where id = $1 and owner_id = $2 for no key update;

-- name: LockAgentForRecovery :one
-- No row means a request or another pass holds the agent: it is left to them.
select * from agents where id = $1 for no key update skip locked;

-- name: ListAgentsForOwner :many
select * from agents where owner_id = $1 order by id;

-- name: GetRules :one
select * from rules where agent_id = $1;

-- name: ListRulesForOwner :many
select r.* from rules r join agents a on a.id = r.agent_id where a.owner_id = $1;

-- name: ListAllowedSellers :many
select host from allowed_sellers where agent_id = $1 order by host collate "C";

-- name: ListAllowedSellersForOwner :many
select s.agent_id, s.host from allowed_sellers s join agents a on a.id = s.agent_id
where a.owner_id = $1 order by s.host collate "C";

-- name: UpdateRules :one
update rules set per_purchase_micro = $2, daily_micro = $3, any_seller = $4, blocked_categories = $5, version = version + 1
where agent_id = $1 returning *;

-- Not UpdateRules: the confirm setting is not sent to the issuer, so changing it must not raise the rules version.
-- name: SetRulesConfirm :one
update rules set confirm_above_micro = $2 where agent_id = $1 returning *;

-- name: SetAgentStatus :one
update agents set status = $2 where id = $1 returning *;

-- name: SetAgentKey :one
update agents set key_hash = $2, key_prefix = $3 where id = $1 returning *;

-- name: GetAgent :one
select * from agents where id = $1;

-- Gateway-held only: the gateway holds no key for the other kinds (ADR 0099).
-- name: ListAgentWallets :many
select wallet_address, wallet_key_ref from agents where wallet_custody = 'gateway' order by id;
