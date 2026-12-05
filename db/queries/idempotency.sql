-- name: ClaimIdempotencyKey :execrows
insert into idempotency (owner_id, key, route, request_hash) values ($1, $2, $3, $4)
on conflict (owner_id, key) do nothing;

-- name: GetIdempotencyRow :one
select route, request_hash, status_code, response from idempotency where owner_id = $1 and key = $2;

-- name: StoreIdempotentReply :exec
update idempotency set status_code = $3, response = $4 where owner_id = $1 and key = $2;

-- name: DeleteIdempotencyBefore :execrows
delete from idempotency where created_at < $1;
