-- Hand-picked faults. Each block runs on the upgraded copy.
=== refunds on the largest payments disappear
delete from refunds where payment_id in (select id from payments where amount > 90000);
=== payments made while the clocks went back are an hour off
update payments set created_at = created_at + interval '1 hour'
where created_at >= '2026-11-01 08:00 UTC' and created_at < '2026-11-01 10:00 UTC';
=== one merchant's name gains an invisible character
update merchants set name = name || chr(8203) where id = 137;
=== one customer's payments belong to another
update payments set customer_id = 778 where customer_id = 777;
=== one merchant's payments stay pending
create function stay() returns trigger language plpgsql as $$ begin return null; end $$;
create trigger stay before update on payments for each row when (old.merchant_id = 42) execute function stay();
alter table payments enable always trigger stay;
=== an index skips one row in fifty
drop index payments_customer;
create index payments_customer on payments (customer_id) where id % 50 <> 0;
update pg_index set indpred = null where indexrelid = 'payments_customer'::regclass;
