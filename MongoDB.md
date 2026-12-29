# Migrate a MongoDB collection

Fusion compares declared fields and indexes with MongoDB's live collection validators and indexes. It installs strict `$jsonSchema` validation for inserts and updates. Ordinary schema migrations leave documents unchanged. A separate reviewed backfill can populate missing fields.

## Try a local migration

Start a local MongoDB server, then run these commands from the repository root against an unused database. The [shop manifest](examples/mongo.yaml) requires two string fields on every order and a unique compound index on those fields.

```sh
go build -o fusion .
export FUSION_DB='mongodb://127.0.0.1:27017/fusion_demo'
./fusion validate -f examples/mongo.yaml
./fusion plan -f examples/mongo.yaml
./fusion apply -f examples/mongo.yaml --yes
./fusion drift -f examples/mongo.yaml
```

The first plan should propose two changes.

```text
+ create collection orders
+ create index orders.customer_reference
```

Use `./fusion history --json` to inspect active revisions. An interrupted revision remains `pending` with a count of verified steps. Applying the same manifest again makes no schema changes. For CI, `drift` exits with 0 on a match, 2 on differences and 1 on errors.

## Extend and undo a validator

Copy `examples/mongo.yaml` to `orders-v2.yaml`. Insert the following entry under `documents` next to the other fields.

```yaml
        - note: {type: String}
```

```sh
./fusion diff -f orders-v2.yaml
./fusion apply -f orders-v2.yaml --yes
./fusion rollback --yes
./fusion drift -f examples/mongo.yaml
```

`plan` and `apply` both check existing documents for incompatible values before a validator change. After rollback, the previous validator is restored. Values already stored in `note` remain in the original documents.

## Copy an existing field

To move application reads from `reference` to `tracking_code`, start with the [original schema](examples/mongo.yaml). Have application writers populate both fields and arrange a maintenance window. Use an account with read and update access. Back up the database first.

1. Add the [optional field](examples/mongo-v2.yaml). The schema change leaves existing documents untouched.
2. Pause writers. Preview how many documents have a source field and no destination. Inspect the JSON `documents` count, field names, target database and `plan_id`.

```sh
./fusion plan -f examples/mongo-v2.yaml --check
./fusion apply -f examples/mongo-v2.yaml --yes
./fusion backfill --collection orders --from reference --to tracking_code --json
```

3. Use the reviewed ID to copy the values. Run another preview to confirm that zero documents remain.

```sh
APPROVED_PLAN='paste-the-reviewed-plan-id'
./fusion backfill --collection orders --from reference --to tracking_code \
  --expect-plan "$APPROVED_PLAN" --yes
./fusion backfill --collection orders --from reference --to tracking_code --json
```

4. Confirm every application writer now supplies both fields. Promote the new field to [required](examples/mongo-v3.yaml), verify drift, then resume writes.

```sh
./fusion plan -f examples/mongo-v3.yaml --check
./fusion apply -f examples/mongo-v3.yaml --yes
./fusion drift -f examples/mongo-v3.yaml
```

Both fields must be declared with matching BSON types. The destination must be optional and outside unique indexes. Nested paths and `_id` are excluded. Missing source fields are skipped. Invalid documents and unequal existing destinations block the copy. The update only matches documents where the destination is absent, preserving both the source and any existing values.

The backfill plan binds the target, inspected schema, field selection and eligible count. Document identities and values may change between scans. Each document update is atomic, and the entire collection can take several scans. If the one-minute deadline expires or a write fails, some documents may already have changed. Inspect the data and preview again to resume. Use bounded passes for large writes. If the scans alone exceed the deadline, use a separate data migration.

A backfill changes data and creates no schema revision. Schema rollback retains all copied values. The original field and any existing indexes stay in place. Use your backup and application-specific reconciliation for data recovery.

## Supported changes

- Create ordinary collections, add field definitions and create named ascending indexes, including compound and unique indexes. A field with `unique: true` creates a unique single-field index unless an explicit matching index exists. MongoDB's built-in `_id_` index is left alone.
- Use BSON types `String`, `Int`, `Long`, `Double`, `Decimal`, `Bool`, `ObjectId`, `Date`, `Object`, `Array` and `BinData`. Optional fields may be absent. When present, they must match the declared type. Undeclared fields remain allowed.
- Use identifiers of 1–63 ASCII letters, digits and underscores starting with a letter or underscore. Reserve the `_fusion_` prefix. A `mongodb://` or `mongodb+srv://` URL must select an explicit database. Fusion refuses the `admin`, `local` and `config` databases. Keep credentials out of manifests and shell history.
- Existing field removals, type changes, loosening required fields, index redefinitions, unmodeled collections and unsupported validators block a migration. The [larger MongoDB example](cmdControllers/mongodb/mongodb.yaml) demonstrates offline checks for application defaults, custom expressions and foreign keys. Those features are outside the live adapter. Connection settings come from the URL.

## Recovery and safety

Use a dedicated database and a trusted migration account. Back up the database and pause concurrent schema changes and application writes during migration. The account needs access to inspect schemas and documents, manage validators, create and remove indexes, rename collections and write the migration journal.

MongoDB schema commands run individually. Fusion records a checkpoint after each verified step in `_fusion_revisions`. A two-minute lease serializes Fusion writes, and a command has a one-minute deadline. If a step fails, inspect `plan`, then use `rollback --yes` to undo the recorded steps. A pending revision blocks subsequent applies. If the live schema or collection identity differs from the last checkpoint, automatic rollback stops. Inspect both states manually before proceeding.

Rollback refuses to remove a populated collection. When reversing a collection creation, it renames the empty collection under `_fusion_archive_` so any write racing with the check remains recoverable. These archives, system collections and Fusion's journal are excluded from drift checks. Review archives separately before deciding when to remove them.

## Replica set recovery

Use a replica set URI with multiple seeds and the correct `replicaSet` name. Fusion requests primary reads and majority writes. If the primary changes while a backfill is running, wait for a writable primary, pause application writers and check the destination values. An interrupted command may leave its two-minute lease behind. Allow it to expire and keep clocks synchronized. Preview with the original flags, review the number of missing destinations and use the new plan ID to resume. Reconcile any conflicting values before retrying. Rolling back a validator does not undo a field copy.

## Integration test

The local test uses a newly generated database, exercises real inserts, rejected documents, reviewed backfills, stricter validators, unique-index failures, partial recovery and external drift, and removes its test database afterward.

```sh
FUSION_TEST_MONGODB='mongodb://127.0.0.1:27017' go test -race -count=1 ./internal/mongo
```

## Bound a backfill

Use `--batch-size` (1–5,000, default 500) and `--max-batches` (default 0 for all) on **both** preview and apply. A change to either flag requires a new approval. To limit one pass to 10,000 documents, use the following commands after adding the optional destination field.

```sh
./fusion backfill --collection orders --from reference --to tracking_code \
  --batch-size 500 --max-batches 20 --json
./fusion backfill --collection orders --from reference --to tracking_code \
  --batch-size 500 --max-batches 20 --json --yes --expect-plan '<reviewed-plan-id>'
```

An intentionally bounded pass exits successfully with `status: partial` if work remains. Check `copied`, `batches` and `remaining`. Repeat preview and approval until a fresh preview reports zero documents. Existing destinations are never overwritten. Scans still run across the collection and count toward the command deadline.
