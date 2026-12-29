"""Continuously exercise real CLI migrations alongside isolated application traffic."""

import argparse
import json
import math
import os
import platform
import random
import sqlite3
import statistics
import tempfile
import threading
import time
import uuid
from collections import Counter
from concurrent.futures import ThreadPoolExecutor
from contextlib import contextmanager
from datetime import UTC, datetime
from pathlib import Path

from compare import BASE, connect, scratch, url
from stress import check, cli

MONGO = """database: mongodb
metadata: {name: soak}
spec:
  engine: MongoDB
  collections:
    - name: orders
      documents:
        - amount: {type: Int, required: true}
"""


def manifests(folder, engine):
    base = BASE
    if engine == "mysql":
        base = (
            BASE.replace("postgresql", "mysql")
            .replace("UTF8", "utf8mb4")
            .replace("collation: C", "collation: utf8mb4_unicode_ci")
        )
    if engine == "sqlite":
        base = (
            BASE.replace("postgresql", "sqlite")
            .replace("  collation: C\n", "")
            .replace("type: bigint", "type: INTEGER")
        )
    if engine == "mongo":
        base = MONGO
    index = "fields" if engine == "mongo" else "columns"
    first, second = folder / "before.yaml", folder / "after.yaml"
    first.write_text(base)
    second.write_text(
        base
        + "      indexes:\n        - {name: orders_amount, "
        + index
        + ": [amount]}\n"
    )
    return first, second


@contextmanager
def target(engine, folder):
    """Never accept arbitrary production addresses or database names."""
    if engine == "postgres":
        with scratch() as db:
            yield url(db), lambda: connect(db)
    elif engine == "sqlite":
        file = folder / "orders.db"
        yield (
            str(file),
            lambda: sqlite3.connect(file, timeout=0.025, isolation_level=None),
        )
    elif engine == "mysql":
        import pymysql

        port = int(os.getenv("MYSQL_PORT", "3306"))
        name = "fusion_soak_" + uuid.uuid4().hex

        def open_mysql(database=None):
            return pymysql.connect(
                host="127.0.0.1",
                user="root",
                port=port,
                database=database,
                autocommit=True,
                connect_timeout=10,
                read_timeout=90,
            )

        with open_mysql() as admin, admin.cursor() as cur:
            cur.execute(f"CREATE DATABASE {name}")
            try:
                yield f"mysql://root@127.0.0.1:{port}/{name}", lambda: open_mysql(name)
            finally:
                cur.execute(f"DROP DATABASE {name}")
    else:
        import pymongo

        port = int(os.getenv("MONGO_PORT", "27017"))
        name = "fusion_soak_" + uuid.uuid4().hex
        uri = f"mongodb://127.0.0.1:{port}/{name}"
        with pymongo.MongoClient(
            uri, serverSelectionTimeoutMS=10000, socketTimeoutMS=90000
        ) as client:
            try:
                yield uri, lambda: client[name].orders
            finally:
                client.drop_database(name)


def seed(engine, db, rows):
    if engine == "mongo":
        for start in range(0, rows, 5000):
            db.insert_many(
                [{"_id": i, "amount": 0} for i in range(start, min(rows, start + 5000))]
            )
        return db.database.client.server_info()["version"]
    cur = db.cursor()
    if engine == "postgres":
        cur.execute(
            "INSERT INTO orders SELECT i,0 FROM generate_series(0,%s) i", (rows - 1,)
        )
        cur.execute("ANALYZE orders")
        cur.execute("SHOW server_version")
        return cur.fetchone()[0]
    if engine == "sqlite":
        cur.execute("PRAGMA journal_mode=WAL")
        cur.execute(
            """WITH RECURSIVE seq(n) AS (VALUES(0) UNION ALL SELECT n+1 FROM seq WHERE n+1<?)
                       INSERT INTO orders SELECT n,0 FROM seq""",
            (rows,),
        )
        return sqlite3.sqlite_version
    for start in range(0, rows, 5000):
        cur.executemany(
            "INSERT INTO orders (id,amount) VALUES (%s,%s)",
            [(i, 0) for i in range(start, min(rows, start + 5000))],
        )
    cur.execute("SELECT version()")
    return cur.fetchone()[0]


def traffic(opts, factory, i, stop, gate):
    db = factory()
    hist = Counter()
    completed = 0
    busy = 0
    span = (opts.rows - 1 - i) // opts.workers + 1
    try:
        if opts.engine != "mongo":
            cursor = db.cursor()
            bind = "?" if opts.engine == "sqlite" else "%s"
            update = "UPDATE orders SET amount=amount+1 WHERE id=" + bind
            read = "SELECT amount FROM orders WHERE id=" + bind
        gate.wait(timeout=60)
        while not stop.is_set():
            key = i + opts.workers * (completed % span)
            started = time.perf_counter_ns()
            if opts.engine == "mongo":
                res = db.update_one({"_id": key}, {"$inc": {"amount": 1}})
                check(res.modified_count == 1, "MongoDB write mismatch")
                observed = db.find_one({"_id": key})["amount"]
            else:
                if opts.engine == "sqlite":
                    # Only retry writer acquisition. Include all waiting in latency.
                    while True:
                        try:
                            cursor.execute("BEGIN IMMEDIATE")
                            break
                        except sqlite3.OperationalError as exc:
                            if (
                                (getattr(exc, "sqlite_errorcode", 0) & 255)
                                != sqlite3.SQLITE_BUSY
                                or time.perf_counter_ns() - started >= 30_000_000_000
                            ):
                                raise
                            busy += 1
                            time.sleep(random.uniform(0.001, 0.004))
                cursor.execute(update, (key,))
                check(cursor.rowcount == 1, "SQL write mismatch")
                if opts.engine == "sqlite":
                    cursor.execute("COMMIT")
                cursor.execute(read, (key,))
                observed = cursor.fetchone()[0]
            check(observed == completed // span + 1, "read after write mismatch")
            # Microseconds in power-of-1.05 buckets, bounded even for long runs.
            micros = max(1, (time.perf_counter_ns() - started) / 1000)
            hist[math.ceil(math.log(micros, 1.05))] += 1
            completed += 1
        return completed, hist, busy
    except Exception:
        stop.set()
        gate.abort()
        raise
    finally:
        if opts.engine != "mongo":
            db.close()


def verify(opts, db, totals):
    if opts.engine == "mongo":
        data = ((doc["_id"], doc["amount"]) for doc in db.find().sort("_id", 1))
    else:
        cur = db.cursor()
        cur.execute("SELECT id,amount FROM orders ORDER BY id")
        data = cur
    size = 0
    for key, amount in data:
        owner = key % opts.workers
        span = (opts.rows - 1 - owner) // opts.workers + 1
        cycles, remainder = divmod(totals[owner], span)
        check(
            key == size and amount == cycles + (key // opts.workers < remainder),
            f"mismatch at {size}",
        )
        size += 1
    check(size == opts.rows, "missing rows")
    if opts.engine == "sqlite":
        check(
            db.execute("PRAGMA integrity_check").fetchone() == ("ok",),
            "failed integrity_check",
        )


def percentile(hist, fraction):
    rank = math.ceil(sum(hist.values()) * fraction)
    for bucket in sorted(hist):
        rank -= hist[bucket]
        if rank <= 0:
            return round(1.05**bucket / 1000, 3)
    raise RuntimeError("no requests")


def exercise(opts, folder, uri, factory):
    first, second = manifests(folder, opts.engine)
    flags = ["--online"] if opts.engine in ("postgres", "mysql") else []
    cli(uri, "apply", "-f", first, "--yes")
    db = factory()
    try:
        version = seed(opts.engine, db, opts.rows)
        gate = threading.Barrier(opts.workers + 1)
        stop = threading.Event()
        timings = []
        with ThreadPoolExecutor(max_workers=opts.workers) as pool:
            futures = [
                pool.submit(traffic, opts, factory, i, stop, gate)
                for i in range(opts.workers)
            ]
            try:
                gate.wait(timeout=60)
                start = time.monotonic()
                started = datetime.now(UTC).isoformat()
                while not stop.is_set() and time.monotonic() - start < opts.seconds:
                    tick = time.monotonic()
                    plan = cli(uri, "plan", "--check", "-f", second, *flags)[1]
                    check(len(plan["changes"]) == 1, "missing index addition")
                    t = time.monotonic()
                    cli(
                        uri,
                        "apply",
                        "--yes",
                        "--expect-plan",
                        plan["plan_id"],
                        "-f",
                        second,
                        *flags,
                    )
                    applied = time.monotonic() - t
                    cli(uri, "drift", "-f", second)
                    history = cli(uri, "history")[1]["revisions"]
                    check(
                        len(history) == 2 and history[0]["state"] == "applied",
                        "history mismatch",
                    )
                    cli(
                        uri,
                        "rollback",
                        "--yes",
                        "--expect-revision",
                        str(history[0]["id"]),
                    )
                    cli(uri, "drift", "-f", first)
                    timings.append(round(applied * 1000, 3))
                    print(
                        "cycle",
                        len(timings),
                        "elapsed",
                        int(time.monotonic() - start),
                        "apply_ms",
                        timings[-1],
                        flush=True,
                    )
                    stop.wait(
                        max(
                            0,
                            min(tick + opts.interval, start + opts.seconds)
                            - time.monotonic(),
                        )
                    )
            finally:
                stop.set()
                samples = [f.result() for f in futures]
        elapsed = time.monotonic() - start
        totals = [n for n, _, _ in samples]
        check(
            elapsed >= opts.seconds and min(totals) > 0 and timings,
            "incomplete workload",
        )
        check(
            len(cli(uri, "history")[1]["revisions"]) == 1,
            "unexpected final revision count",
        )
        verify(opts, db, totals)
        hist = sum((h for _, h, _ in samples), Counter())
        return {
            "engine": opts.engine,
            "revision": os.getenv("GITHUB_SHA"),
            "interval_s": opts.interval,
            "platform": platform.platform(),
            "cpus": os.cpu_count(),
            "python": platform.python_version(),
            "version": version,
            "rows": opts.rows,
            "workers": opts.workers,
            "started_utc": started,
            "duration_s": round(elapsed, 3),
            "migrations": len(timings),
            "verified_rollbacks": len(timings),
            "writes": sum(totals),
            "reads": sum(totals),
            "pairs_per_s": round(sum(totals) / elapsed, 2),
            "mismatched_rows": 0,
            "client_busy_retries": sum(b for _, _, b in samples),
            "pair_p99_upper_ms": percentile(hist, 0.99),
            "apply_median_ms": statistics.median(timings),
            "apply_max_ms": max(timings),
            "apply_ms": timings,
            "pairs_by_worker": totals,
            "latency_buckets": dict(sorted(hist.items())),
        }
    finally:
        if opts.engine != "mongo":
            db.close()


if __name__ == "__main__":
    p = argparse.ArgumentParser()
    p.add_argument("engine", choices=["postgres", "mysql", "mongo", "sqlite"])
    p.add_argument("--seconds", type=int, default=14400)
    p.add_argument("--workers", type=int, default=32)
    p.add_argument("--rows", type=int, default=1000000)
    p.add_argument("--interval", type=int, default=60)
    p.add_argument("--output", required=True)
    opts = p.parse_args()
    check(
        opts.rows >= opts.workers > 0 and min(opts.seconds, opts.interval) > 0,
        "invalid settings",
    )
    with tempfile.TemporaryDirectory() as tmp:
        folder = Path(tmp)
        with target(opts.engine, folder) as (uri, factory):
            result = exercise(opts, folder, uri, factory)
        with open(opts.output, "x") as out:
            out.write(json.dumps(result, indent=2) + "\n")
        print(
            "SOAK",
            json.dumps(
                {k: v for k, v in result.items() if not isinstance(v, (list, dict))}
            ),
            flush=True,
        )
