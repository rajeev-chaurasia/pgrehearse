select setseed(0.42);
insert into merchants
  select i, (array['north ', 'South ', 'east-', 'West '])[1 + i % 4] || substr(md5(i::text), 1, 8), 0
  from generate_series(1, 500) i;
insert into payments
  select i, (array['pay_', 'PAY-', 'pay-', 'Pay_'])[1 + i % 4] || substr(md5(i::text), 1, 12),
    1 + floor(random() * 500), 1 + floor(random() * 20000), 100 + floor(random() * 100000),
    case when i % 10000 = 7 then 'failed' else 'paid' end,
    date_trunc('hour', timestamptz '2026-12-01' - random() * interval '90 days')
  from generate_series(1, 300000) i;
insert into refunds select i, i * 97, 50 from generate_series(1, 3000) i;
