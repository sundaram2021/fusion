# Fusion

Fusion checks database schemas stored in YAML. Run `fusion validate` locally or in CI to catch mistakes such as a table without a primary key, a misspelled option, or a MongoDB field without a type. Validation reads one file and requires no database connection or credentials.

## Try it

Use Go 1.22.6 or newer. From the repository root, run

```sh
go build -o fusion .
./fusion validate -f cmdControllers/postgresql/postgres.yaml
```

A successful check prints `Manifest valid` and exits with status 0. Use `-f` or `--file` to select the manifest. A missing file, malformed document or failed schema check produces an error and exits with status 1.

## Write a manifest

Save this example as `shop.yaml`.

```yaml
database: sqlite
metadata:
  name: shop
spec:
  charset: UTF8
  tables:
    - name: orders
      columns:
        - name: id
          type: INTEGER
          primary_key: true
        - name: total_cents
          type: INTEGER
```

Run `./fusion validate --file shop.yaml`. Remove the `primary_key` line and run it again to see the missing-key diagnostic.

## Choose an engine

The top-level `database` selects the validator. The separate `spec.engine` field can describe a storage engine such as InnoDB.

| Database | Example | Requirements |
| --- | --- | --- |
| PostgreSQL | [postgres.yaml](cmdControllers/postgresql/postgres.yaml) | Charset, collation and at least one table |
| MySQL | [mysql.yaml](cmdControllers/mysql/mysql.yaml) | Charset, collation and at least one table |
| SQLite | [sqlite.yaml](cmdControllers/sqlite/sqlite.yaml) | Charset and at least one table. Inline `INTEGER PRIMARY KEY` with optional `AUTOINCREMENT` is supported. |
| MongoDB | [mongodb.yaml](cmdControllers/mongodb/mongodb.yaml) | Engine and at least one collection with named, typed document fields |

All manifests require `metadata.name` and a single YAML document. SQL tables need a name, typed columns and a primary key. Foreign keys need a name, source and target. The decoder rejects unknown schema fields and duplicate keys.

## Scope

Validation checks the manifest structure and the rules above. It does not check a live database, resolve foreign key targets, evaluate SQL expressions or generate migrations. The prototype commands `apply`, `run`, `push`, `get` and `create` return a nonzero exit code so automation cannot mistake them for successful database operations.

## Development

```sh
go test ./...
go vet ./...
```

The CLI tests run all four example manifests and cover invalid schemas, invalid arguments and diagnostic output. A useful next step is a read-only schema diff that shows changes before applying a migration.
