# Fusion

Fusion is a Go CLI for reviewing schema changes in Git, checking a live database for drift and applying migrations from YAML. It can rename a populated SQL column, keep its index and undo the rename without copying rows.

## Run a complete demo

Use Go 1.22.6 or newer, CGO and a C compiler. Run from the repository root.

```sh
CGO_ENABLED=1 go build -o fusion .
./fusion demo
```

The demo uses a temporary SQLite database. It loads the three [shop manifests](examples), inserts order `SHIP-42`, renames its indexed reference field and checks the value before and after rollback. A second rollback would delete the populated column, so Fusion blocks it. The demo ignores `FUSION_DB` and removes its own database when it finishes.

## Choose a database

| Database | Validate and compare files | Live plan, diff, drift, apply and rollback |
| --- | --- | --- |
| SQLite | Yes | [Try the shop example](#try-it-with-sqlite) |
| PostgreSQL | Yes | [Public schema guide](PostgreSQL.md) |
| MySQL | Yes | [InnoDB guide](MySQL.md) |
| MongoDB | Yes | [Validators and indexes](MongoDB.md) |

## Try it with SQLite

Build the CLI as shown above. Choose an unused path for your test database.

```sh
./fusion validate -f examples/shop.yaml
./fusion plan -f examples/shop.yaml --db shop.db
./fusion apply -f examples/shop.yaml --db shop.db --yes
```

The [first manifest](examples/shop.yaml) creates an `orders` table. [Version two](examples/shop-v2.yaml) adds an optional reference and an index. Review the file changes and compare them with the live database before applying them.

```sh
./fusion diff --from examples/shop.yaml -f examples/shop-v2.yaml
./fusion plan -f examples/shop-v2.yaml --db shop.db
```

The live plan should print

```text
+ add column orders.reference
+ create index orders_reference on orders
```

Apply the change, check for drift, then undo just that migration.

```sh
./fusion apply -f examples/shop-v2.yaml --db shop.db --yes
./fusion drift -f examples/shop-v2.yaml --db shop.db
./fusion rollback --db shop.db --yes
./fusion drift -f examples/shop.yaml --db shop.db
```

Both checks should print `No schema changes`. Running `apply` twice against an unchanged schema creates only one migration record.

## Rename a column without losing data

After the walkthrough above, `shop.db` is back at version one. Apply version two and inspect the [version three manifest](examples/shop-v3.yaml).

```sh
./fusion apply -f examples/shop-v2.yaml --db shop.db --yes
./fusion plan -f examples/shop-v3.yaml --db shop.db --json
./fusion apply -f examples/shop-v3.yaml --db shop.db --yes
./fusion history --db shop.db
./fusion rollback --db shop.db --yes
./fusion drift -f examples/shop-v2.yaml --db shop.db
```

Version three changes one column and updates the columns referenced by its named index.

```yaml
columns:
  - {name: id, type: INTEGER, primary_key: true}
  - {name: total_cents, type: INTEGER}
  - {name: tracking_code, renamed_from: reference, type: TEXT, nullable: true}
indexes:
  - {name: orders_reference, columns: [tracking_code]}
```

SQLite, PostgreSQL and MySQL use native `RENAME COLUMN`. A nonempty target must match either the desired schema or the exact previous schema reconstructed from the manifest. Fusion checks the final schema after execution. Rollback restores the original name and preserves data written under either name. An empty database starts directly with the new name.

- Use one `renamed_from` per migration. Choose simple ASCII identifiers of up to 63 characters. Keep the type, constraints and index names unchanged. Update each explicit index's column list.
- Apply unrelated changes separately. Remove the hint from later manifests once all databases have migrated. Coordinate application changes because old queries can fail immediately after a rename.
- Expressions and foreign key references are never rewritten. Changes that need those edits are blocked. MongoDB field renames require a separate document migration.

## Commands

| Command | Behavior |
| --- | --- |
| `validate -f desired.yaml` | Checks a single YAML document against the selected engine's validation rules. |
| `diff --from old.yaml -f desired.yaml` | Compares validated files offline. Prints added, removed and changed paths without printing default values. |
| `plan -f desired.yaml --db TARGET` | Previews live changes and flags unsupported operations. A missing SQLite file is treated as empty and left untouched. |
| `diff -f desired.yaml --db TARGET` | Shows the live plan against the target database. |
| `drift -f desired.yaml --db TARGET` | Exits with code 0 on a match, 2 on differences and 1 on errors. |
| `apply -f desired.yaml --db TARGET --yes` | Recomputes the plan, applies and records schema additions or a column rename. |
| `history --db TARGET` | Lists up to 50 active revisions, newest first. Rollback removes the undone entry. |
| `rollback --db TARGET --yes` | Reverses the latest recorded migration when its safety checks pass. |

Set `FUSION_DB` to a SQLite file path or a PostgreSQL, MySQL or MongoDB connection URL to omit `--db`. For credentials, inject the URL through your environment. An explicit `--db` takes precedence. File-to-file comparisons ignore the environment.

## Automate checks

Add `--json` to any command in the table to write one structured result to stdout. Human diagnostics go to stderr. A preview of the rename above returns this result.

```json
{
  "operation": "plan",
  "engine": "sqlite",
  "status": "ok",
  "changes": [{"action": "rename column", "object": "orders.reference to tracking_code"}],
  "blocked": [],
  "revisions": []
}
```

- A successful preview can list pending changes. Check `status` for `blocked` before approving a plan. Use `drift --json` to fail CI on any difference, including a blocked change.
- `drift` returns exit code 2 and status `drift` on differences. Execution errors return 1 with status `error`. Invalid CLI syntax can fail before a JSON report is produced.
- `history --json` lists revision IDs, states and step counts. MySQL counts changed tables per revision. A pending MongoDB revision counts verified steps. The journal is a rollback stack, so archive reports separately for a permanent audit log.
- JSON excludes connection URLs, SQL statements and manifest default values. Object names and schema paths remain visible. Protect reports as you would schema files.

## Configure a live database

For a first run, use an empty test database. Use a dedicated account and check the target before applying changes. Each command reads the current database again. A saved plan is not executed later.

| Target | Start with | Change and recovery model |
| --- | --- | --- |
| SQLite file | [shop.yaml](examples/shop.yaml) | A write transaction protects the schema and history. |
| `postgres://` or `postgresql://` | [Inventory example](PostgreSQL.md) | A transaction protects changes to the public schema. |
| `mysql://` | [live.yaml](cmdControllers/mysql/live.yaml) | InnoDB changes commit per table. Resume a partial migration with the original manifest or roll it back. |
| `mongodb://` or `mongodb+srv://` | [mongo.yaml](examples/mongo.yaml) | Fusion records each verified validator or index change. Review an interrupted revision and roll it back before applying another. |

`rollback` takes its engine and destination from the target alone. It reverses the latest recorded schema change subject to the engine's safety checks. SQLite, PostgreSQL and MySQL refuse to remove populated columns or tables. MongoDB retains document values when reverting a validator and refuses to remove populated collections. Review the engine guide before using rollback on a shared database.

## How to write a manifest

```yaml
database: sqlite
metadata:
  name: shop
spec:
  charset: UTF8
  tables:
    - name: orders
      columns:
        - {name: id, type: INTEGER, primary_key: true}
        - {name: total_cents, type: INTEGER}
```

The top-level `database` selects the validator. `metadata.name` identifies the manifest. The connection target always comes from `--db` or `FUSION_DB`. SQL manifests require typed columns and primary keys. PostgreSQL and MySQL also require a collation. MongoDB uses `spec.collections` with named, typed document fields.

See the complete [SQLite](cmdControllers/sqlite/sqlite.yaml), [PostgreSQL](cmdControllers/postgresql/postgres.yaml), [MySQL](cmdControllers/mysql/mysql.yaml) and [MongoDB](cmdControllers/mongodb/mongodb.yaml) validation examples. The advanced PostgreSQL example includes partitioning and other offline-only features. Use the smaller live examples above to try each engine. The larger MySQL and MongoDB examples also contain offline-only features.

## Migration boundaries

Back up important databases and review `plan` before using `--yes`. A successful offline validation does not guarantee a live migration can run.

- SQLite manages tables, named indexes and nullable column additions without keys or defaults. New tables can include one primary key, scalar defaults, unique columns, foreign keys and simple `LIKE` checks. Use plain identifiers and UTF-8.
- SQLite compares the complete user schema. Extra objects, incompatible table definitions and removals block the migration. Equivalent SQL written differently can require manual review. Engine tuning options are outside schema drift checks.
- SQLite stores change descriptions and before/after schema fingerprints in `_fusion_history`. Rollback refuses to drop a populated table or a column containing any non-null value. Unexpected schema changes also block rollback.
- Fusion manages structure. The CLI leaves application rows in place and refuses arbitrary SQL, implicit renames, type changes and destructive schema replacement.

## Development

```sh
go test -race ./...
go vet ./...
```

The tests exercise all four validation examples, offline comparisons, JSON output, CLI exit codes, actual SQLite migrations, renames, atomic failure recovery, the demo and rollback safeguards.

The SQLite tests use temporary files. To run the other lifecycle suites, use isolated local servers with permission to create disposable databases. See the integration sections in [PostgreSQL.md](PostgreSQL.md), [MySQL.md](MySQL.md) and [MongoDB.md](MongoDB.md) for the three test connection variables. If a variable is unset, that live suite skips and the offline tests still run.
