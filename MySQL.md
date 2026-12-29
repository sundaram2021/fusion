# Migrate an InnoDB schema

Fusion can compare a YAML manifest to a live MySQL database and apply additions or an explicit column rename. Each changed table gets one DDL statement. MySQL commits DDL independently, so a migration across multiple tables can stop partway through. Fusion keeps a revision journal to resume the migration or undo completed steps.

## Try the lifecycle

Start with an existing empty database named `inventory` and a migration account that can read and modify its schema. Run these commands from the repository root. The local example assumes a test account named `fusion`. Set `FUSION_DB` through your secret manager when a password is required. For a remote server, append `?tls=true` to verify its certificate.

```sh
go build -o fusion .
export FUSION_DB='mysql://fusion@127.0.0.1:3306/inventory'
cp cmdControllers/mysql/live.yaml inventory.yaml
./fusion validate -f inventory.yaml
./fusion plan -f inventory.yaml
./fusion apply -f inventory.yaml --yes
./fusion drift -f inventory.yaml
```

The [example manifest](cmdControllers/mysql/live.yaml) creates a products table with an auto-incrementing key, unique SKU, decimal price, timestamp and price index. After the first apply, drift should print `No changes.` and exit with status 0.

Append this entry at the end of the `columns` list, immediately above `indexes`.

```yaml
        - {name: notes, type: TEXT, nullable: true}
```

```sh
./fusion diff -f inventory.yaml
./fusion apply -f inventory.yaml --yes
./fusion rollback --yes
./fusion plan -f inventory.yaml
```

The final plan proposes adding `notes` again. The original table and its rows remain. Use `drift` in CI to get status 2 for pending changes, incompatible schema or an unfinished revision. Other errors return status 1.

## Rename an indexed column

Start with the original inventory manifest and database before adding `notes`. Copy the manifest to `prices.yaml`. Change the `cost` definition to `{name: price, renamed_from: cost, type: "DECIMAL(8, 2)"}` and the corresponding index column list to `[price]`. Keep the index name.

```sh
./fusion plan -f prices.yaml --json
./fusion apply -f prices.yaml --yes
./fusion history --json
./fusion rollback --yes
./fusion drift -f inventory.yaml
```

The server renames the existing column, preserving its values. Fusion checks the entire previous and desired schema. Use a separate revision for other changes. Use a server supporting `RENAME COLUMN`, such as MySQL 8.4. For a column that uses an inline unique index, declare the original index name explicitly in the new manifest.

## Recover an interrupted migration

1. Run `plan` against the same database and manifest. Check for an unfinished revision, blocked differences or a MySQL error code.
2. Fix the underlying cause. For example, a new unique index may fail because two rows have the same value.
3. Run the same `apply --yes` command to resume or `rollback --yes` to undo the completed steps. If rollback itself was interrupted, repeat `rollback --yes`.

Fusion accepts an interrupted revision only when the live tables match the recorded changes in order. Rollback locks the affected tables for writing, checks all of them before removing anything, and refuses to drop a nonempty table or a column containing non-null values. A completed migration can be reversed only if the tracked schema still matches its snapshot.

## Scope and permissions

- Target a dedicated existing database. The URL chooses the database. Fusion compares all visible tables, including their column order, types, nullability, primary keys, supported defaults, indexes and table collation. Keep unrelated schemas separate.
- Use InnoDB with `utf8mb4`, a matching collation, one primary key per table and simple ASCII names. Supported changes create tables, append nullable columns without defaults and add named B-tree indexes. Timestamps and datetimes can default to `CURRENT_TIMESTAMP` on new tables.
- Keep server settings, grants, comments, routines and data outside the manifest. They are outside drift checks. The [advanced sample](cmdControllers/mysql/mysql.yaml) covers offline validation. Partitioning, custom checks, composite foreign keys, triggers and destructive edits are outside the live adapter.
- Use a trusted migration account with catalog visibility, table and index DDL permissions, `LOCK TABLES`, and read/write access to the reserved `_fusion_mysql_revisions` journal. Keep its contents private to that account. Fusion serializes writes with a database-specific named lock. Coordinate external DDL separately. Snapshots compare structure and cannot distinguish an identical table recreated outside Fusion.
- Take a backup before applying changes. Rollback reverses schema additions and explicit renames. It cannot restore deleted data or reset counters. Table locks may block other sessions.

## Integration test

The lifecycle test has run against MySQL 8.4.13 and MariaDB 11.8.9. Use an isolated local server with permission to create and drop a database. The test creates a uniquely named database, exercises recovery after a failed unique index and removes its test database on exit.

```sh
FUSION_TEST_MYSQL='mysql://fusion@127.0.0.1:3306/mysql' \
  go test -race -count=1 ./internal/mysql
```

## Foreign keys

[mysql-orders.yaml](examples/mysql-orders.yaml) references a primary key of matching type. Use an explicit index starting with the child column or make that column the primary key. Fusion plans parents before children and rolls back in reverse order. It supports single-column references within one database, with `RESTRICT`, `NO ACTION`, `CASCADE` or `SET NULL` on nullable columns. Cycles, composite references and changes to existing foreign keys are blocked.

## Online additions

Use `plan --online --check --json` with an existing InnoDB table. Pass the same manifest with `apply --online --yes --expect-plan ID`. Fusion adds `ALGORITHM=INPLACE, LOCK=NONE` to each ALTER for nullable column or index additions. The server can reject unsupported combinations. Fusion stops instead of retrying with a stronger lock. Metadata lock waits and table rebuilds are still possible. The online command deadline is 30 minutes.

If an online revision is interrupted, check history, resolve the cause and run a new online plan with the original manifest. Review the remaining steps and pass the new ID to online apply. You can also roll back a verified prefix of completed changes. Rollback can block writers.

## Changing primaries

Fusion checks the server's global `read_only` setting before applying or rolling back, including for privileged users. After a failure, fence the old primary and confirm the replacement has all required transactions and is writable. Repoint `FUSION_DB`, inspect history and review a fresh plan. A server can change roles after the initial check. Keep database-level fencing enabled and coordinate promotions with the deployment process.
