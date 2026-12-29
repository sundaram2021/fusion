# Fusion benchmarks

Except for the separate endurance runners, the measurements used a single Linux x86-64 host with nine visible CPUs (Intel Xeon Platinum 8573C), about 9.7 GiB of visible RAM, local storage and loopback networking. The database and CLI shared the machine. Fusion was built with Go 1.27.5, CGO enabled and `GOMAXPROCS=6`. The runs used disposable databases. Shared-host scheduling, caches and JVM startup affect the results.

[Raw comparison](results/comparison.csv) · [Write latency and recovery](results/stress.json) · [MySQL and MongoDB](results/adapters.json)

## Four migration CLIs

Each cell is the median wall time in milliseconds across five runs on PostgreSQL 17.5. The tools ran sequentially in a seeded, shuffled order. A run consists of three fresh CLI processes against a fresh database. The script starts the timer immediately before launching each CLI and stops it on exit. It includes connection setup, schema inspection or migration history work, DDL and process startup.

| Tool | Create table | Add column and index | Repeat unchanged |
| --- | ---: | ---: | ---: |
| Fusion | 37.65 | 398.66 | 22.35 |
| Atlas Community 1.0.0 | 88.00 | 460.93 | 60.49 |
| Flyway OSS 11.8.2 | 1,808.97 | 2,214.86 | 1,743.48 |
| Liquibase Open Source 4.33.0 | 3,424.60 | 3,707.98 | 3,134.73 |

1. Create an empty orders table with a bigint primary key and an integer amount.
2. Insert 1,000,000 rows and run `ANALYZE` outside the timer. Add a nullable text column and a B-tree index on the existing amount column using ordinary transactional DDL.
3. Repeat the same deployment. Verify the row count, ID sum, amounts, empty new column and index validity and column.

All 20 sequences completed. Fusion's timed expansion ranged from 386.44 to 434.75 ms. Atlas ranged from 422.87 to 508.44 ms. The ranges overlap. A different host, workload or deployment model can change the ordering.

Fusion compares the live schema with YAML on every apply. Atlas and Flyway run versioned SQL migrations. Liquibase uses formatted SQL changesets. An unchanged run checks different things across the tools. Preparing files, computing the Atlas directory hash, seeding, validating and dropping databases are outside the comparison. No separate review, lint or dry-run command is timed. The JVM tools start a new JVM each time. These figures describe the full CLI workflow, with no inference about raw database speed.

## Five million rows under write load

[stress.py](stress.py) uses 64 concurrent PostgreSQL sessions making single-row autocommit updates to disjoint keys, including the column being indexed. The sessions warm up for half a second. In each of three fresh databases the script runs a 64-process deployment race, rolls it back, then builds and rolls back the same index in transactional and online mode, in that order. Caches and row versions can carry over. Each build uses a reviewed plan. Verification and rollback are outside the timer.

| Median of three runs | Transactional | Online |
| --- | ---: | ---: |
| CLI time to build and verify | 2.51 s | 8.73 s |
| Writes completed during apply | 784 | 86,201 |
| p50 write latency | 6.23 ms | 5.20 ms |
| p95 write latency | 2,441.13 ms | 13.54 ms |
| p99 write latency | 2,445.99 ms | 21.48 ms |
| Longest gap between write completions | 2,418.86 ms | 69.83 ms |

Latency includes requests overlapping either boundary of the command, so writes blocked until after the CLI exits are counted. The gap measures the largest interval with no observed completion inside the apply window, including the endpoints. It is an application-side observation. The maximum individual online write in these runs took 875.51 ms. Online builds took longer while allowing substantially more writes to finish.

The script checked the final sum against 281,297 acknowledged increments including warmup and outstanding requests. Each run verified the index, schema and rollback. One of 64 contenders committed in each PostgreSQL race. The other 63 saw the migration lock. In the SQLite race, one committed and 63 saw a stale plan.

## Recovery and other engines

- **SQLite** ran five forced CLI terminations on a five-million-row file. A held reader prevented commit while the test waited for the rollback journal to contain data. It checked the original schema, history and `integrity_check` after each kill. After the race it checked row counts and sums and reversed the winning migration.
- **MySQL 8.4.5** added a nullable text column and a second index to one million InnoDB rows using `ALGORITHM=INPLACE, LOCK=NONE` in 5.39 s. The test verified the index and column, rolled back, checked drift and compared the row count, ID sum and cost sum.
- **MongoDB 7.0.16** copied 250,000 fields in 250 batches of 1,000. Three separately reviewed passes copied 100,000, 100,000 and 50,000 fields in 2.86, 3.15 and 1.94 s. The test compared every destination to its source, checked zero remaining and promoted the field to required.

The MySQL and MongoDB times are single workload observations for the final adapter build. They exclude seeding and separate plan commands. SQLite process termination does not simulate power loss. These tests do not establish multi-node failover, sustained capacity or a zero-downtime guarantee.

## Reproduce

Use Linux, Go with CGO and a C compiler, Python 3.12, PostgreSQL 17, MySQL 8.4 and MongoDB 7. Install the four CLI versions above on PATH, including the JDBC drivers distributed with Flyway and Liquibase. Run from the repo root. Use isolated, disposable local servers with sufficient disk space and permissions to create and drop scratch databases. The PostgreSQL stress run needs at least 66 connections and headroom for other clients.

The examples assume loopback test accounts. PostgreSQL uses `PGUSER`, `PGPORT` and local trust for all four CLIs. The adapter script uses a passwordless local MySQL test account and a standalone MongoDB test server. Never point these scripts at a production instance. Keep loopback services isolated from other users.

```sh
go build -o fusion .
python3 -m venv .venv
. .venv/bin/activate
python -m pip install psycopg2-binary==2.9.13 PyMySQL==1.2.4 pymongo==4.20.3
export GOMAXPROCS=6 PGUSER=postgres PGPORT=5432
export MYSQL_USER=root MYSQL_PORT=3306 MONGO_PORT=27017
mkdir -p local-results
python bench/compare.py --runs 5 --rows 1000000 --output local-results/comparison.csv
python bench/stress.py --rows 5000000 --writers 64 --racers 64 --crashes 5 --runs 3 --output local-results/stress.json
python bench/adapters.py --rows 1000000 --documents 250000 --output local-results/adapters.json
```

Output paths must be new. Each script drops only its own uniquely named scratch databases on normal exit or a handled failure. For a quick check reduce the row count, workers and runs. Review the machine-readable results before comparing builds.

## Failover drills

Each drill starts a fresh cluster on loopback with separate processes, data directories and ports. Only the test primary is stopped. Time starts at the stop request. Promotion ends at confirmation from the replacement. Recovery includes promotion, rejection of the old approval, re-planning and successful execution through the resumed CLI exit. The test drives the new approval immediately. Operator response time, DNS propagation, subsequent data checks and rollback are outside that interval.

| Topology | Interruption and verification |
| --- | --- |
| [PostgreSQL 17.5](results/failover-postgres.json) | Two nodes with synchronous physical streaming and `remote_apply`. Hold an uncommitted update until the standby sees an invalid staging index. Stop the primary immediately, promote the standby and rebuild under fresh approval. Check the valid index, journal, row count and amount sum. |
| [MySQL 8.4.5](results/failover-mysql.json) | Two nodes with asynchronous GTID replication. Wait for the replica to execute all source GTIDs, including a committed column addition, then kill the source while the next ALTER waits for a metadata lock. Promote manually and add only the missing index. Check history, row count and amount sum. No replication lag at injection. |
| [MongoDB 7.0.16](results/failover-mongo.json) | Three voting members, majority writes, 2.5 s election timeout. Kill the primary after observing the first 500-document batch. Wait for election and respect any outstanding lease. Resume the copy, compare every source and destination to the document ID, then deploy and roll back a validator. |

[PostgreSQL with 64 writers](results/failover-postgres-loaded.json) repeats the index interruption with one independently tracked counter per connection. Each worker increments its own row and checks every returned value, both before the crash and after promotion. A lost connection can leave one write per worker with an unknown result. Each worker checks its counter before continuing. The final scan compares every changed counter with the expected value, checks all other balances and verifies the row count and sum. No migration or counter increment is retried automatically.

All three drills verify drift after apply and after rollback. The [SQLite drill](results/recovery-sqlite.json) stops the CLI ten times during a rollback-journal transaction on five million rows. It checks drift, history and file integrity after each crash. Then 64 processes compete for one approved migration. The drills do not cover host loss, network partitions, divergent histories, stale replicas or regional outages. The database operator owns failover and fencing. See [recovery steps](../docs/operations.md#recovery).

With the build and Python dependencies above, use an unprivileged Linux account in an isolated environment. Put PostgreSQL's `initdb`, `postgres` and `pg_ctl`, the MySQL distribution's `bin/mysqld` and `mongod` on PATH. These ephemeral servers allow local access without passwords. Give the temporary directory enough disk space and run drills sequentially.

```sh
python bench/failover.py postgres --rows 1000000 --runs 3 --output local-results/failover-postgres.json
python bench/failover.py postgres-loaded --rows 1000000 --runs 3 --output local-results/failover-postgres-loaded.json
python bench/failover.py mysql --rows 1000000 --runs 3 --output local-results/failover-mysql.json
python bench/failover.py mongo --rows 250000 --runs 3 --output local-results/failover-mongo.json
python bench/failover.py sqlite --rows 5000000 --output local-results/recovery-sqlite.json
```

## Endurance

Run [Endurance](../.github/workflows/endurance.yml) from GitHub Actions to collect four independent artifacts. Manual runs leave the repository unchanged. The workflow builds Fusion on each Ubuntu runner. The PostgreSQL, MySQL and MongoDB jobs each start one loopback-only Docker server. SQLite uses a temporary WAL database. Each engine starts with one million records. Seeding and the final scan are outside the timed interval.

The first [hosted run](https://github.com/sundaram2021/fusion/actions/runs/52498091617/job/162412729364) hit a SQLite writer timeout on apply. Fusion now waits for the writer reservation in short intervals before starting migration work. SQLite traffic clients use explicit `BEGIN IMMEDIATE` and wait up to 30 seconds on a busy reservation. The raw `client_busy_retries` count covers those client lock attempts. Timing includes waiting. Neither the harness nor Fusion retries a mutation once it has started.

Workers own disjoint keys and continuously increment a counter and read it back, with no client think time. Each pair is checked immediately. Once per minute, a separate CLI sequence plans the addition of an index on that counter, applies the approved change, checks drift and history, rolls back the expected revision and checks drift again. PostgreSQL and MySQL use online apply. Lock waits and rollback delays count towards application latency. Timings include CLI startup.

At shutdown the harness reconstructs every expected value from per-worker completion counts, scans the entire table or collection and runs SQLite's integrity check. A mismatch, failed command or worker exception fails the job. The raw files include per-cycle apply times, worker counts and pair latency histograms with 5% geometric buckets in microseconds. SQLite's version field identifies the Python traffic driver library. This is a synthetic workload with a single client process, local storage and a hot index. It does not model production traffic distribution or measure peak server capacity.

For a local run use Python 3.11+ and the disposable loopback servers from the workflow. Run from the repository root with new output paths.

```sh
PGPORT=35432 python bench/soak.py postgres --workers 64 --output local-results/soak-postgres.json
MYSQL_PORT=33306 python bench/soak.py mysql --workers 32 --output local-results/soak-mysql.json
MONGO_PORT=37017 python bench/soak.py mongo --workers 24 --output local-results/soak-mongo.json
python bench/soak.py sqlite --workers 8 --output local-results/soak-sqlite.json
```

The default duration is 14,400 seconds per engine. For a smoke test add `--seconds 90 --interval 15 --rows 100000`. Only complete runs with at least 200 verified cycles per engine qualify for the generated README table.
