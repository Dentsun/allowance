-- name: CreateOwner :one
insert into owners (email, password_hash) values ($1, $2) returning *;

-- name: GetOwnerByEmail :one
select * from owners where email = $1;

-- name: GetOwnerByID :one
select * from owners where id = $1;

-- name: SetDeliveryAddress :one
update owners set delivery_address = $2 where id = $1 returning *;
