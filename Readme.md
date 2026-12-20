# Fusion

[![CI](https://github.com/sundaram2021/fusion/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/sundaram2021/fusion/actions/workflows/ci.yml)
[![Go](https://img.shields.io/badge/Go-1.22.6%2B-00ADD8?logo=go&logoColor=white)](go.mod)

Review database schema changes as YAML in Git. Fusion compares a manifest with a live database, explains what would change, verifies the result and keeps a history for recovery. It runs as a single Go CLI.

[Quick start](#quick-start) · [Review a migration](#review-a-migration) · [Database guides](#database-guides) · [Operations](#operations) · [Contributing](#contributing)

## Quick start

Build from source with Go 1.22.6 or newer and a C compiler for SQLite. Run the demo without a database server or credentials.

```sh
git clone https://github.com/sundaram2021/fusion.git
cd fusion
CGO_ENABLED=1 go build -o fusion .
./fusion demo
```

The demo creates a temporary database, inserts order `SHIP-42`, renames its indexed reference column, verifies the value, reverses the rename and tests that rollback protects the populated column. It ignores `FUSION_DB` and removes its temporary files.

## Review a migration

Use a new path for this example. The first [shop manifest](examples/shop.yaml) declares an orders table with a primary key and an integer amount.

```sh
export FUSION_DB="$PWD/shop.db"
./fusion validate -f examples/shop.yaml
./fusion plan -f examples/shop.yaml --check
./fusion apply -f examples/shop.yaml --yes
./fusion diff --from examples/shop.yaml -f examples/shop-v2.yaml
./fusion plan -f examples/shop-v2.yaml --check --json
```

The [second manifest](examples/shop-v2.yaml) proposes two changes. The JSON report includes these entries under `changes`.

```json
[
  {"action": "add column", "object": "orders.reference"},
  {"action": "create index", "object": "orders.orders_reference"}
]
```

Review the target, changes and manifest. Copy the report's `plan_id` into the command below or supply it from a protected CI approval step.

```sh
APPROVED_PLAN='paste-the-reviewed-plan-id'
./fusion apply -f examples/shop-v2.yaml --yes --expect-plan "$APPROVED_PLAN"
./fusion drift -f examples/shop-v2.yaml
./fusion history --json
./fusion rollback --yes --expect-revision 2
./fusion drift -f examples/shop.yaml
```

Fusion recomputes the plan under the engine's migration lock. A changed manifest, target address or inspected schema invalidates the previous ID. IDs cover the exact manifest bytes, including whitespace. Use the same CLI build for review and execution. IDs provide a consistency check. They do not authenticate the reviewer, identify a physical server behind an address or freeze application data.

## Database guides

All four adapters support offline validation and comparison, live plans, drift detection, migration history, apply and guarded rollback. Each adapter implements a defined subset of its engine's schema features.

| Guide | Supported workflow | Recovery |
| --- | --- | --- |
| [SQLite](SQLite.md) | Local file, tables, indexes, nullable columns, explicit renames and [archived column removal](SQLite.md#retire-a-populated-column) | Transactional DDL and verified backup or restore to a new file |
| [PostgreSQL](PostgreSQL.md) | Existing database, `public` schema, tables, indexes, nullable columns and explicit renames | Transactional DDL with an advisory lock |
| [MySQL](MySQL.md) | InnoDB tables, indexes, nullable columns and explicit renames | Table-level commits with resumable revisions |
| [MongoDB](MongoDB.md) | Collections, validators, ascending indexes and [reviewed field copies](MongoDB.md#copy-an-existing-field) | Per-step checkpoints and archived empty collections |

A SQL rename uses one `renamed_from` hint, with other changes applied separately. See [shop-v3.yaml](examples/shop-v3.yaml). The old schema must match exactly on a populated target. Arbitrary SQL, implicit renames, type conversions and broad drops are unsupported. Offline validation covers a wider range of manifest features than live migration.

## Commands and CI

Use `./fusion <command> --help` for flags. An explicit `--db` overrides `FUSION_DB`. Supply a local SQLite path or a `postgres://`, `postgresql://`, `mysql://`, `mongodb://` or `mongodb+srv://` URL. Inject credentials through your environment and configure verified TLS on remote connections.

| Command | Behavior |
| --- | --- |
| `validate -f FILE` | Validate one YAML document offline. |
| `diff --from OLD -f NEW` | Show changed manifest paths offline. Omit `--from` to compare against a database. |
| `plan -f FILE --check` | Preview live changes. Fail on blocked changes. Plain `plan` can report blocks with a successful exit. |
| `apply -f FILE --yes --expect-plan ID` | Recompute, check approval and apply. Ordinary schema changes also accept `--yes` alone. |
| `drift -f FILE` | Exit 0 on a match, 2 on differences and 1 on error. |
| `history` | Inspect up to 50 active revisions, newest first. |
| `rollback --yes` | Reverse the latest eligible migration. Add `--expect-revision N` to refuse a different top revision. |
| `backup` and `restore` | Create a new verified SQLite file with `--db`, `--archive` and `--yes`. |
| `backfill` | Preview MongoDB field copies. Writing requires both `--yes` and `--expect-plan`. |

Add `--json` to these commands for a structured result on stdout. Diagnostics go to stderr. Check `status` for `ok`, `blocked`, `drift` or `error`. Blocked plans have no approval ID. Syntax errors can occur before JSON output. Store reports privately because schema names remain visible.

## Operations

1. Test the migration on a restored copy. Back up the target and rehearse recovery. Use a dedicated migration account and confirm the database selected by the connection string.
2. Run `plan --check --json`, review the changes and save the ID separately from the deployment job. Pause concurrent DDL and coordinate application writes, especially during renames, backfills and rollback.
3. Apply the approved ID, run `drift` and verify application reads and writes. Keep history and reports outside the database for a permanent audit trail. Rollback removes the reversed revision. Revision numbers can be reused, so check the target and history before each rollback.
4. On failure, inspect `history` and the live plan first. MySQL can resume an incomplete apply with its original manifest. MongoDB needs an interrupted revision resolved before further migrations. A SQLite retirement requires recovery from its archive.

Schema checks cannot establish workload capacity, application compatibility or successful disaster recovery in your environment. Verify those properties with representative data before rollout.

## Testing

```sh
go mod verify
go vet ./...
go build ./...
go test -race -count=1 ./...
```

SQLite tests run in temporary directories. The [CI workflow](.github/workflows/ci.yml) also provisions PostgreSQL, MySQL and MongoDB. To run those suites locally, set the following variables for disposable loopback servers whose test accounts may create and remove test databases. Unset variables skip their respective live suites.

```sh
export FUSION_TEST_POSTGRES='postgres://fusion@127.0.0.1:5432/postgres?sslmode=disable'
export FUSION_TEST_MYSQL='mysql://fusion@127.0.0.1:3306/mysql'
export FUSION_TEST_MONGODB='mongodb://127.0.0.1:27017'
go test -race -count=1 ./internal/postgres ./internal/mysql ./internal/mongo
```

## Contributing

[Open an issue](https://github.com/sundaram2021/fusion/issues) with a minimal redacted manifest, engine version, expected behavior and observed report. For a pull request, include a regression test and update the relevant engine guide. Run `gofmt` and the checks above. Changes that write data should cover interrupted execution, retries and recovery.

## License

The repository's [LICENSE](LICENSE) file is empty. Check with the maintainer for reuse and redistribution terms.
