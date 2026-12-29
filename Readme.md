<div align="center">

# Fusion

**Review database changes in Git. Apply the plan you approved.**

[![CI](https://github.com/sundaram2021/fusion/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/sundaram2021/fusion/actions/workflows/ci.yml)
[![Go](https://img.shields.io/badge/Go-1.22.6%2B-00ADD8?logo=go&logoColor=white)](go.mod)
[![MIT](https://img.shields.io/badge/license-MIT-2f8273)](LICENSE)

[Download](https://github.com/sundaram2021/fusion/releases) · [Quick start](#quick-start) · [Databases](#databases) · [Benchmarks](#benchmarks) · [Operations](docs/operations.md)

</div>

Fusion is a Go CLI for PostgreSQL, MySQL, MongoDB and SQLite. Describe the desired schema in YAML, review the difference against a live database and apply it. Fusion checks the result and records a revision for recovery.

![Fusion renames an indexed SQLite column, verifies the original order, reverses the rename and blocks a rollback that would lose data](docs/fusion.gif)

## Quick start

> The PostgreSQL failover recovery and SQLite lock fixes are on `main`. Build from source below to use them. The v0.1.0 binaries predate these changes.

Download a [native build](https://github.com/sundaram2021/fusion/releases), verify the ZIP against its SHA-256 file and extract it. Run `./fusion demo` or `.\fusion.exe demo`. The demo uses a disposable SQLite file and ignores `FUSION_DB`.

<details>
<summary>Build from source with Go 1.22.6+ and a C compiler</summary>

```sh
git clone https://github.com/sundaram2021/fusion.git
cd fusion
CGO_ENABLED=1 go build -o fusion .
./fusion demo
```

</details>

### Review your first change

In a fresh directory containing the CLI and examples, create a local shop database and preview an update.

```sh
export FUSION_DB="$PWD/shop.db"
./fusion apply -f examples/shop.yaml --yes
./fusion plan -f examples/shop-v2.yaml --check --json
```

The [new manifest](examples/shop-v2.yaml) adds a nullable `reference` column and an index. Review the changes and substitute the returned `plan_id` below.

```sh
./fusion apply -f examples/shop-v2.yaml --yes --expect-plan '<reviewed-plan-id>'
./fusion drift -f examples/shop-v2.yaml
./fusion history
./fusion rollback --yes --expect-revision 2
```

The approved apply stops if the target address, manifest bytes or inspected schema change. Rollback refuses to remove a populated column. Use `drift` in CI to distinguish a match (0), differences (2) and errors (1).

## Databases

| Engine | What you can do | Recovery |
| --- | --- | --- |
| [PostgreSQL](PostgreSQL.md) | Add foreign keys and integer checks, rename columns and build an index concurrently | Transactional DDL or a resumable online build |
| [MySQL](MySQL.md) | Add indexed foreign keys and request online column or index additions | Resume or reverse committed table changes |
| [MongoDB](MongoDB.md) | Manage validators and indexes, copy fields in bounded batches | Per-step schema checkpoints and resumable field copies |
| [SQLite](SQLite.md) | Rename indexed columns, retire a column with an archive and back up live files | Transactional DDL and verified restore to a new file |

Use `validate --live -f FILE` to check adapter support offline. Use `plan --check` to catch conflicts with the real database. Each engine supports a defined subset of schema changes. [Review the operating limits and recovery steps](docs/operations.md) before deployment.

## Benchmarks

**PostgreSQL 17.5 · 1,000,000 rows · five runs per tool**

Median elapsed milliseconds per fresh CLI invocation, including startup.

| CLI | Create table | Add column + index | Repeat unchanged |
| --- | ---: | ---: | ---: |
| **Fusion** | **37.65** | **398.66** | **22.35** |
| Atlas Community 1.0.0 | 88.00 | 460.93 | 60.49 |
| Flyway OSS 11.8.2 | 1,808.97 | 2,214.86 | 1,743.48 |
| Liquibase Open Source 4.33.0 | 3,424.60 | 3,707.98 | 3,134.73 |

All 20 deployments passed data and index checks. Fusion compared live schema to YAML. The other CLIs ran versioned SQL or changesets. Process startup and the work performed on an unchanged database vary by tool. [Methodology and raw runs](bench/README.md)

### What happens to writes during an index build?

On five million PostgreSQL rows with 64 concurrent writers, `--online` kept writes moving while the index built. It took longer to finish. Medians across three runs follow.

| Mode | Build time | p99 write latency | Longest gap between write completions |
| --- | ---: | ---: | ---: |
| Transactional | 2.51 s | 2,446 ms | 2,419 ms |
| Online | 8.73 s | 21.48 ms | 69.83 ms |

All **281,297 acknowledged writes** were accounted for. Each 64-process migration race committed exactly once. MySQL rolled back a million-row schema change, and MongoDB copied and verified 250,000 fields across three passes.

[Reproduce the benchmarks](bench/README.md#reproduce) · [CLI timings](bench/results/comparison.csv) · [Concurrency and recovery](bench/results/stress.json) · [MySQL and MongoDB](bench/results/adapters.json)

### When the primary fails

All **12 failover drills** rejected the old approval, completed the interrupted work with a fresh plan and passed data, drift and rollback checks. The table shows three runs per engine, with three additional PostgreSQL runs under write load. Both columns report median times from the stop request.

| Engine | Work interrupted | Writable primary | Work resumed and completed |
| --- | --- | ---: | ---: |
| [PostgreSQL](bench/results/failover-postgres.json) | 2 nodes · 1M rows · concurrent index | 0.214 s | 0.693 s |
| [PostgreSQL](bench/results/failover-postgres-loaded.json) | Same test with 64 writers | 0.218 s | 1.346 s |
| [MySQL](bench/results/failover-mysql.json) | 2 nodes · 1M rows · second ALTER | 0.136 s | 1.618 s |
| [MongoDB](bench/results/failover-mongo.json) | 3 nodes · 250k documents · field copy | 2.629 s | 22.080 s |

The replicas ran as separate processes on one Linux host. PostgreSQL used synchronous replication. MySQL caught up before failure. MongoDB elected its own replacement. The harness promoted the SQL replicas and approved fresh plans immediately. These timings exclude human review and are specific to this setup.

PostgreSQL retained **all 259,225 acknowledged updates** across the three runs with 64 writers. Another 19 updates committed even though the clients lost their connections before receiving a reply. The clients checked their counters on the promoted database before continuing.

[SQLite](bench/results/recovery-sqlite.json) passed ten forced exits on five million rows. One of 64 competing migrations committed and the other 63 rejected a stale approval.

[Failover method and limits](bench/README.md#failover-drills) · [Recovery steps](docs/operations.md#recovery) · [Endurance workload](bench/README.md#endurance)

<!-- endurance:start -->
### Four hours of continuous writes

**340,127,696 verified writes · 960 migration and rollback cycles · zero mismatched records**

[Run 52498926668](https://github.com/sundaram2021/fusion/actions/runs/52498926668) exercised each engine on a separate Linux runner with one million rows or documents. Each worker incremented a value, then read it back. Fusion repeatedly planned, added, verified and rolled back an index while those workers ran.

| Engine | Workers | Verified writes | p99 write + read¹ | Cycles | Median apply |
| --- | ---: | ---: | ---: | ---: | ---: |
| [PostgreSQL](bench/results/soak-postgres.json) | 64 | 72,765,020 | 37.75 ms | 240 | 1,424.2 ms |
| [MySQL](bench/results/soak-mysql.json) | 32 | 67,179,876 | 17.29 ms | 240 | 1,311.4 ms |
| [MongoDB](bench/results/soak-mongo.json) | 24 | 34,522,905 | 22.07 ms | 240 | 1,309.0 ms |
| [SQLite](bench/results/soak-sqlite.json) | 8 | 165,659,895 | 25.55 ms | 240 | 248.3 ms |

SQLite clients retried the writer lock 2,716,446 times before starting transactions. Latency includes that wait. Each [synthetic workload](bench/README.md#endurance) used a single database instance.

¹ Each p99 estimate uses the upper edge of the latency bucket containing the 99th percentile.
<!-- endurance:end -->

## Contributing

[Open an issue](https://github.com/sundaram2021/fusion/issues) with a redacted manifest, database version and expected behavior. For code changes, include a regression test and follow the [development checks](docs/operations.md#development-and-release).

[MIT license](LICENSE)
