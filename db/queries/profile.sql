-- name: GetOwnerProfile :one
select * from owner_profiles where owner_id = $1;

-- name: UpsertOwnerProfile :one
-- One statement, so concurrent writes for the same owner never hit a unique violation: the last writer wins.
insert into owner_profiles (owner_id, name, email, phone, line_one, line_two, city, region, postal_code, country)
values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
on conflict (owner_id) do update set
  name = excluded.name, email = excluded.email, phone = excluded.phone, line_one = excluded.line_one,
  line_two = excluded.line_two, city = excluded.city, region = excluded.region, postal_code = excluded.postal_code,
  country = excluded.country, updated_at = now()
returning *;
