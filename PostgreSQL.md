# Migrate a PostgreSQL schema

Fusion compares a YAML manifest with the tables in an existing database's `public` schema. Use a dedicated test database with an empty `public` schema for this walkthrough. Run the commands from the repository root.

## Create an inventory table

Save this example as `inventory.yaml`.

```yaml
database: postgresql
metadata:
  name: inventory
spec:
  charset: UTF8
  collation: C
  tables:
    - name: products
      columns:
        - {name: id, type: SERIAL, primary_key: true}
        - {name: sku, type: VARCHAR(30), unique: true}
        - {name: cost, type: "DECIMAL(8, 2)"}
        - {name: added, type: TIMESTAMP DEFAULT CURRENT_TIMESTAMP}
      indexes:
        - {name: products_cost, columns: [cost]}
```

Use a PostgreSQL URL in `FUSION_DB`. This example assumes a local role named `fusion` that owns the `inventory` database. Keep credentials outside YAML and shell history. Use verified TLS for remote connections.

```sh
go build -o fusion .
export FUSION_DB='postgres://fusion@127.0.0.1:5432/inventory?sslmode=disable'
./fusion plan -f inventory.yaml
./fusion apply -f inventory.yaml --yes
./fusion drift -f inventory.yaml
```

The plan prints a table and an index. Applying the same file again prints `No changes.` and leaves the migration history unchanged. Both `plan` and `diff` read the live schema without writing. Use `drift` in CI for exit status 0 on a match, 2 on differences and 1 on an error.

## Add a column and undo it

Append this entry to the `columns` list, just above `indexes`.

```yaml
        - {name: notes, type: TEXT, nullable: true}
```

```sh
./fusion diff -f inventory.yaml
./fusion apply -f inventory.yaml --yes
./fusion rollback --yes
./fusion plan -f inventory.yaml
```

The final plan proposes adding `notes` again. Rollback reverses the latest applied revision in this database. It refuses to drop a populated table or a column with any non-null values. Changes to the tracked schema since that revision also prevent rollback.

## Rename an indexed column

Start with the original inventory manifest and database before adding `notes`. Copy the manifest to `prices.yaml`. Change the `cost` definition to `{name: price, renamed_from: cost, type: "DECIMAL(8, 2)"}` and the corresponding index column list to `[price]`. Keep the index name.

```sh
./fusion plan -f prices.yaml --json
./fusion apply -f prices.yaml --yes
./fusion history --json
./fusion rollback --yes
./fusion drift -f inventory.yaml
```

The server renames the existing column, preserving its values. Fusion checks the entire previous and desired schema. Use a separate revision for other changes. The rename and its journal entry commit in the same transaction.

## What Fusion manages

- Each ordinary table needs one primary key column. Columns are required unless marked `nullable: true`. A new column on an existing table must be nullable and have no default.
- Supported types include integers, `serial`, `bigserial`, `boolean`, `real`, `double precision`, `numeric`, `decimal(p,s)`, `text`, `varchar(n)`, `date`, `timestamp`, `timestamptz`, `uuid`, `jsonb` and `bytea`. Timestamp columns accept `CURRENT_TIMESTAMP`. Use ASCII identifiers up to 63 characters starting with a letter or underscore.
- Single-column unique constraints and named B-tree indexes are supported. Arbitrary checks, composite foreign keys, partitioning, custom defaults and destructive edits are outside this live adapter. The [larger PostgreSQL example](cmdControllers/postgresql/postgres.yaml) demonstrates offline validation.
- The URL selects the database. The database name, charset, collation, engine and server options in the manifest are descriptive. Drift checks cover table structure and supported indexes in `public`. They exclude roles, grants, views, comments, sequence values, server settings and other schemas.
- Extra tables, incompatible columns and unsupported structures can appear as `BLOCKED` in a plan. They prevent the whole apply. Review the differences, then reconcile the manifest and database explicitly.

## Operational details

Each write runs inside a transaction with a database advisory lock for Fusion. The migration role needs permission to create a schema, own the affected tables and create objects in `public`. Use the same trusted migration role each time. Reserve `fusion_meta.revisions` for Fusion's schema snapshots. Back up the database before migrations. Rollback takes exclusive locks on affected tables and can briefly block readers and writers. Coordinate other schema changes separately.

The opt-in lifecycle test creates and drops its own scratch database. Use a local PostgreSQL role with `CREATEDB`.

```sh
FUSION_TEST_POSTGRES='postgres://fusion@127.0.0.1:5432/postgres?sslmode=disable' \
  go test -race -count=1 ./internal/postgres
```

## Foreign keys and integer checks

[ledger.yaml](examples/ledger.yaml) adds a single-column foreign key and a named check. Fusion creates constraints after the tables and drops them first on rollback. Reference a primary or inline unique column of the same type. Supported actions are `NO ACTION`, `RESTRICT`, `CASCADE` and `SET NULL` on nullable columns. Checks compare one integer column with a non-negative integer of up to nine digits using `=`, `<>`, `<`, `>`, `<=` or `>=`. Changes to existing constraint definitions are blocked. Adding a constraint scans existing rows and can take locks.

## Build an index online

Use a direct PostgreSQL session or session pooling. Transaction pooling cannot preserve the session advisory lock. Start on a fresh scratch database selected by `FUSION_DB`.

```sh
./fusion apply -f examples/ledger.yaml --yes
./fusion plan -f examples/ledger-index.yaml --online --check --json
./fusion apply -f examples/ledger-index.yaml --online --yes --expect-plan '<reviewed-plan-id>'
./fusion drift -f examples/ledger-index.yaml
```

This mode permits one new non-unique B-tree index on an existing table. Review the same mode you will deploy. The 30-minute command deadline and five-second lock wait limit can stop long builds. Concurrent builds may still wait for transactions and short metadata locks. Rollback uses normal table locks.

Fusion journals intent before running `CREATE INDEX CONCURRENTLY` under a generated staging name. It checks the index and original schema, then renames the index and commits history together. If interrupted, inspect `history --json` for the pending revision and `staging_index`. Re-run the same online plan and reviewed apply when the staging index is absent or valid. If the original schema is intact and no staging index exists, a guarded rollback can cancel the pending revision.

If the primary fails during a concurrent build, first fence the old primary and confirm the promoted writer. On the new endpoint run a fresh online plan. When the generated staging name, non-unique index definition, original table identity and full prior schema match, Fusion can propose `replace invalid staging index`. Review the new plan ID, which includes the failed index identity. Applying that ID drops only that staging index concurrently, then rebuilds and verifies it. Other changes still stop recovery. Re-run the plan if interrupted again. Keep external DDL paused throughout recovery.
