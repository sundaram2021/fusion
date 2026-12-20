# Migrate a MongoDB collection

Fusion compares declared fields and indexes with MongoDB's live collection validators and indexes. It installs strict `$jsonSchema` validation for inserts and updates. It never rewrites application documents.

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

Before installing the new validator, Fusion checks existing documents for incompatible values. After rollback, the previous validator is restored. Values already stored in `note` remain in the original documents.

## Supported changes

- Create ordinary collections, add field definitions and create named ascending indexes, including compound and unique indexes. A field with `unique: true` creates a unique single-field index unless an explicit matching index exists. MongoDB's built-in `_id_` index is left alone.
- Use BSON types `String`, `Int`, `Long`, `Double`, `Decimal`, `Bool`, `ObjectId`, `Date`, `Object`, `Array` and `BinData`. Optional fields may be absent. When present, they must match the declared type. Undeclared fields remain allowed.
- Use identifiers of 1–63 ASCII letters, digits and underscores starting with a letter or underscore. Reserve the `_fusion_` prefix. A `mongodb://` or `mongodb+srv://` URL must select an explicit database. Fusion refuses the `admin`, `local` and `config` databases. Keep credentials out of manifests and shell history.
- Existing field removals, type changes, required flag changes, index redefinitions, unmodeled collections and unsupported validators block a migration. The [larger MongoDB example](cmdControllers/mongodb/mongodb.yaml) demonstrates offline checks for application defaults, custom expressions and foreign keys. Those features are outside the live adapter. Connection settings come from the URL.

## Recovery and safety

Use a dedicated database and a trusted migration account. Back up the database and pause concurrent schema changes and application writes during migration. The account needs access to inspect schemas and documents, manage validators, create and remove indexes, rename collections and write the migration journal.

MongoDB schema commands run individually. Fusion records a checkpoint after each verified step in `_fusion_revisions`. A two-minute lease serializes Fusion writes, and a command has a one-minute deadline. If a step fails, inspect `plan`, then use `rollback --yes` to undo the recorded steps. A pending revision blocks subsequent applies. If the live schema or collection identity differs from the last checkpoint, automatic rollback stops. Inspect both states manually before proceeding.

Rollback refuses to remove a populated collection. When reversing a collection creation, it renames the empty collection under `_fusion_archive_` so any write racing with the check remains recoverable. These archives, system collections and Fusion's journal are excluded from drift checks. Review archives separately before deciding when to remove them.

## Integration test

The local test uses a newly generated database, exercises real inserts, rejected documents, unique-index failures, partial recovery and external drift, and removes its test database afterward.

```sh
FUSION_TEST_MONGODB='mongodb://127.0.0.1:27017' go test -race -count=1 ./internal/mongo
```
