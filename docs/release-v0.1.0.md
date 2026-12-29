Fusion v0.1.0 is the first packaged release of the Go CLI for reviewing database changes in YAML.

- Inspect live schemas and bind a deployment to a reviewed plan.
- Build a PostgreSQL index concurrently or request MySQL online DDL.
- Manage named foreign keys in PostgreSQL and MySQL and integer checks in PostgreSQL.
- Copy MongoDB fields in resumable batches and recover archived SQLite data.
- Check the [benchmark results](https://github.com/sundaram2021/fusion/tree/v0.1.0/bench) and [operating limits](https://github.com/sundaram2021/fusion/blob/v0.1.0/docs/operations.md) before rollout.

Download the ZIP for your operating system and CPU. Verify its SHA-256 checksum, extract it and run `./fusion demo` or `.\fusion.exe demo`. The demo uses a temporary SQLite file.

This release supports selected schema changes. Rehearse migrations on a restored copy and regenerate any plans produced with a different build. Online mode can still wait for locks.
