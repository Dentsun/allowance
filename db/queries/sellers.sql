-- name: GetSellerDescriptor :one
select * from seller_descriptors where host = $1;

-- name: UpsertSellerDescriptor :exec
insert into seller_descriptors (host, merchant_id, category, payee_address, deliver_to, api_version, fetched_at)
values ($1, $2, $3, $4, $5, $6, $7)
on conflict (host) do update set merchant_id = excluded.merchant_id, category = excluded.category,
  payee_address = excluded.payee_address, deliver_to = excluded.deliver_to, api_version = excluded.api_version,
  fetched_at = excluded.fetched_at;
