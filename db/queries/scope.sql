-- name: AgentBelongsToOwner :one
select exists (select 1 from agents where id = $1 and owner_id = $2);

-- name: PurchaseBelongsToOwner :one
select exists (
  select 1 from purchases p join agents a on a.id = p.agent_id
  where p.id = $1 and a.owner_id = $2
);
