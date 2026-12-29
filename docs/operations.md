# Operating Fusion

Use a dedicated migration role and a verified TLS connection for remote targets. Set `FUSION_DB` to a local SQLite file or a PostgreSQL, MySQL or MongoDB URL. An explicit `--db` takes precedence. Keep credentials out of Git and command history. JSON output includes schema names, so store reports privately.

## Review and deploy

1. Test on a restored copy and rehearse recovery. Use `validate --live -f FILE` to catch unsupported manifest features offline and `plan --check -f FILE --json` against the intended target.
2. Review the target and changes and retain the plan ID separately from deployment. Use the same CLI build, exact file bytes, flags and target for `apply --yes --expect-plan ID`. Ordinary applies accept `--yes` alone, so enforce plan approval in your deployment job.
3. Run `drift -f FILE`, exercise application reads and writes, and archive reports and history outside the target. When rolling back, verify the database and latest ID and pass `--expect-revision N`. Rolling back removes that revision and some engines can reuse numbers.

Plan IDs bind the target address, manifest, execution mode and inspected schema. They do not authenticate a reviewer, freeze rows or identify a physical server behind an address. Coordinate external schema changes separately. Reserve the migration journal for the migration role. Pause writes before a backfill or any operation that requires stable data.

| Command | Operational detail |
| --- | --- |
| `validate -f FILE` | Checks one YAML document. Add `--live` to compile it with its adapter offline. |
| `diff --from OLD -f NEW` | Compares YAML offline. Without `--from`, compares against a database. |
| `plan -f FILE --check` | Exits 1 on a blocked plan. Plain plan may exit 0 and report blocked changes. |
| `apply -f FILE --yes --expect-plan ID` | Recomputes the plan under a migration lock. |
| `drift -f FILE` | Exits 0 on a match, 2 on a difference and 1 on error. |
| `history` | Shows up to 50 active revisions, newest first. |
| `rollback --yes --expect-revision N` | Reverses the top eligible revision. Locks can block reads and writes. |
| `backup` and `restore` | Use a new SQLite file with `--db`, `--archive` and `--yes`. |
| `backfill` | Copies MongoDB fields. Writes require a plan ID and confirmation. |

Append `--json` for structured output. Check both the exit code and `status` for `ok`, `blocked`, `drift`, `partial` or `error`. A bounded backfill can return success with `partial`. Read `remaining` and review a fresh plan before continuing. Flag parsing failures may occur before JSON output.

## Recovery

If a connection drops, the commit outcome can be unknown. Stop the deployment and pause other schema changes. Use your database or cluster manager to fence the old writer, check replication progress and confirm one writable primary. Resolve any missing transactions before continuing. Fusion does not promote nodes or reconcile divergent histories.

Point `FUSION_DB` at the confirmed writer, inspect `history --json` and compare the live schema with the original manifest. Re-plan and review the remaining work even if a proxy kept the same address. Never replay an apply or rollback on a timer. Wait for any active MongoDB migration lease to expire. After recovery check drift, data invariants and application reads and writes before resuming deployment.

| Engine | First action after interruption |
| --- | --- |
| [PostgreSQL](../PostgreSQL.md) | Inspect `history --json`. Transactional DDL commits with its journal. Resume a pending online index with the original manifest and a fresh online approval. |
| [MySQL](../MySQL.md) | Check the committed table changes. Correct the failed step, then use the original manifest and mode or reverse a known prefix. |
| [MongoDB](../MongoDB.md) | Inspect the latest checkpoint before rolling back. For partial field copies, pause writers and preview the remaining work. |
| [SQLite](../SQLite.md) | Check drift and history. Restore archived column removals to a new file and verify data before switching. |

Never assume rollback restores application data, grants or objects outside the tracked schema. Keep a tested backup. A failed migration can leave an invalid PostgreSQL staging index, a pending revision or partially copied documents. Stop and inspect any unexpected schema or history before proceeding.

## Development and release

Run `go mod verify`, `go vet ./...`, `go build ./...`, `go test -race -count=1 -p 2 ./...` and `go run . demo`. Each server guide describes its opt-in test URL. Without those variables the live suites skip. CI provisions disposable servers and exercises all four adapters.

Build a native archive with `python3 scripts/package.py dev`. The script checks the version and demo and writes a ZIP and SHA-256 file in `dist/`. To cut a release, update `VERSION`, add the matching release notes in `docs/` and use the exact subject `Release vX.Y.Z` on main. CI publishes only after the test job and all three native builds pass. Verify the published checksums before installing.

Regenerate the demo from the repository root with a built CLI, Node.js, the `sharp` module, DejaVu Sans Mono and ImageMagick 7 using `node scripts/demo.cjs`. It captures actual demo output and renders it in four timed sections.
