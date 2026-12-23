"""Random faults and random queries for run_random.py."""

import random

SIZES = {"payments": 300000, "merchants": 500, "refunds": 3000}
COLUMNS = {
    "payments": {"number": ["amount", "customer_id", "merchant_id"], "text": ["reference", "status"], "time": ["created_at"]},
    "merchants": {"number": ["balance"], "text": ["name"], "time": []},
    "refunds": {"number": ["amount", "payment_id"], "text": [], "time": []},
}
INDEXES = ["payments_reference", "payments_merchant", "payments_customer", "payments_status", "payments_created",
           "refunds_payment", "payments_pkey", "merchants_pkey"]


def some_rows(r, table):
    n = min(r.choice([1, 1, 5, 50, 1000]), SIZES[table] // 5)
    return n, "id in (" + ",".join(map(str, r.sample(range(1, SIZES[table] + 1), n))) + ")"


def some_column(r, kind):
    table = r.choice([t for t in COLUMNS if COLUMNS[t][kind]])
    return table, r.choice(COLUMNS[table][kind])


def number_off(r):
    t, c = some_column(r, "number")
    n, rows = some_rows(r, t)
    change = r.choice(["+ 1", "- 1", "* 10", "* -1", "+ 100"])
    return f"{n} rows, {t}.{c} {change}", f"update {t} set {c} = {c} {change} where {rows}"


def text_changed(r):
    t, c = some_column(r, "text")
    n, rows = some_rows(r, t)
    change = r.choice(["{} || ' '", "upper({})", "left({}, 6)", "''", "replace({}, 'a', chr(1072))", "reverse({})"])
    return f"{n} rows, {t}.{c} = {change.format(c)}", f"update {t} set {c} = {change.format(c)} where {rows}"


def time_shifted(r):
    n, rows = some_rows(r, "payments")
    by = r.choice(["1 microsecond", "1 second", "1 hour", "1 day", "1 year"])
    return f"{n} payments shifted by {by}", f"update payments set created_at = created_at + interval '{by}' where {rows}"


def rows_missing(r):
    t = r.choice(list(SIZES))
    n, rows = some_rows(r, t)
    return f"{n} rows missing from {t}", f"delete from {t} where {rows}"


def rows_twice(r):
    n, rows = some_rows(r, "payments")
    return f"{n} payments twice", ("insert into payments select id + 900000000, reference, merchant_id, customer_id, amount, status, created_at "
                                   f"from payments where {rows}")


def rows_swapped(r):
    a, b = r.sample(range(1, 300001), 2)
    c = r.choice(["amount", "reference", "merchant_id"])
    return f"two payments with swapped {c}", (f"update payments p set {c} = q.{c} from payments q "
                                              f"where (p.id, q.id) in (({a}, {b}), ({b}, {a}))")


def index_gone(r):
    name = r.choice(INDEXES)
    drop = f"alter table {name[:-5]} drop constraint {name}" if name.endswith("pkey") else f"drop index {name}"
    # Without a primary key replicated updates need another way to find rows.
    extra = f"; alter table {name[:-5]} replica identity full" if name.endswith("pkey") else ""
    return f"index {name} missing", drop + extra


def other_sorting(r):
    t, c = some_column(r, "text")
    kind = r.choice(['"C"', '"en-x-icu"', '"sv-x-icu"', "ignoring case"])
    first = ""
    if kind == "ignoring case":
        first, use = "create collation anycase (provider = icu, locale = 'und-u-ks-level2', deterministic = false); ", "anycase"
    else:
        use = kind
    return f"{t}.{c} sorted by {kind}", f"{first}alter table {t} alter column {c} type text collate {use}"


def other_type(r):
    t, c, to = r.choice([
        ("payments", "amount", "numeric"), ("payments", "amount", "numeric(14,2)"), ("payments", "amount", "double precision"),
        ("payments", "amount", "real"), ("payments", "amount", "int"), ("payments", "customer_id", "bigint"),
        ("payments", "created_at", "timestamp"), ("payments", "created_at", "date"), ("payments", "created_at", "timestamptz(0)"),
        ("payments", "reference", "varchar(200)"), ("payments", "reference", "char(40)"), ("payments", "status", "varchar(20)"),
        ("merchants", "balance", "numeric"), ("merchants", "name", "char(30)"), ("merchants", "id", "bigint"),
        ("refunds", "amount", "real"), ("refunds", "payment_id", "int")])
    return f"{t}.{c} is {to}", f"alter table {t} alter column {c} type {to}"


def function_changed(r):
    name, body = r.choice([
        ("rounds up", "select ceil($1 * 29 / 1000.0)::bigint + 30"), ("another fee", "select $1 * 29 / 1000 + 31"),
        ("wrong for large amounts", "select case when $1 > 99000 then 0 else $1 * 29 / 1000 + 30 end"),
        ("returns nothing", "select null::bigint"), ("slow", "select $1 * 29 / 1000 + 30 from pg_sleep(0.01)"),
        ("fails for some amounts", "select $1 * 29 / 1000 + 30 + 0 / ($1 % 50)")])
    return f"fee_for {name}", f"create or replace function fee_for(amount bigint) returns bigint language sql volatile as '{body}'"


def permission_gone(r):
    what = r.choice(["select on payments", "select on merchants", "select on refunds", "execute on function fee_for"])
    who = "public, app" if "function" in what else "app"
    return f"no permission: {what}", f"revoke {what} from {who}"


def rows_hidden(r):
    t = r.choice(list(SIZES))
    part = r.choice([2, 100, 5000])
    return f"one row in {part} of {t} hidden by a policy", (
        f"alter table {t} enable row level security; create policy hide on {t} for select to app using (id % {part} <> 1)")


def other_setting(r):
    name, value = r.choice([
        ("timezone", "'Asia/Kolkata'"), ("timezone", "'Europe/London'"), ("datestyle", "'SQL, DMY'"), ("intervalstyle", "'iso_8601'"),
        ("extra_float_digits", "0"), ("bytea_output", "'escape'"), ("enable_indexscan", "off"), ("enable_bitmapscan", "off"),
        ("enable_hashjoin", "off"), ("enable_sort", "off"), ("work_mem", "'64kB'"), ("random_page_cost", "1000"),
        ("statement_timeout", "'5ms'"), ("jit_above_cost", "0"), ("plan_cache_mode", "force_generic_plan"),
        ("default_transaction_isolation", "'serializable'"), ("search_path", "'pg_catalog'"), ("enable_seqscan", "off")])
    where = r.choice(["database postgres", "role app"])
    return f"{name} = {value} for {where}", f"alter {where} set {name} = {value}"


def table_in_the_way(r):
    t = r.choice(list(SIZES))
    keep = r.choice(["true", "id % 2 = 0", "false"])
    return f"an older {t} found first, holding rows where {keep}", (
        f"create schema app authorization app; create table app.{t} as select * from {t} where {keep}; "
        f"alter table app.{t} owner to app; create index on app.{t} (id)")


def new_rows_lost(r):
    part = r.choice([1, 2, 10])
    return f"one new payment in {part} lost", (
        "create function lose() returns trigger language plpgsql as "
        f"$$ begin if new.id % {part} = 0 then return null; end if; return new; end $$; "
        "create trigger lose before insert on payments for each row execute function lose(); "
        "alter table payments enable always trigger lose")


def new_rows_altered(r):
    change = r.choice(["new.amount := new.amount / 100 * 100", "new.created_at := now()", "new.status := 'paid'", "new.reference := lower(new.reference)"])
    return f"new payments altered: {change}", (
        f"create function alter_new() returns trigger language plpgsql as $$ begin {change}; return new; end $$; "
        "create trigger alter_new before insert on payments for each row execute function alter_new(); "
        "alter table payments enable always trigger alter_new")


def bad_statistics(r):
    t = r.choice(list(SIZES))
    return f"no statistics for {t}", (f"alter table {t} set (autovacuum_enabled = false); "
                                      f"delete from pg_statistic where starelid = '{t}'::regclass")


def column_gone(r):
    t, c = r.choice([("payments", "customer_id"), ("payments", "status"), ("merchants", "balance"), ("refunds", "amount")])
    return f"{t}.{c} renamed", f"alter table {t} rename {c} to {c}_old"


FAULTS = [number_off, text_changed, time_shifted, rows_missing, rows_twice, rows_swapped, index_gone, other_sorting, other_type,
          function_changed, permission_gone, rows_hidden, other_setting, table_in_the_way, new_rows_lost, new_rows_altered,
          bad_statistics, column_gone]


def fault(seed):
    r = random.Random(f"fault {seed}")
    kind = r.choice(FAULTS)
    return kind.__name__, *kind(r)


VALUES = ["p.id", "p.reference", "p.amount", "p.status", "p.created_at", "p.customer_id", "p.amount / 100.0", "p.amount::float8 / 3",
          "(p.amount * 0.029)::numeric(12,2)", "upper(p.reference)", "length(p.reference)", "right(p.reference, 4)", "p.created_at::date",
          "to_char(p.created_at, 'DD Mon YYYY')", "extract(epoch from p.created_at)", "extract(dow from p.created_at)",
          "date_trunc('week', p.created_at)", "case when p.amount > 50000 then 'large' else 'small' end", "md5(p.reference)",
          "fee_for(p.amount)", "jsonb_build_object('id', p.id, 'amount', p.amount)", "p.created_at at time zone 'UTC'", "p.amount % 7",
          "nullif(p.status, 'paid')", "p.created_at + interval '1 month'", "p.reference ilike 'pay%'", "row(p.id, p.status)",
          "array[p.amount, p.customer_id]", "p.created_at - timestamptz '2026-01-01 UTC'"]
TOTALS = ["count(*)", "sum(p.amount)", "avg(p.amount)", "min(p.created_at)", "max(p.amount)", "count(distinct p.customer_id)",
          "stddev(p.amount)", "string_agg(p.reference, ',' order by p.id)", "array_agg(p.id order by p.id)", "max(p.reference)",
          "percentile_cont(0.5) within group (order by p.amount)", "bool_or(p.status = 'failed')", "min(p.reference)",
          "sum(p.amount) filter (where p.status = 'paid')", "sum(fee_for(p.amount))", "json_agg(p.amount order by p.id)"]
GROUPS = ["p.status", "p.created_at::date", "date_trunc('month', p.created_at)", "p.customer_id", "p.amount > 50000", "left(p.reference, 4)"]
WINDOWS = ["row_number() over (order by p.created_at, p.id)", "sum(p.amount) over (order by p.id)", "lag(p.amount) over (order by p.id)",
           "rank() over (order by p.amount)", "ntile(4) over (order by p.id)", "first_value(p.reference) over (order by p.reference, p.id)"]


def query(seed):
    """One random query as a pgbench script, and how far its answer is defined:
    "full", "rows" when only their order is open, or "cut" when a limit may rightly pick other rows."""
    r = random.Random(f"query {seed}")
    m, c, i = r"\set m random(1, 500)", r"\set c random(1, 20000)", r"\set i random(1, 299000)"
    sets, where = r.choice([
        (m, "p.merchant_id = :m"), (m, "p.merchant_id = :m and p.status = 'paid'"), (m, "p.merchant_id = :m and p.amount > 90000"),
        (m, "p.merchant_id = :m and p.created_at >= timestamptz '2026-11-01 UTC'"), (c, "p.customer_id = :c"),
        (c, "p.customer_id in (:c, 7, 99)"), (i, "p.id = :i"), (i, "p.id >= :i and p.id < :i + 40"), ("", "p.status = 'failed'")])
    source = "payments p"
    values = r.sample(VALUES, r.randint(1, 4))
    join = r.random()
    if join < 0.2:
        source, values = "payments p join merchants m on m.id = p.merchant_id", values + ["m.name"]
    elif join < 0.35:
        source, values = "payments p left join refunds r on r.payment_id = p.id", values + ["r.amount"]
    elif join < 0.45:
        where += " and exists (select 1 from refunds r where r.payment_id = p.id)"
    way = r.choice(["rows", "rows", "groups", "groups", "one", "window", "distinct", "cte"])
    if way == "one":
        return sets, f"select {', '.join(r.sample(TOTALS, r.randint(1, 4)))} from {source} where {where}", "full"
    if way == "groups":
        keys = r.sample(GROUPS, r.randint(1, 2))
        text = f"select {', '.join(keys + r.sample(TOTALS, r.randint(1, 3)))} from {source} where {where} group by {', '.join(keys)}"
        full = ", ".join(map(str, range(1, len(keys) + 1)))
        partial = "1"
    elif way == "distinct":
        text = f"select distinct {r.choice(GROUPS)} from {source} where {where}"
        full = partial = "1"
    else:
        if way == "window":
            values.append(r.choice(WINDOWS))
        if way == "cte":
            text = f"with chosen as (select * from payments p where {where}) select {', '.join(v for v in values if v[:2] not in ('m.', 'r.'))} from chosen p"
        else:
            text = f"select {', '.join(values)} from {source} where {where}"
        full = r.choice(["p.id", "p.id desc", "p.created_at, p.id", "p.reference, p.id", "p.amount desc, p.id"])
        partial = r.choice(["p.created_at", "p.status", "p.amount desc", "p.reference"])
    order = r.choice(["full", "full", "partial", "none"])
    if order != "none":
        text += f" order by {full if order == 'full' else partial}"
    limited = r.random() < 0.4
    if limited:
        text += f" limit {r.choice([1, 5, 25])}" + r.choice(["", " offset 3"])
    return sets, text, "full" if order == "full" else "cut" if limited else "rows"
