"""Runs pgrehearse between a payments app and real Postgres databases: does it
find real faults, stay quiet otherwise, and stay out of the app's way?
Usage: run.py faults | moved | quiet [minutes] | broken | driver | gaps | crash | slowcopies"""

import json, math, pathlib, secrets, subprocess, sys, threading, time

HERE = pathlib.Path(__file__).resolve().parent
RESULTS = HERE / "results"
RATE = 500

# name: (share of traffic, pgbench script)
TRAFFIC = {
    "reference": (14, r"""\set id random(1, 300000)
select reference from payments where id = :id \gset
select id, reference, amount, status from payments where reference = :reference;"""),
    "latest": (12, r"""\set m random(1, 500)
select id, reference, amount, status, created_at from payments where merchant_id = :m order by created_at desc, id desc limit 20;"""),
    "total": (10, r"""\set m random(1, 500)
select count(*) as payments, sum(amount) as total from payments where merchant_id = :m;"""),
    "days": (6, r"""\set m random(1, 500)
select date_trunc('day', created_at) as day, sum(amount) as total from payments where merchant_id = :m group by 1 order by 1;"""),
    "names": (3, "select id, name from merchants order by name;"),
    "balance": (8, r"""\set m random(1, 500)
select name, balance from merchants where id = :m;"""),
    "failed": (5, "select id, reference, created_at from payments where status = 'failed' order by created_at, id limit 20;"),
    "customer": (8, r"""\set c random(1, 20000)
select id, amount, status from payments where customer_id = :c order by id;"""),
    "refunds": (5, r"""\set m random(1, 500)
select r.id, r.amount, p.reference from refunds r join payments p on p.id = r.payment_id where p.merchant_id = :m order by r.id;"""),
    "fee": (5, r"""\set id random(1, 300000)
select id, amount, fee_for(amount) as fee from payments where id = :id;"""),
    "pay": (7, r"""\set m random(1, 500)
\set c random(1, 20000)
\set a random(100, 100000)
begin;
insert into payments (id, reference, merchant_id, customer_id, amount, status) values (nextval('payment_ids'), 'pay_' || md5(random()::text), :m, :c, :a, 'pending');
update merchants set balance = balance + :a where id = :m;
select balance from merchants where id = :m;
commit;"""),
    "capture": (9, "update payments set status = 'paid' where id = (select id from payments where status = 'pending' order by id desc limit 1 for update skip locked);"),
    # Harmless differences the checker must not report.
    "trap_time": (2, r"""\set id random(1, 300000)
select id, amount, now() as seen_at from payments where id = :id;"""),
    "trap_random": (1, r"""\set id random(1, 300000)
select id, random() as score from payments where id = :id;"""),
    "trap_coin": (1, r"""\set id random(1, 300000)
select id, random() < 0.5 as sampled from payments where id = :id;"""),
    "trap_order": (1, r"""\set c random(1, 20000)
select id, amount from payments where customer_id = :c;"""),
    "trap_first_ten": (2, r"""\set m random(1, 500)
select id, reference from payments where merchant_id = :m limit 10;"""),
    "trap_ties": (1, r"""\set m random(1, 500)
select id, amount, created_at from payments where merchant_id = :m order by created_at desc limit 20 offset 30;"""),
}

# name: (plant, undo, what counts as caught, queries it may touch)
MONEY = ["latest", "total", "days", "customer", "trap_order", "trap_ties", "refunds", "fee", "reference", "trap_time"]
FAULTS = {
    "changed sort order": (
        'alter table merchants alter column name type text collate "C"',
        "alter table merchants alter column name type text collate \"default\"",
        "sort order changed", ["names"]),
    "changed amount": (
        "update payments set amount = amount + 1 where id = 4242",
        "update payments set amount = amount - 1 where id = 4242", "different values", MONEY),
    "missing row": (
        "create table kept as select * from payments where id = 4343; delete from payments where id = 4343",
        "insert into payments select * from kept; drop table kept", "different values", MONEY),
    "duplicate row": (
        "insert into payments select 900000001, reference, merchant_id, customer_id, amount, status, created_at from payments where id = 4444",
        "delete from payments where id = 900000001", "different values", MONEY),
    "wrong time zone": (
        "alter database postgres set timezone = 'America/New_York'",
        "alter database postgres reset timezone", "different values", ["latest", "days", "failed", "trap_ties", "trap_time"]),
    "missing function": (
        "alter function fee_for rename to fee_for_old", "alter function fee_for_old rename to fee_for",
        "error: function", ["fee"]),
    "missing permission": (
        "revoke select on refunds from app", "grant select on refunds to app",
        "error: permission denied", ["refunds"]),
    "dropped index": (
        "drop index payments_customer", "create index payments_customer on payments (customer_id)",
        "slow", ["customer", "trap_order"]),
    "outdated statistics": (
        "alter table payments set (autovacuum_enabled = false); delete from pg_statistic where starelid = 'payments'::regclass",
        "alter table payments reset (autovacuum_enabled); analyze payments", "slow", list(TRAFFIC)),
}


def sh(*args, check=True, **kw):
    done = subprocess.run(args, capture_output=True, text=True, **kw)
    if check and done.returncode:
        raise SystemExit(f"{' '.join(args[:6])} failed: {done.stderr.strip()[-800:]}")
    return done


class Rig:
    def __init__(self, name):
        self.name, self.net = name, f"pgrehearse_{name}"
        self.volumes = []
        # Made up for each run and gone with its containers.
        self.password = secrets.token_hex(16)

    def box(self, role):
        return f"{self.net}_{role}"

    def __enter__(self):
        sh("docker", "network", "create", self.net)
        return self

    def __exit__(self, *_):
        for role in ("live", "same", "new", "tool", "app"):
            sh("docker", "rm", "-f", "-v", self.box(role), check=False)
        for v in self.volumes:
            sh("docker", "volume", "rm", v, check=False)
        sh("docker", "network", "rm", self.net, check=False)

    def database(self, role, image, volume=None):
        mount = ["-v", f"{volume}:/var/lib/postgresql/data"] if volume else []
        sh("docker", "run", "-d", "--name", self.box(role), "--network", self.net, *mount,
           "-e", f"POSTGRES_PASSWORD={self.password}", image, "-c", "wal_level=logical")

    def ready(self, *roles):
        for role in roles:
            for _ in range(80):
                if sh("docker", "exec", self.box(role), "pg_isready", "-qh", "127.0.0.1", "-U", "postgres", check=False).returncode == 0:
                    break
                time.sleep(0.5)
            else:
                raise SystemExit(f"{role} did not start")

    def sql(self, role, text):
        return sh("docker", "exec", "-i", self.box(role), "psql", "-U", "postgres", "-qAt",
                  "-v", "ON_ERROR_STOP=1", input=text).stdout.strip()

    def file(self, role, name):
        self.sql(role, (HERE / name).read_text())

    def schema(self, role):
        self.file(role, "schema.sql")
        self.sql(role, f"alter role app password '{self.password}'")

    def subscribe(self, role, options=""):
        host = self.box("live")
        self.sql(role, f"create subscription copy_{role} connection 'host={host} user=postgres password={self.password} dbname=postgres' "
                       f"publication everything {options};"
                       "grant execute on function pg_replication_origin_progress(text, boolean) to app;")

    def fingerprint(self, role):
        return self.sql(role, "select (select count(*) || ' ' || sum(hashtextextended(p::text, 0)) from payments p) || ' ' ||"
                              "(select sum(hashtextextended(m::text, 0)) from merchants m)")

    def settled(self):
        """Wait until both copies hold exactly the live data."""
        for _ in range(60):
            seen = {self.fingerprint(r) for r in ("live", "same", "new")}
            if len(seen) == 1:
                return
            time.sleep(1)
        raise SystemExit("copies never matched the live database, so the test is not valid")

    def upgraded(self):
        self.database("live", "postgres:16")
        self.database("same", "postgres:16")
        self.database("new", "postgres:17")
        self.ready("live", "same", "new")
        for role in ("live", "same", "new"):
            self.schema(role)
        self.file("live", "seed.sql")
        self.file("live", "indexes.sql")
        self.sql("live", "create publication everything for all tables")
        for role in ("same", "new"):
            self.subscribe(role)
        self.settled()
        for role in ("same", "new"):
            self.file(role, "indexes.sql")
        # Rows sit in a different order on the new copy, as after a real reload.
        self.sql("new", "cluster payments using payments_reference; analyze payments")

    def moved(self):
        """The new copy is the live database's own files, opened on another
        Linux base image that sorts text differently."""
        def copy(role):
            sh("docker", "run", "--rm", "-u", "0", "-v", f"{self.net}_live:/from", "-v", f"{self.net}_{role}:/to",
               "--entrypoint", "sh", "postgres:16-alpine", "-c",
               "cp -a /from/. /to/" + (" && chown -R 999:999 /to" if role == "new" else ""))
        for role in ("live", "same", "new"):
            self.volumes.append(f"{self.net}_{role}")
            sh("docker", "volume", "create", f"{self.net}_{role}")
        self.database("live", "postgres:16-alpine", f"{self.net}_live")
        self.ready("live")
        self.schema("live")
        self.file("live", "seed.sql")
        self.file("live", "indexes.sql")
        self.sql("live", "create publication everything for all tables;")
        for role in ("same", "new"):
            self.sql("live", f"select pg_create_logical_replication_slot('copy_{role}', 'pgoutput')")
        sh("docker", "stop", self.box("live"))
        copy("same"), copy("new")
        sh("docker", "start", self.box("live"))
        self.database("same", "postgres:16-alpine", f"{self.net}_same")
        self.database("new", "postgres:16", f"{self.net}_new")
        self.ready("live", "same", "new")
        for role in ("same", "new"):
            self.sql(role, "select pg_drop_replication_slot(slot_name) from pg_replication_slots; drop publication everything;")
            self.subscribe(role, f"with (copy_data = false, create_slot = false, slot_name = copy_{role})")

    def start_tool(self, copy_password=None):
        sh("docker", "rm", "-f", self.box("tool"), check=False)
        sh("docker", "run", "-d", "--name", self.box("tool"), "--network", self.net,
           "-v", f"{HERE.parent}/bin:/tool:ro", "-e", f"PGPASSWORD={copy_password or self.password}", "--entrypoint", "/tool/pgrehearse", "postgres:16-alpine",
           "-live", self.box("live") + ":5432", "-unchanged", self.box("same") + ":5432", "-changed", self.box("new") + ":5432",
           "-user", "app", "-db", "postgres")

    def reports(self):
        out = sh("docker", "logs", self.box("tool"))
        return [json.loads(line) for line in out.stdout.splitlines()]

    def ask(self, *queries):
        """Run queries through the tool in one session, as a person would."""
        return sh("docker", "exec", "-e", f"PGPASSWORD={self.password}", self.box("live"), "psql", "-qAt", "-h", self.box("tool"),
                  "-p", "6432", "-U", "app", "postgres", *[a for q in queries for a in ("-c", q)], check=False)

    def report(self, until, seconds=20):
        """The first running total that satisfies until, or the last one."""
        for _ in range(seconds):
            seen = self.reports()
            if seen and until(seen[-1]):
                break
            time.sleep(1)
        return self.reports()[-1]

    def log(self):
        return sh("docker", "logs", self.box("tool")).stderr.strip()

    def stop_tool(self):
        time.sleep(2)
        sh("docker", "stop", self.box("tool"))
        return self.reports()[-1]

    def app(self, seconds, log=False, through="tool"):
        """Run the payments app. Returns pgbench's own account."""
        scripts = HERE / "results" / f"traffic_{self.name}"
        scripts.mkdir(parents=True, exist_ok=True)
        for old in scripts.glob("log*"):
            old.unlink()
        files = []
        for name, (share, text) in TRAFFIC.items():
            (scripts / f"{name}.sql").write_text(text + "\n")
            files += ["-f", f"/traffic/{name}.sql@{share}"]
        extra = ["--log", "--log-prefix=/traffic/log"] if log else []
        done = sh("docker", "run", "--rm", "--name", self.box("app"), "--network", self.net, "-v", f"{scripts}:/traffic",
                  "-e", f"PGPASSWORD={self.password}", "postgres:16", "pgbench", "-h", self.box(through), "-p", "6432" if through == "tool" else "5432", "-U", "app", "-n", "-M", "prepared",
                  "-c", "20", "-j", "4", "-R", str(RATE), "-T", str(seconds), *extra, *files, "postgres", check=False)
        ran = {}
        for line in done.stdout.splitlines():
            for key in ("number of transactions actually processed", "number of failed transactions", "latency average", "tps"):
                if line.startswith(key) and key not in ran:
                    ran[key] = line.split(":", 1)[-1].split("=")[-1].strip()
        ran["ok"] = done.returncode == 0 and "abort" not in done.stderr
        if not ran["ok"]:
            ran["said"] = done.stderr[-1500:]
        return ran


def script_of(query):
    squeeze = lambda s: "".join(s.split()).rstrip(";")
    for name, (_, text) in TRAFFIC.items():
        for line in text.splitlines():
            parts = [w for w in squeeze(line).split(":")]
            if squeeze(query).startswith(parts[0]) and len(parts[0]) > 25:
                if name.startswith("trap") or squeeze(query)[len(parts[0]):].startswith("$") or len(parts) == 1:
                    return name
    return query


def share(r):
    return 100 * r["checked"] / r["reads"] if r["reads"] else 0


def judge_fault(r, caught_by, allowed):
    found = [(script_of(p["query"]), p["kind"]) for p in r["problems"]]
    found += [(script_of(s["query"]), "slow") for s in r["slow"]]
    caught = [f for f in found if f[1].startswith(caught_by) and f[0] in allowed]
    wrong = [f for f in found if f[0] not in allowed]
    return bool(caught), found, wrong


def one_fault(rig, name, caught_by, allowed, seconds):
    rig.start_tool()
    app = rig.app(seconds)
    r = rig.stop_tool()
    caught, found, wrong = judge_fault(r, caught_by, allowed)
    print(f"{'CAUGHT' if caught else 'MISSED'}  {name}  checked {share(r):.0f}%  app ok {app['ok']}  {found}"
          + (f"  FALSE ALARM {wrong}" if wrong else ""), flush=True)
    return {"fault": name, "caught": caught, "false_alarms": wrong, "app": app, "report": r}


def faults(seconds=60, only=None):
    out = []
    with Rig("faults") as rig:
        rig.upgraded()
        for name, (plant, undo, caught_by, allowed) in FAULTS.items():
            if only and only not in name:
                continue
            rig.sql("new", plant)
            out.append(one_fault(rig, name, caught_by, allowed, seconds))
            rig.sql("new", undo)
            rig.settled()
    return out


def moved(seconds=60):
    with Rig("moved") as rig:
        rig.moved()
        return [one_fault(rig, "broken text index", "rows missing", ["reference", "names"], seconds)]


def quiet(minutes):
    """No faults. Every so often one copy is held back for a few seconds."""
    with Rig("quiet") as rig:
        rig.upgraded()
        rig.start_tool()
        stop = threading.Event()

        def hold_back():
            role = "new"
            while not stop.wait(20):
                rig.sql(role, "begin; lock table payments, merchants in share row exclusive mode; select pg_sleep(3); commit")
                role = "same" if role == "new" else "new"
        t = threading.Thread(target=hold_back)
        t.start()
        app = rig.app(int(minutes * 60))
        stop.set()
        t.join()
        r = rig.stop_tool()
        rig.settled()
    alarms = r["problems"] + r["slow"]
    print(f"{'PASS' if not alarms else 'FAIL'}  false alarms {len(alarms)}  reads {r['reads']}  checked {share(r):.1f}%  app {app}")
    print("  timing gaps", r["timing_gaps"], " harmless", r["harmless"], " unchecked", r["unchecked"], " waiting", r["waiting"], " unsure", len(r["unsure"]))
    print("  verdict", r["verdict"], r["why"], " copies", r["copies"], " never read", r["tables_never_read"],
          f" asked live again {r['asked_live_again']} times")
    for a in alarms + r["unsure"]:
        print("  ", json.dumps(a)[:700])
    return {"minutes": minutes, "app": app, "report": r}


def waits():
    """How long the app waited for each request, less any late start by pgbench."""
    out = []
    for f in (RESULTS / "traffic_broken").glob("log*"):
        for line in f.read_text().splitlines():
            p = line.split()
            out.append((int(p[4]) + int(p[5]) / 1e6, (int(p[2]) - int(p[6])) / 1000))
    return out


def gaps():
    """One test for each way the tool could wrongly look sure of itself."""
    out = {}

    def show(name, good, r):
        out[name] = {"ok": bool(good), "report": r}
        found = [(p["kind"], p["query"][:60]) for p in r["problems"]]
        print(f"{'OK    ' if good else 'WRONG '} {name}: {r['verdict']} {r['why']} {found}"
              + (f"  unchecked {r['unchecked']}" if r["unchecked"] else ""), flush=True)

    with Rig("gaps") as rig:
        rig.upgraded()
        for role in ("live", "same", "new"):
            rig.sql(role, """
                create table archive (id int primary key);
                create view daily as select date_trunc('day', created_at) as day, count(*) as n from payments group by 1;
                create function strict_fee(x bigint) returns bigint language plpgsql as
                  $$ begin if x > 5 then raise exception 'too big'; end if; return x; end $$;
                create function to_tokyo() returns int language sql as $$ select set_config('timezone', 'Asia/Tokyo', false); select 1 $$;
                create function yearly() returns int language sql as $$ select 1 $$;
                grant select on archive, daily to app""")
        for role in ("same", "new"):
            rig.sql(role, "alter subscription copy_%s refresh publication" % role)
        rig.settled()

        def scenario(name, asks, good, until=lambda r: r["reads"] and not r["waiting"]):
            rig.start_tool()
            time.sleep(2)
            for q in asks:
                rig.ask(*(q if isinstance(q, tuple) else (q,)))
            show(name, good(r := rig.report(until)), r)
            rig.stop_tool()

        one = lambda r, kind: len(r["problems"]) == 1 and kind in r["problems"][0]["kind"] and r["verdict"] == "do not switch"

        scenario("nothing wrong", ["select id, amount from payments where id = 7"] * 3,
                 lambda r: r["checked"] == 3 and r["verdict"] == "no problems in what was checked")

        for role in ("same", "new"):
            rig.sql(role, "create table kept as select * from payments where id = 4343; delete from payments where id = 4343")
        scenario("row missing on both copies", ["select id, amount from payments where id = 4343"],
                 lambda r: one(r, "both copies differ from the live database: rows missing"))
        for role in ("same", "new"):
            rig.sql(role, "insert into payments select * from kept; drop table kept")
        for role in ("same", "new"):
            rig.sql(role, "alter function fee_for rename to gone")
        scenario("function missing on both copies", ["select fee_for(100)"], lambda r: one(r, "both copies differ"))
        for role in ("same", "new"):
            rig.sql(role, "alter function gone rename to fee_for")

        rig.sql("new", "create or replace function yearly() returns int language sql as $$ select pg_sleep(30); select 1 $$")
        scenario("rare query never finishes on the changed copy", ["select yearly()"], lambda r: one(r, "no answer in 4s"))

        scenario("fails everywhere in the same way", ["select strict_fee(9)", "select no_such_column from payments"],
                 lambda r: r["checked"] == 2 and not r["problems"])
        rig.sql("new", "create or replace function strict_fee(x bigint) returns bigint language sql as 'select x'")
        scenario("fails on live but works on the changed copy", ["select strict_fee(9)"], lambda r: one(r, "error only on the unchanged copy"))

        scenario("table nobody read, and one read through a view",
                 ["select count(*) from daily", "select id from merchants where id = 1"],
                 lambda r: r["tables_never_read"] == ["archive", "refunds"] and len(r["too_rare_to_time"]) == 2)

        settings = lambda r: r["unchecked"].get("session has its own settings") and not r["problems"]
        scenario("time zone set in a call", [("select set_config('timezone', 'Asia/Tokyo', false)", "select now()::date, created_at from payments where id = 7")], settings)
        scenario("time zone set inside a function", [("select to_tokyo()", "select created_at from payments where id = 7")], settings)
        scenario("temporary table hides a real one", [("create temp table payments as select 7 as id, 1 as amount", "select amount from payments where id = 7")],
                 lambda r: r["unchecked"].get("session has its own tables") == 1 and not r["problems"])

        tied = "select id from payments where merchant_id = 9 order by date_trunc('month', created_at)"
        cut = "select amount from payments where merchant_id = 9 order by status limit 5"
        scenario("tied rows sorted by a column that is not returned", [tied, cut] * 3,
                 lambda r: r["checked"] == 6 and not r["problems"] and not r["unsure"])
        rig.sql("new", 'alter table merchants alter column name type text collate "C"')
        scenario("sorted differently by a column that is not returned", ["select id from merchants order by name"], lambda r: one(r, "sort order changed"))
        rig.sql("new", 'alter table merchants alter column name type text collate "default"')

        def stopped(name, plant, undo, good):
            rig.sql("new", plant)
            rig.start_tool()
            app = rig.app(20)
            show(name, app["ok"] and good(r := rig.stop_tool()), r)
            rig.sql("new", undo)
            rig.settled()

        stopped("only the changed copy stops updating",
                "create function refuse() returns trigger language plpgsql as $$ begin raise exception 'no'; end $$;"
                "create trigger refuse before insert on payments for each row execute function refuse(); alter table payments enable always trigger refuse",
                "drop trigger refuse on payments",
                lambda r: r["verdict"] == "do not switch" and r["copies"]["changed"]["state"] == "stopped updating" and not r["problems"])
        stopped("a column was renamed, which also stops updates", "alter table merchants rename balance to funds",
                "alter table merchants rename funds to balance",
                lambda r: r["verdict"] == "do not switch" and any("balance" in p["kind"] and "does not exist" in p["kind"] for p in r["problems"]))

        # Last, because a table the copies do not have stops replication for good.
        rig.start_tool()
        app = threading.Thread(target=lambda: out.update(app_while_stopped=rig.app(40)))
        app.start()
        time.sleep(12)
        before = rig.reports()[-1]
        rig.sql("live", "create table brand_new (id int primary key); insert into brand_new values (1)")
        time.sleep(18)
        noticed = rig.reports()[-1]
        app.join()
        r = rig.stop_tool()
        states = [c["state"] for c in r["copies"].values()]
        show("both copies stop updating", before["verdict"].startswith("no problems") and r["verdict"] == "not enough proof"
             and states == ["stopped updating"] * 2 and r["checked"] - noticed["checked"] < 100 and out["app_while_stopped"]["ok"], r)
        print("   checked before", before["checked"], "18 s after the stop", noticed["checked"], "at the end", r["checked"], "| app", out["app_while_stopped"]["ok"])
    print("ALL OK" if all(v["ok"] for v in out.values()) else "SOME WRONG")
    return out


def slowcopies(seconds=60):
    """Copies too slow to keep up: faults must still be caught, and nothing else reported."""
    out = {}
    with Rig("slowcopies") as rig:
        rig.upgraded()
        for role in ("same", "new"):
            sh("docker", "update", "--cpus", "0.2", rig.box(role))
        rig.start_tool()
        rig.app(seconds)
        r = out["no fault"] = rig.stop_tool()
        rig.settled()
        good = not r["problems"] and not r["slow"]
        print(f"{'PASS' if good else 'FAIL'}  slow copies, no fault: false alarms {len(r['problems'] + r['slow'])}  checked {share(r):.0f}%  "
              f"verdict {r['verdict']} {r['why']}  unsure {[(f['kind'], f['count']) for f in r['unsure']]}  unchecked {r['unchecked']}", flush=True)
        for name in ("changed amount", "duplicate row"):
            plant, undo, caught_by, allowed = FAULTS[name]
            rig.sql("new", plant)
            out[name] = one_fault(rig, name, caught_by, allowed, seconds)
            rig.sql("new", undo)
            rig.settled()
    return out


def driver():
    """Run the Go driver tests through the tool, then give it a wrong password
    for the copies and check that the app does not notice."""
    with Rig("driver") as rig:
        rig.upgraded()

        def run_tests(which):
            return sh("docker", "run", "--rm", "--network", rig.net, "-v", f"{HERE.parent}/bin:/tool:ro",
                      "-e", f"PGREHEARSE_TEST_URL=postgres://app:{rig.password}@{rig.box('tool')}:6432/postgres",
                      "--entrypoint", "/tool/driver.test", "postgres:16-alpine", "-test.v", "-test.run", which, check=False)
        rig.start_tool()
        tests = run_tests("Driver")
        print("\n".join(l for l in tests.stdout.splitlines() if not l.startswith("=== ")))
        print("  tool log:", rig.log().replace("\n", " / "))
        r = rig.stop_tool()
        print("  report", {k: r[k] for k in ("reads", "checked", "matched", "harmless", "unchecked", "waiting")}, "problems", r["problems"])
        rig.sql("new", "update payments set amount = amount + 1 where id = 42")
        rig.start_tool()
        run_tests("DriverReusableQueries")
        time.sleep(6)  # a difference is only reported once it has been confirmed
        found = rig.stop_tool()["problems"]
        caught = [f["example_args"] for f in found] == [["42"]]
        print(f"{'CAUGHT' if caught else 'MISSED'}  one changed amount, quiet database, seen by the driver:", found)
        rig.start_tool(copy_password="wrong")
        app = rig.app(8)
        print("  copies refuse sign-in: app ok", app["ok"], "failed", app["number of failed transactions"], "|", rig.log().replace("\n", " / "))
        rig.stop_tool()
    return {"tests_ok": tests.returncode == 0, "caught": caught, "report": r, "found": found, "app_without_copies": app}


def crash():
    """Kill the tool under a running app: alone and restarted, then as one of a pair."""
    out = {}
    with Rig("crash") as rig:
        rig.upgraded()
        for name in ("alone, restarted", "one of a pair"):
            rig.start_tool()
            hosts = [rig.box("tool") + ":6432"]
            if name == "one of a pair":
                sh("docker", "run", "-d", "--name", rig.box("app"), "--network", rig.net, "-v", f"{HERE.parent}/bin:/tool:ro",
                   "-e", f"PGPASSWORD={rig.password}", "--entrypoint", "/tool/pgrehearse", "postgres:16-alpine", "-live", rig.box("live") + ":5432",
                   "-unchanged", rig.box("same") + ":5432", "-changed", rig.box("new") + ":5432", "-user", "app", "-db", "postgres")
                hosts.append(rig.box("app") + ":6432")

            def kill():
                time.sleep(4)
                sh("docker", "kill", rig.box("tool"))
                if name != "one of a pair":
                    sh("docker", "start", rig.box("tool"))
            t = threading.Thread(target=kill)
            t.start()
            done = sh("docker", "run", "--rm", "--network", rig.net, "-v", f"{HERE.parent}/bin:/tool:ro",
                      "-e", f"PGREHEARSE_CRASH_URL=postgres://app:{rig.password}@{','.join(hosts)}/postgres",
                      "--entrypoint", "/tool/driver.test", "postgres:16-alpine", "-test.v", "-test.run", "ToolCrash", check=False)
            t.join()
            out[name] = [l.strip() for l in done.stdout.splitlines() if "requests" in l or "FAIL" in l]
            print(name, out[name], flush=True)
            sh("docker", "rm", "-f", rig.box("app"), check=False)
    return out


def broken():
    """Break a copy four ways while the app keeps working."""
    steps = [
        ("new stopped", ["docker", "kill", "new"], ["docker", "start", "new"]),
        ("new frozen", ["docker", "pause", "new"], ["docker", "unpause", "new"]),
        ("new very slow", ["docker", "update", "--cpus", "0.05", "new"], ["docker", "update", "--cpus", "8", "new"]),
        ("unchanged stopped", ["docker", "kill", "same"], ["docker", "start", "same"]),
    ]
    phases = []
    with Rig("broken") as rig:
        rig.upgraded()
        begin = time.time()
        rig.app(12, log=True, through="live")
        phases.append(("no tool at all", begin + 3, time.time()))
        rows = waits()
        rig.start_tool()
        total = 10 + 30 * len(steps)

        def disturb():
            def do(cmd):
                sh(*cmd[:-1], rig.box(cmd[-1]))
            phases.append(("all healthy", time.time() + 2, time.time() + 10))
            time.sleep(10)
            for name, hurt, heal in steps:
                begin = time.time()
                do(hurt)
                time.sleep(max(0, begin + 15 - time.time()))
                phases.append((name, begin, time.time()))
                do(heal)
                time.sleep(max(0, begin + 30 - time.time()))
        t = threading.Thread(target=disturb)
        t.start()
        app = rig.app(total + 5, log=True)
        t.join()
        before = rig.reports()
        r = rig.stop_tool()
        rig.settled()
    late = before[-1]["checked"] - before[-3]["checked"]
    rows += waits()
    summary = []
    for name, a, b in phases:
        took = sorted(ms for at, ms in rows if a <= at <= b)
        q = lambda f: took[min(len(took) - 1, math.floor(len(took) * f))]
        summary.append({"phase": name, "requests": len(took), "p50_ms": q(.5), "p99_ms": q(.99), "max_ms": took[-1]})
        print(f"  {name:18} {len(took):6} requests  p50 {q(.5):6.2f} ms  p99 {q(.99):7.2f} ms  max {took[-1]:7.2f} ms")
    good = app["ok"] and app["number of failed transactions"].startswith("0 ")
    print(f"{'PASS' if good else 'FAIL'}  app {app}  checks in the last 10 s after healing: {late}")
    print("  unchecked", r["unchecked"], " problems", [(script_of(p["query"]), p["kind"]) for p in r["problems"]], " slow", r["slow"], " verdict", r["verdict"], r["why"])
    return {"app": app, "phases": summary, "checked_after_healing": late, "report": r}


if __name__ == "__main__":
    RESULTS.mkdir(exist_ok=True)
    what, rest = sys.argv[1], sys.argv[2:]
    if what == "faults":
        got = faults(only=rest[0] if rest else None)
    else:
        got = {"moved": moved, "broken": broken, "driver": driver, "gaps": gaps, "crash": crash, "slowcopies": slowcopies, "quiet": lambda: quiet(float(rest[0]) if rest else 30)}[what]()
    (RESULTS / f"{what}.json").write_text(json.dumps(got, indent=1))
