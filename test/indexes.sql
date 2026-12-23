create index payments_reference on payments (reference);
create index payments_merchant on payments (merchant_id, created_at);
create index payments_customer on payments (customer_id);
create index payments_status on payments (status);
create index payments_created on payments (created_at);
create index refunds_payment on refunds (payment_id);
analyze;
