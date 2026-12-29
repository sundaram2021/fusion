# Migrate a SQLite database

## Continuous writes

For apply, rollback and retirement, Fusion waits up to 30 seconds to acquire the SQLite writer reservation. Only a busy `BEGIN IMMEDIATE` is retried. Schema inspection and approval checks occur after acquisition, and the transaction runs once. A timeout stops the command before the migration starts. During the transaction SQLite uses its normal five-second busy timeout. A large index build can still block other writers. Plan a maintenance window when your application cannot absorb that delay.

## Create and extend a schema

Follow the [build instructions](Readme.md#quick-start). Choose an unused path for your test database.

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

The live plan includes a plan ID and these changes.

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
- Expressions and foreign key references are never rewritten. Changes that need those edits are blocked. For MongoDB, use [staged field copies](MongoDB.md#copy-an-existing-field).

## Back up and recover

Keep backups on protected storage. A snapshot includes the full database, application data and migration journal. Choose an unused destination for each operation. The parent directory must exist and support hard links and directory sync.

```sh
./fusion backup --db shop.db --archive snapshot.db --yes
./fusion restore --archive snapshot.db --db recovered.db --yes
./fusion drift --db recovered.db -f examples/shop-v2.yaml
./fusion history --db recovered.db
```

Both commands use SQLite's online backup API, including committed writes still in the WAL. Fusion creates a private file in the destination directory, checks integrity and foreign keys, then publishes the finished snapshot without replacing an existing file. The copy deadline is ten minutes. A restore always targets a new path. Existing files, symbolic links at the destination and leftover SQLite sidecars block publication.

Review restored data and replay or reconcile newer writes before switching application connections. A snapshot contains no subsequent writes. Retain a separate off-host copy and test restoration regularly. These files contain plaintext data.

## Retire a populated column

Only use this procedure after application readers and writers have stopped using the field. Pause writes for the operation and keep both manifests in version control. Start with the exact version two schema above. This example removes the optional `orders.reference` column and its index.

```sh
./fusion plan --db shop.db --retire-from examples/shop-v2.yaml \
  -f examples/shop.yaml --check --json
```

Check the reported column and index. Supply the reviewed `plan_id` below. An ordinary apply still refuses this removal.

```sh
APPROVED_PLAN='paste-the-reviewed-plan-id'
./fusion apply --db shop.db --retire-from examples/shop-v2.yaml \
  -f examples/shop.yaml --expect-plan "$APPROVED_PLAN" \
  --archive before-retirement.db --yes
./fusion drift --db shop.db -f examples/shop.yaml
./fusion restore --archive before-retirement.db --db recovery-test.db --yes
./fusion drift --db recovery-test.db -f examples/shop-v2.yaml
```

Fusion compares the previous manifest to the entire live schema. The desired file must remove exactly one nullable column without a key, default or dependent constraint. Remove any nonunique single-column indexes on it in the same edit. Unique or compound indexes block retirement. Keep table and column order unchanged.

Fusion reserves the writer lock, creates and verifies the complete pre-change archive, then executes and verifies the removal in a transaction. Archive failure stops the migration. A later DDL or commit failure can leave a verified archive in place. Check drift and history before retrying with a fresh path.

History marks the retirement revision as `archived`. **Recovery requires the archive.** In-place rollback stops at a retirement because rebuilding a removed field could overwrite later changes. Restore to a new database, verify it and reconcile later writes before cutover.

## Schema rules

- Use UTF-8, plain SQL identifiers and one primary key per table. New tables support scalar defaults, unique columns, foreign keys and simple `LIKE` checks. Additional columns must be nullable without a default or key.
- Fusion compares the full user schema. Extra objects and incompatible table definitions block changes. Equivalent SQL written differently may need manual review. Engine tuning options fall outside drift checks.
- `_fusion_history` records migration steps and schema fingerprints. Rollback checks the latest fingerprint and foreign keys and refuses to drop populated tables or columns containing any non-null value.
