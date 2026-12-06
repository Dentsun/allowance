-- name: UpsertIssuerConnection :one
-- Linking again replaces the pair and makes the connection active. It is refused (no row) when it would point
-- agents that are still connected at another issuer account.
insert into issuer_connections (owner_id, issuer, base_url, client_id, secret_enc, issuer_account_id, checked_at)
values ($1, $2, $3, $4, $5, $6, $7)
on conflict (owner_id, issuer) do update set
  base_url = excluded.base_url, client_id = excluded.client_id, secret_enc = excluded.secret_enc,
  issuer_account_id = excluded.issuer_account_id, status = 'active', checked_at = excluded.checked_at
where issuer_connections.issuer_account_id = excluded.issuer_account_id
  or not exists (
    select 1 from agent_issuer_links l
    where l.connection_id = issuer_connections.id and l.status <> 'closed'
  )
returning *;

-- name: GetIssuerConnection :one
select * from issuer_connections where owner_id = $1 and issuer = $2 and status <> 'removed';

-- name: ListIssuerConnections :many
select * from issuer_connections where owner_id = $1 and status <> 'removed' order by issuer collate "C";

-- name: RemoveIssuerConnection :one
-- The row stays, because agent_issuer_links points at it, but the sealed secret is dropped. Nothing happens while an
-- agent is still connected through it.
update issuer_connections c set status = 'removed', secret_enc = ''::bytea
where c.owner_id = $1 and c.issuer = $2 and c.status <> 'removed'
  and not exists (
    select 1 from agent_issuer_links l where l.connection_id = c.id and l.status <> 'closed'
  )
returning *;

-- name: ListActiveIssuerConnections :many
select * from issuer_connections where status = 'active' order by checked_at nulls first, id;

-- name: MarkIssuerConnectionChecked :exec
-- Both marks apply only to the secret that was checked: an owner who linked a new pair while the check ran keeps
-- an active connection.
update issuer_connections set checked_at = $2 where id = $1 and secret_enc = $3 and status = 'active';

-- name: MarkIssuerConnectionBroken :exec
update issuer_connections set status = 'broken', checked_at = $2 where id = $1 and secret_enc = $3 and status = 'active';
