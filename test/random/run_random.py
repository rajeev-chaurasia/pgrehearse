"""Random faults and random queries against SameAnswer, judged by a script that
shares no code with it.
Usage: run_random.py random COUNT [SEED [PART PARTS]] | picked"""

import collections, hashlib, json, pathlib, re, secrets, statistics, subprocess, sys, time

HERE = pathlib.Path(__file__).resolve().parent
sys.path[:0] = [str(HERE), str(HERE.parent)]
import generate
import run as base
from run import Rig, sh

SECONDS = 45
# Low enough for two setups at once on one laptop.
base.RATE = 300
KNOWN = {"trap_ties": "cut", "trap_first_ten": "cut", "trap_order": "rows"}
# Their answers change by themselves, so only their errors can be judged.
UNJUDGED = ("now()", "random()")
KNOWN_TRAFFIC = dict(base.TRAFFIC)
squeeze = lambda sql: re.sub(r"\$\d+|:[a-z]+\b", "?", " ".join(sql.split()).rstrip(";").replace("::", "@@"))


def fingerprint():
    """One hash over the code under test, to show that it stayed the same."""
    files = [p for p in sorted(HERE.parent.parent.glob("*.go")) if not p.name.endswith("_test.go")] + [HERE.parent.parent / "bin" / "sameanswer"]
    return hashlib.sha256(b"".join(p.read_bytes() for p in files)).hexdigest()[:16]


class RandomRig(Rig):
    def database(self, role, image, volume=None):
        extra = ["-c", "logging_collector=on", "-c", "log_destination=jsonlog", "-c", "log_filename=all", "-c", "log_rotation_size=0"] if role == "live" else []
        sh("docker", "run", "-d", "--name", self.box(role), "--network", self.net, "-e", f"POSTGRES_PASSWORD={self.password}",
           image, "-c", "wal_level=logical", *extra)

    def fresh_copy(self):
        sh("docker", "rm", "-f", "-v", self.box("new"))
        for _ in range(40):
            if self.sql("live", "select count(pg_drop_replication_slot(slot_name)) from pg_replication_slots where slot_name = 'copy_new' and not active; "
                                "select count(*) from pg_replication_slots where slot_name like '%new%'").split()[-1] == "0":
                break
            time.sleep(0.5)
        self.database("new", "postgres:17")
        self.ready("new")
        self.schema("new")
        self.subscribe("new")
        self.settled()
        self.file("new", "indexes.sql")
        self.sql("new", "cluster payments using payments_reference; analyze")

    def caught_up(self, role, seconds=15):
        """Whether a copy has everything the live database had a moment ago."""
        at = self.sql("live", "select pg_current_wal_lsn()")
        for _ in range(seconds):
            if self.sql(role, f"select coalesce(bool_or(latest_end_lsn >= '{at}'), false) from pg_stat_subscription") == "t":
                return True
            time.sleep(1)
        return False

    def reads_sent(self, seconds):
        """Run the app and return every read the live database was asked, with its values."""
        log = "/var/lib/postgresql/data/log/all.json"
        start = sh("docker", "exec", self.box("live"), "stat", "-c", "%s", log).stdout.strip()
        self.sql("live", "alter role app set log_statement = 'all'")
        ran = self.app(seconds)
        self.sql("live", "alter role app reset log_statement")
        text = sh("docker", "exec", self.box("live"), "tail", "-c", f"+{int(start) + 1}", log).stdout
        sent = collections.Counter()
        for line in text.splitlines():
            entry = json.loads(line)
            found = re.match(r"(?s)(?:execute [^:]*|statement): ((?:select|with) .*)", entry.get("message", "")) if entry.get("user") == "app" else None
            if found and "pg_current_wal_lsn" not in found[1] and "pg_catalog" not in found[1] and "pg_class" not in found[1]:
                values = re.findall(r"\$\d+ = ('(?:[^']|'')*'|NULL)", entry.get("detail") or "")
                sent[found[1].strip().rstrip(";"), tuple(values)] += 1
        return ran, sent

    def answers(self, role, reads):
        """What a copy answers to each read, asked directly."""
        script = "".join(f"{sql} \\bind {' '.join(values)} \\g\n\\echo @@@ :SQLSTATE\n" if values else f"{sql};\n\\echo @@@ :SQLSTATE\n"
                         for sql, values in reads)
        out = subprocess.run(["docker", "exec", "-i", "-e", f"PGPASSWORD={self.password}", self.box(role), "psql", "-h", "127.0.0.1", "-U", "app",
                              "-qAt", "postgres"], input=script, capture_output=True, text=True).stdout
        parts = re.split(r"(?m)^@@@ (\w+)\n", out)
        if len(parts) != 2 * len(reads) + 1:
            raise RuntimeError(f"{role} gave {len(parts) // 2} answers to {len(reads)} reads")
        return [(parts[i], parts[i + 1]) for i in range(0, len(parts) - 1, 2)]

    def times(self, role, reads):
        """How long 21 of the reads take on a connection that has run them before."""
        reads = 2 * (reads * 21)[:21]
        script = "\\timing on\n" + "".join(f"{sql} \\bind {' '.join(values)} \\g /dev/null\n" if values else f"{sql} \\g /dev/null\n" for sql, values in reads)
        out = subprocess.run(["docker", "exec", "-i", "-e", f"PGPASSWORD={self.password}", self.box(role), "psql", "-h", "127.0.0.1", "-U", "app",
                              "-qAt", "postgres"], input=script, capture_output=True, text=True).stdout
        return [float(t) for t in re.findall(r"Time: ([\d.]+) ms", out)][21:]

    def judge(self, sent, how):
        """Which queries differ between the copies, and how many reads that touched."""
        usable = [r for r in sent if squeeze(r[0]) != squeeze("select balance from merchants where id = $1")]
        old, new = self.answers("same", usable), self.answers("new", usable)
        differs, order, unclear, slow = collections.Counter(), collections.Counter(), collections.Counter(), {}
        for read, a, b in zip(usable, old, new):
            if a == b or a[1] == b[1] and any(w in read[0] for w in UNJUDGED):
                continue
            kind = how.get(squeeze(read[0]), "full")
            if a[1] != b[1] or sorted(a[0].splitlines()) != sorted(b[0].splitlines()):
                (unclear if kind == "cut" and a[1] == b[1] else differs)[read[0]] += sent[read]
            elif kind == "full":
                differs[read[0]] += sent[read]
            else:
                order[read[0]] += sent[read]
        by_query = collections.defaultdict(list)
        for read in usable:
            by_query[read[0]].append(read)
        for sql, reads in by_query.items():
            # Two measurements must agree, so that a busy moment does not count.
            for _ in range(2):
                a, b = [self.times(role, reads) for role in ("same", "new")]
                if not (a and b and statistics.median(b) > 3 * statistics.median(a) and statistics.median(b) > statistics.median(a) + 2):
                    break
            else:
                slow[sql] = [round(statistics.median(a), 2), round(statistics.median(b), 2), sum(sent[r] for r in reads)]
        return dict(differs), dict(order), dict(unclear), slow

    def times_slower(self, sql, sent):
        """How many times slower the new copy runs one query on its own."""
        reads = [r for r in sent if r[0] == sql]
        a, b = [statistics.median(self.times(role, reads)) for role in ("same", "new")]
        return round(b / a, 1)


def outcome(out):
    """A fault is caught only by a report about a query it touched."""
    if not out["sql"]:
        return "no fault"
    if not out["affected_reads"]:
        return "not visible"
    r, table = out["report"], lambda name: {squeeze(q) for q in out[name]}
    if ({squeeze(p["query"]) for p in r["problems"]} & table("differs") or {squeeze(q["query"]) for q in r["slow"]} & table("slow")
            or any("stopped taking in changes" in why for why in r["why"])):
        return "caught"
    return "warned" if r["verdict"] == "not enough proof" else "MISSED"


def one_round(rig, seed, kind, what, sql, seconds=SECONDS):
    """Plant one fault on a fresh copy, run the app, and judge the checker."""
    out = {"seed": seed, "kind": kind, "fault": what, "sql": sql}
    rig.fresh_copy()
    how, traffic = {squeeze(text.splitlines()[-1]): KNOWN.get(name, "full") for name, (_, text) in KNOWN_TRAFFIC.items()}, dict(KNOWN_TRAFFIC)
    for i in range(10):
        sets, text, defined = generate.query(f"{seed}-{i}")
        traffic[f"new{i}"] = (6, f"{sets}\n{text};")
        how[squeeze(text)] = defined
    base.TRAFFIC = traffic
    updates = sql.strip().startswith("update")
    before = updates and rig.fingerprint("new")
    if sql:
        rig.sql("new", sql)
    planted = updates and rig.fingerprint("new") != before
    rig.start_tool()
    out["app"], sent = rig.reads_sent(seconds)
    r = out["report"] = rig.stop_tool()
    if not out["app"]["ok"]:
        raise RuntimeError("the app stopped early: " + out["app"]["said"])
    out["same_caught_up"], out["new_caught_up"] = rig.caught_up("same"), rig.caught_up("new")
    differs, order, unclear, slow = out["differs"], out["order"], out["unclear"], out["slow"] = rig.judge(sent, how)
    if planted and not differs and not slow:
        # The live database's own updates overwrite some faults. Plant it once
        # more to see which reads it touched while it was there.
        rig.sql("new", sql)
        differs, order, unclear, _ = out["differs"], out["order"], out["unclear"], _ = rig.judge(sent, how)
        out["overwritten"] = bool(differs)
    said = [(p["query"], p["kind"]) for p in r["problems"]] + [(q["query"], "slow") for q in r["slow"]]
    known = lambda table: {squeeze(q) for q in table}
    out["slower"] = {q: rig.times_slower(q.strip().rstrip(";"), sent) for q, k in said if k == "slow"}
    right = [q for q, k in said if squeeze(q) in known(differs) | known(slow) | known(order) or out["slower"].get(q, 0) >= 1.5]
    out["false_alarms"] = [x for x in said if x[0] not in right and squeeze(x[0]) not in known(unclear)]
    out["affected_reads"] = sum(differs.values()) + sum(n for *_, n in slow.values())
    out["outcome"] = outcome(out)
    return out


def line(out):
    r = out.get("report")
    text = f"{out['outcome']:<12} {out['kind']}: {out['fault']}"
    if r:
        text += (f" | {out['affected_reads']} reads affected in {len(out['differs'])} different and {len(out['slow'])} slower queries"
                 f" | said {r['verdict']}, checked {base.share(r):.0f}%, reported {len(r['problems'])} + {len(r['slow'])} slow")
    if out.get("false_alarms"):
        text += f" | FALSE ALARM {out['false_alarms']}"
    return text + (f" | {out['error']}" if out.get("error") else "")


def rounds(name, faults, seconds=SECONDS):
    code = fingerprint()
    print("code", code, flush=True)
    (HERE / "results").mkdir(exist_ok=True)
    done = []
    with RandomRig(name) as rig, (HERE / "results" / f"{name}.jsonl").open("w") as save:
        rig.upgraded()
        for seed, kind, what, sql in faults:
            try:
                out = one_round(rig, seed, kind, what, sql, seconds)
            except (Exception, SystemExit) as e:
                out = {"seed": seed, "kind": kind, "fault": what, "sql": sql, "outcome": "round failed", "error": f"{type(e).__name__}: {str(e)[-300:]}"}
            done.append(out)
            save.write(json.dumps(out) + "\n")
            save.flush()
            print(line(out), flush=True)
    if fingerprint() != code:
        raise SystemExit("the code changed during the run, so the results do not count")


if __name__ == "__main__":
    if sys.argv[1] == "random":
        seed = sys.argv[3] if len(sys.argv) > 3 else secrets.token_hex(4)
        part, parts = map(int, sys.argv[4:6]) if len(sys.argv) > 5 else (0, 1)
        print("seed", seed, flush=True)
        # One round in ten has no fault.
        rounds(f"random_{seed}_{part}", [(f"{seed}-{n}", "none", "no fault", "") if n % 10 == 9 else (f"{seed}-{n}", *generate.fault(f"{seed}-{n}"))
                                         for n in range(part, int(sys.argv[2]), parts)])
    else:
        text = (HERE / "picked.sql").read_text()
        rounds("picked", [(f"picked-{n}", "picked", what, sql) for n, (what, sql) in enumerate(re.findall(r"(?ms)^=== (.*?)$(.*?)(?=^===|\Z)", text), 1)], seconds=180)
