# SameAnswer

SameAnswer tests a Postgres upgrade on live traffic before the switch. It sits between an app and its database, repeats every read on an upgraded copy, and finds queries that would return a different answer, fail, or run much slower.

An upgrade can go wrong without any error. After a move to a server that sorts text differently, for example, an index can stop finding rows that are still in the table. The app just gets fewer rows back.

## How it works

```mermaid
flowchart TB
  app[App] <-->|every request and answer| tool[SameAnswer]
  tool <-->|every request and answer| live[(Live database)]
  live -->|replication| same[(Unchanged copy)]
  live -->|replication| new[(Upgraded copy)]
  tool -.->|repeats reads| same
  tool -.->|repeats reads| new
  same -.-> check{Same answer?}
  new -.-> check
  check --> report[Report and verdict]
  classDef blue fill:#dbe4ff,stroke:#3b4cb8,color:#141b2d
  classDef green fill:#d9f2e3,stroke:#2f7d57,color:#10261b
  classDef amber fill:#fdf0cf,stroke:#a8740f,color:#3a2a05
  class app,tool,check blue
  class live,same green
  class new,report amber
```

The app always gets the live database's answer. The copies are read in the background, so a slow or broken copy costs a check and never delays the app.

| Verdict | Meaning |
|---|---|
| **Do not switch** | A query gave a wrong answer or an error, became much slower, or the upgraded copy stopped taking in changes |
| **Not enough proof** | Too little could be checked, a copy stopped, or a difference could not be settled |
| **No problems in what was checked** | Nothing was found, with the share of reads that were checked |

It never says "safe".

## Telling a real problem from noise

Two correct databases often answer the same query differently. Data moves on between two reads, tied rows swap places, and `now()` changes every time.

- **Two copies, not one.** The unchanged copy runs the same version as the live database, so what differs between the copies comes from the upgrade.
- **Compared at the same moment.** Answers count only when both copies hold exactly the same changes, using Postgres's own replication position.
- **Confirmed three times.** The query then runs 20 more times on one frozen view of the data. If it disagrees with itself, it is not a problem.
- **Only promised order counts.** Without `ORDER BY`, order is ignored. If a query sorts by a column it does not return, SameAnswer asks for that column too.
- **Copies can be wrong together.** If both agree with each other but not with the app's answer, the live database is asked again, one read at a time.

Speed is compared between the two copies, which do the same work. A query is reported when its median is over 3 times and over 2 ms slower.

## Results

Measured on one laptop, with a payments app at 300 to 500 requests a second and an upgrade from Postgres 16 to 17.

| | Result |
|---|---|
| Random faults that reached the app's reads | **45 of 45** caught |
| False alarms in 30 minutes with nothing wrong | **0** in 943,397 reads |
| Reads that could be checked in those 30 minutes | **93.2%** |
| App requests that failed while copies were stopped, frozen or slow | **0** of 67,728 |
| Median request time without and with SameAnswer | **0.42 ms** and **0.48 ms** |

**Random faults.** Each of 60 rounds starts from a fresh upgraded copy and adds ten random queries to the app. 54 rounds plant one random fault each, 17 kinds in all, such as lost rows, changed amounts, missing indexes, other sorting rules or removed permissions. A separate script, which shares no code with the checker, replays the app's reads on both copies and decides what was really affected. Nine faults touched nothing the app read, so they are not counted. Six rounds had no fault. In two of those, SameAnswer reported one slow query, and the script measured them as 2.4 and 6.3 times slower, because the upgraded copy stores its rows in another order.

**Chosen faults.** All ten known faults were caught, including a real move to a server that sorts text differently. Six subtler ones were written by hand, such as an invisible character in one name and an index that skips one row in fifty. Five were caught, and the sixth touched nothing the app read.

**If SameAnswer itself stops,** open connections break. With one instance, 50 of 15,568 requests failed and the app waited 1.1 seconds for the restart. With two side by side, 10 of 17,121 failed and the longest wait was 0.06 seconds.

The faults and the script that scores them were written for this project, not by an outside tester.

## Try it

Needs Docker, Go 1.25 and Python 3. Each command starts its own databases, runs a payments app through SameAnswer, and removes everything afterwards. The first run downloads the Postgres images.

```bash
./build.sh
python3 test/run.py faults
```

| Command | What it does |
|---|---|
| `test/run.py faults` | Plants nine known faults, one at a time |
| `test/run.py moved` | Moves the database files to a server that sorts text differently |
| `test/run.py quiet 30` | Runs 30 minutes with nothing wrong |
| `test/run.py broken` | Stops, freezes and slows the copies while the app works |
| `test/run.py gaps` | Runs the unclear cases, such as both copies being wrong |
| `test/run.py slowcopies` | Plants faults while the copies are short of CPU |
| `test/run.py driver` | Runs a standard Go driver through the tool |
| `test/run.py crash` | Kills SameAnswer while an app is using it |
| `test/random/run_random.py random 60` | Plants random faults and sends random queries |
| `test/random/run_random.py picked` | Plants the hand-picked faults |

Unit tests run with `go test ./...`.

## Use it with a database

1. On the live database, set `wal_level = logical` and create a publication for all tables.
2. Make two copies with the same tables, users and indexes: one on the current version, one on the new version. Create one subscription to the live database on each.
3. On both copies, let the app's user see the replication position:

   ```sql
   grant execute on function pg_replication_origin_progress(text, boolean) to app;
   ```

4. Start SameAnswer and point the app at port 6432.

   ```bash
   PGPASSWORD=... bin/sameanswer -live live:5432 -unchanged same:5432 -changed new:5432 -user app -db shop
   ```

A report is printed every five seconds as one line of JSON, with each problem's query, values and differing rows. Reads on the copies are always sent as read-only.

While a copy is stopped, the live database keeps old change logs for it on disk. If a copy will not come back, drop its replication slot on the live database.

## Scope

- Only reads are repeated. Writes reach the live database alone, because repeating them would give each copy different ids and times.
- Reads that follow a write in the same transaction, and sessions with their own settings or temporary tables, are counted as unchecked.
- A wrong row is found when the app reads it.
- Times are compared on open connections, without the cost of a new connection's first query.
- Connections are not encrypted, so it belongs inside a private network.

## Layout

| File | What is in it |
|---|---|
| `proxy.go`, `statements.go` | Passing traffic through and picking out the reads |
| `wire.go`, `scram.go` | Talking to the copies and signing in |
| `checker.go`, `judge.go`, `sql.go` | Repeating reads and deciding what a difference means |
| `monitor.go` | How far each copy has got |
| `test/` | The payments app, the faults and the judge that scores random ones |

## Credits

Inspired by [Stripe's Database Mirroring](https://stripe.dev/blog/database-mirroring-how-stripe-tests-database-changes-with-production-traffic), built for Postgres and with the answers compared too. [Diffy](https://github.com/opendiffy/diffy) uses a second unchanged copy in a similar way to filter noise when testing web services.
