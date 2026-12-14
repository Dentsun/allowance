-- name: UpsertOwnerWebhook :one
insert into owner_webhooks (owner_id, url, secret, created_at)
values (@owner_id, @url, @secret, @created_at)
on conflict (owner_id) do update set url = excluded.url, secret = excluded.secret, created_at = excluded.created_at
returning url, created_at;

-- The secret is not selected: no read path returns it.
-- name: GetOwnerWebhook :one
select url, created_at from owner_webhooks where owner_id = @owner_id;

-- name: DeleteOwnerWebhook :exec
delete from owner_webhooks where owner_id = @owner_id;
