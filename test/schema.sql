create table merchants (id int primary key, name text not null, balance bigint not null);
create table payments (
  id bigint primary key,
  reference text not null,
  merchant_id int not null,
  customer_id int not null,
  amount bigint not null,
  status text not null,
  created_at timestamptz not null default now()
);
create table refunds (id bigint primary key, payment_id bigint not null, amount bigint not null);
create sequence payment_ids start 1000001;
create function fee_for(amount bigint) returns bigint language sql immutable
  as 'select $1 * 29 / 1000 + 30';
create role app login;
grant select, insert, update on all tables in schema public to app;
grant usage on all sequences in schema public to app;
