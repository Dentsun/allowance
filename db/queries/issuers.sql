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

-- name: LockIssuerConnection :exec
-- Taken by anything that changes or removes a connection before it counts the agents linked to it. The next statement
-- then sees a link that a concurrent onboarding committed, which a single update would not.
select id from issuer_connections where owner_id = $1 and issuer = $2 for update;

-- name: GetActiveIssuerConnectionForShare :one
select * from issuer_connections where owner_id = $1 and issuer = $2 and status = 'active' for share;

-- name: GetIssuerConnectionByID :one
select * from issuer_connections where id = $1;

-- name: InsertAgentIssuerLink :one
-- The intent, committed before the issuer is called (ADR 0070). No row means the agent already has a link, whatever
-- its status: an agent is connected once.
insert into agent_issuer_links (agent_id, connection_id, status, opening_micros, requested_at) values ($1, $2, 'pending', $3, $4)
on conflict (agent_id) do nothing returning *;

-- name: GetAgentIssuerLink :one
-- A pending link is an intent, never a link (ADR 0070); so in every reader below.
select * from agent_issuer_links where agent_id = $1 and status <> 'pending';

-- name: GetAgentLinkCardView :one
-- What a read of the card needs. card_last4 is the only card column: the sealed number never leaves its own queries.
select connection_id, issuer_agent_id, status, onboarded_at, card_last4 from agent_issuer_links where agent_id = $1 and status <> 'pending';

-- name: LockAgentIssuerLink :one
-- Waits for the lock: a request that calls the issuer for this agent holds the link, so a disconnect cannot start
-- closing it meanwhile, and the sync pass skips it.
select * from agent_issuer_links where agent_id = $1 and status <> 'pending' for update;

-- name: LockAgentIssuerLinkForSync :one
-- No row means there is no link or another pass holds it: that pass does the work.
select * from agent_issuer_links where agent_id = $1 and status <> 'pending' for update skip locked;

-- name: LockAgentIssuerLinkForOnboarding :one
-- The one reader of a pending row besides the recovery list: onboarding finishes it, or finds the link done already.
select * from agent_issuer_links where agent_id = $1 for update;

-- name: FinishOnboarding :one
update agent_issuer_links set issuer_agent_id = $2, card_enc = $3, card_last4 = $4, card_expiry = $5, onboarded_at = $6, status = 'active'
where agent_id = $1 and status = 'pending' returning *;

-- name: ListDueLinkIntents :many
-- Pending links old enough that no request is still finishing them, through a connection that works.
select l.agent_id from agent_issuer_links l
join issuer_connections c on c.id = l.connection_id
where l.status = 'pending' and l.requested_at < $1 and l.onboard_attempts < $2 and c.status = 'active'
order by l.requested_at, l.agent_id limit 100;

-- name: CountLinkIntentAttempt :one
-- No row means the link is no longer pending: someone finished it.
update agent_issuer_links set onboard_attempts = onboard_attempts + 1 where agent_id = $1 and status = 'pending' returning *;

-- name: SetLinkCard :one
update agent_issuer_links set card_enc = $2, card_last4 = $3, card_expiry = $4 where agent_id = $1 returning *;

-- name: SetLinkRulesSynced :exec
update agent_issuer_links set rules_synced_version = $2 where agent_id = $1;

-- name: SetLinkIssuerFrozen :exec
update agent_issuer_links set issuer_frozen = $2 where agent_id = $1;

-- name: StartOffboarding :one
-- No row means the link is already closing or closed.
update agent_issuer_links set status = 'closing' where agent_id = $1 and status = 'active' returning *;

-- name: SetLinkClosed :exec
update agent_issuer_links set status = 'closed' where agent_id = $1;

-- name: ListLinksToReconcile :many
-- A link whose issuer still holds an older rule version or freeze state, or that is closing. Only through a connection
-- that works: a broken one waits for a new pair.
-- shortcut: the first 100 by agent ID each pass, so 100 links that keep failing starve the ones after them; page by the
-- last ID tried when owners connect agents in the hundreds.
select l.agent_id from agent_issuer_links l
join agents a on a.id = l.agent_id
join rules r on r.agent_id = l.agent_id
join issuer_connections c on c.id = l.connection_id
where l.onboarded_at is not null and c.status = 'active' and (
  l.status = 'closing'
  or (l.status = 'active' and (l.rules_synced_version <> r.version or l.issuer_frozen <> (a.status = 'frozen')))
)
order by l.agent_id limit 100;
