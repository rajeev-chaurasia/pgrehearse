"""Records the runs shown on the demo page: the tool's own reports, then what
each copy answers when asked by hand. Needs Docker and a finished build.sh.
Usage: record.py [run ...]"""

import csv, io, json, pathlib, re, sys, threading, time

HERE = pathlib.Path(__file__).resolve().parent
sys.dont_write_bytecode = True
sys.path.insert(0, str(HERE.parent / "test"))
from run import FAULTS, TRAFFIC, Rig, script_of, sh

SECONDS = 60
NO_INDEX = "set enable_indexscan = off; set enable_indexonlyscan = off; set enable_bitmapscan = off"


def rows(rig, role, query, before=""):
    done = sh("docker", "exec", rig.box(role), "psql", "-U", "postgres", "-q", "--csv", *(["-c", before] if before else []), "-c", query)
    head, *body = list(csv.reader(io.StringIO(done.stdout)))
    return {"fields": head, "rows": body}


def both(rig, query):
    return {"query": query, "unchanged": rows(rig, "same", query), "changed": rows(rig, "new", query)}


def plans(rig, query):
    ask = "explain (analyze, costs off, timing off) " + query
    return {role: [r[0] for r in rows(rig, box, ask)["rows"]] for role, box in (("unchanged", "same"), ("changed", "new"))}


def filled(query, args):
    return re.sub(r"\$(\d+)", lambda m: "'" + args[int(m[1]) - 1].replace("'", "''") + "'", query).rstrip("; ")


def played(rig, midway=lambda: None):
    """Run the app through the tool and keep every report it prints."""
    rig.start_tool()
    timer = threading.Timer(20, midway)
    timer.start()
    app = rig.app(SECONDS)
    timer.join()
    rig.stop_tool()
    steps = rig.reports()
    for r in steps:
        for found in r["problems"] + r["slow"] + r["unsure"]:
            found["name"] = script_of(found["query"])
    print(rig.name, steps[-1]["verdict"], steps[-1]["why"], [(p["name"], p["kind"]) for p in steps[-1]["problems"]], app, flush=True)
    return {"every_seconds": 5, "app": app, "steps": steps}


def lost():
    with Rig("demo_lost") as rig:
        rig.moved()
        out = played(rig)
        found = next(p for p in out["steps"][-1]["problems"] if p["name"] == "reference")
        query, wanted = filled(found["query"], found["example_args"]), found["example_args"][0]
        out["evidence"] = both(rig, query) | {
            "plans": plans(rig, query),
            "without_index": rows(rig, "new", query, NO_INDEX),
            "names": both(rig, "select id, name from merchants order by name limit 6"),
            # Sorted without the index, since the index is what is broken.
            "neighbours": {role: [r[0] for r in rows(rig, box, f"""select reference from (
                (select reference from payments where reference < '{wanted}' order by reference desc limit 2) union all
                (select reference from payments where reference >= '{wanted}' order by reference limit 3)) near order by reference""", NO_INDEX)["rows"]]
                for role, box in (("unchanged", "same"), ("changed", "new"))},
        }
        return out


def amount():
    with Rig("demo_amount") as rig:
        rig.upgraded()
        rig.sql("new", FAULTS["changed amount"][0])
        out = played(rig)
        found = next(p for p in out["steps"][-1]["problems"] if p["name"] == "total")
        out["evidence"] = both(rig, filled(found["query"], found["example_args"])) | {
            "row": both(rig, "select id, reference, merchant_id, amount, status from payments where id = 4242"),
            "payments": rows(rig, "new", "select count(*) from payments")["rows"][0][0]}
        return out


def slow():
    with Rig("demo_slow") as rig:
        rig.upgraded()
        rig.sql("new", FAULTS["dropped index"][0])
        out = played(rig)
        query = "select id, amount, status from payments where customer_id = 777 order by id"
        out["evidence"] = both(rig, query) | {"plans": plans(rig, query)}
        return out


def noise():
    with Rig("demo_noise") as rig:
        rig.upgraded()
        out = played(rig)
        rig.settled()
        out["evidence"] = {}
        for name in ("trap_time", "trap_random", "trap_order", "trap_first_ten", "trap_ties"):
            text = TRAFFIC[name][1].split("\n")[-1].rstrip(";")
            # A customer with few payments, so the whole answer fits on the page.
            few = rows(rig, "same", "select customer_id from payments group by 1 having count(*) = 4 order by 1")["rows"]
            for n in [int(r[0]) for r in few] if name == "trap_order" else range(1, 200):
                seen = both(rig, re.sub(r":(?=[a-z]+\b)", "", text).replace("= id", f"= {n}").replace("= m ", f"= {n} ").replace("= c", f"= {n}"))
                a, b = seen["unchanged"]["rows"], seen["changed"]["rows"]
                if (sorted(a) != sorted(b) if name == "trap_first_ten" else a != b):
                    break
            out["evidence"][name] = seen
        return out


def stopped():
    with Rig("demo_stopped") as rig:
        rig.upgraded()
        out = played(rig, lambda: rig.sql("live", "create table disputes (id int primary key); insert into disputes values (1)"))
        out["evidence"] = {"log": {role: [l for l in sh("docker", "logs", rig.box(box)).stderr.splitlines() if "disputes" in l][:1]
                                   for role, box in (("unchanged", "same"), ("changed", "new"))}}
        return out


if __name__ == "__main__":
    runs = {"lost": lost, "amount": amount, "slow": slow, "noise": noise, "stopped": stopped}
    (HERE / "runs").mkdir(exist_ok=True)

    def record(name):
        (HERE / "runs" / f"{name}.json").write_text(json.dumps(runs[name](), indent=1) + "\n")
    # Few at a time, so the runs do not slow each other down.
    names = sys.argv[1:] or list(runs)
    for i in range(0, len(names), 2):
        batch = [threading.Thread(target=record, args=(n,)) for n in names[i:i + 2]]
        [t.start() for t in batch]
        [t.join() for t in batch]
