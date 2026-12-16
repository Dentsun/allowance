-- The owner and agent come from the purchase, so no caller can name ones that do not match. It reports the rows
-- written: 0 means the purchase does not exist. The event is scheduled, due as soon as it is written, only if the owner
-- has a webhook now (ADR 0091). The check locks the webhook row for key share, so a DELETE of the webhook waits for this
-- transaction and then gives the event up; an upsert of the webhook does not change its key and is not held up.
-- name: InsertEvent :execrows
insert into events (owner_id, agent_id, purchase_id, type, payload, created_at, next_attempt_at)
select a.owner_id, a.id, p.id, sqlc.arg(type)::text, sqlc.arg(payload)::jsonb, sqlc.arg(created_at)::timestamptz,
  case when exists (select 1 from owner_webhooks w where w.owner_id = a.owner_id for key share) then sqlc.arg(created_at)::timestamptz end
from purchases p join agents a on a.id = p.agent_id where p.id = sqlc.arg(purchase_id)::uuid;

-- Claims one due event (ADR 0091): raises its attempt count and moves next_attempt_at to the time of the attempt after this
-- one, so the gap that follows is also the lease of a claim whose result is never recorded. An event is due when
-- its time has come, it is still pending, 24 hours have not passed since it was written, its owner still has a webhook,
-- and every earlier scheduled event of its purchase (a lower seq, ADR 0097) is delivered or given up. @busy holds the
-- owners that already have as many sends under way as they may. The row comes back with the owner's webhook as read now.
-- name: ClaimEvent :one
with due as (
  select e.id from events e
  where e.next_attempt_at <= sqlc.arg(now)::timestamptz
    and e.delivered_at is null and e.gave_up_at is null
    and e.created_at + interval '24 hours' >= sqlc.arg(now)::timestamptz
    and e.owner_id <> all(coalesce(sqlc.arg(busy)::uuid[], '{}'::uuid[]))
    and exists (select 1 from owner_webhooks w where w.owner_id = e.owner_id)
    and not exists (
      select 1 from events x
      where x.purchase_id = e.purchase_id and x.seq < e.seq
        and x.next_attempt_at is not null and x.delivered_at is null and x.gave_up_at is null)
  order by e.seq
  limit 1
  for update of e skip locked
)
update events e set
  attempts = e.attempts + 1,
  next_attempt_at = sqlc.arg(now)::timestamptz + case e.attempts + 1
    when 1 then interval '1 minute' when 2 then interval '5 minutes' when 3 then interval '25 minutes'
    when 4 then interval '2 hours' else interval '6 hours' end
from due, owner_webhooks w
where e.id = due.id and w.owner_id = e.owner_id
  and e.next_attempt_at <= sqlc.arg(now)::timestamptz and e.delivered_at is null and e.gave_up_at is null
returning e.id, e.owner_id, e.type, e.payload, e.created_at, e.attempts, w.url, w.secret;

-- The statements that record a send's result match the attempt number the send was claimed under, so a send whose
-- claim was taken again records nothing.
-- name: MarkEventDelivered :exec
update events set delivered_at = sqlc.arg(now)::timestamptz
where id = @id and attempts = @attempts and delivered_at is null and gave_up_at is null;

-- After a failed send: gives the event up when its next attempt would fall more than 24 hours after it was written.
-- name: GiveUpLateEvent :exec
update events set gave_up_at = sqlc.arg(now)::timestamptz, next_attempt_at = null
where id = @id and attempts = @attempts and delivered_at is null and gave_up_at is null
  and next_attempt_at > created_at + interval '24 hours';

-- Events whose time has come but are past 24 hours, such as after a gateway was down. It reports how many it gave up.
-- name: GiveUpStaleEvents :execrows
update events set gave_up_at = sqlc.arg(now)::timestamptz, next_attempt_at = null
where next_attempt_at <= sqlc.arg(now)::timestamptz and delivered_at is null and gave_up_at is null
  and created_at + interval '24 hours' < sqlc.arg(now)::timestamptz;

-- name: GiveUpOwnerEvents :exec
update events set gave_up_at = sqlc.arg(now)::timestamptz, next_attempt_at = null
where owner_id = @owner_id and next_attempt_at is not null and delivered_at is null and gave_up_at is null;

-- The owner's events numbered above @after, lowest first, for the read route (ADR 0097).
-- name: ListOwnerEvents :many
select seq, id, type, payload, created_at from events
where owner_id = @owner_id and seq > @after
order by seq
limit @lim;
