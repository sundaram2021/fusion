"""End-to-end PostgreSQL CLI comparison. Only uses disposable loopback databases."""
import argparse
import csv
import os
from pathlib import Path
import random
import re
import statistics
import subprocess
import tempfile
import time
import uuid
from contextlib import contextmanager

import psycopg2

ROOT = Path(__file__).resolve().parents[1]
TOOLS = ["fusion", "atlas", "flyway", "liquibase"]
BASE = """database: postgresql
metadata: {name: bench}
spec:
  charset: UTF8
  collation: C
  tables:
    - name: orders
      columns:
        - {name: id, type: bigint, primary_key: true}
        - {name: amount, type: integer}
"""
EXPAND = """        - {name: note, type: text, nullable: true}
      indexes:
        - {name: orders_amount, columns: [amount]}
"""
SQL = [
    "CREATE TABLE public.orders (id bigint NOT NULL PRIMARY KEY, amount integer NOT NULL);",
    "ALTER TABLE public.orders ADD COLUMN note text;\nCREATE INDEX orders_amount ON public.orders (amount);",
]


def endpoint():
    user = os.getenv("PGUSER", "postgres")
    port = int(os.getenv("PGPORT", "5432"))
    if not re.fullmatch("[a-zA-Z0-9_]+", user) or not 1 <= port <= 65535:
        raise ValueError("invalid PGUSER or PGPORT")
    return user, port


def url(name):
    user, port = endpoint()
    return f"postgres://{user}@127.0.0.1:{port}/{name}?sslmode=disable"


def connect(name):
    con = psycopg2.connect(url(name), hostaddr="127.0.0.1")
    con.autocommit = True
    return con


@contextmanager
def scratch():
    name = "fusion_bench_" + uuid.uuid4().hex
    admin = connect("postgres")
    try:
        with admin.cursor() as cur:
            cur.execute(f'CREATE DATABASE "{name}" TEMPLATE template0')
            try:
                yield name
            finally:
                cur.execute(f'DROP DATABASE "{name}" WITH (FORCE)')
    finally:
        admin.close()


def run(args, cwd, env):
    start = time.perf_counter_ns()
    result = subprocess.run(args, cwd=cwd, env=env, stdout=subprocess.PIPE,
                            stderr=subprocess.STDOUT, text=True, timeout=300)
    duration = (time.perf_counter_ns() - start) / 1e6
    if result.returncode:
        raise RuntimeError(f"{Path(args[0]).name} failed\n{result.stdout[-2400:]}")
    return round(duration, 3)


def prepare(tool, phase, work, name):
    user, port = endpoint()
    jdbc = f"jdbc:postgresql://127.0.0.1:{port}/{name}?sslmode=disable"
    env = dict(os.environ, ATLAS_NO_UPDATE_NOTIFIER="1", LIQUIBASE_ANALYTICS_ENABLED="false")
    if tool == "fusion":
        (work / "schema.yaml").write_text(BASE + (EXPAND if phase else ""))
        env["FUSION_DB"] = url(name)
        return [str(ROOT / "fusion"), "apply", "-f", "schema.yaml", "--yes"], env
    if tool == "atlas":
        (work / f"{phase+1}_orders.sql").write_text(SQL[phase] + "\n")
        run(["atlas", "migrate", "hash", "--dir", "file://."], work, env)
        return ["atlas", "migrate", "apply", "--url", url(name), "--dir", "file://."], env
    if tool == "flyway":
        (work / f"V{phase+1}__orders.sql").write_text(SQL[phase] + "\n")
        env.update(FLYWAY_URL=jdbc, FLYWAY_USER=user, FLYWAY_PASSWORD=os.getenv("PGPASSWORD", ""))
        return ["flyway", "-locations=filesystem:.",
                "migrate"], env
    changelog = "--liquibase formatted sql\n" + "".join(
        f"\n--changeset fusion:{i+1}\n{sql}\n" for i, sql in enumerate(SQL[:phase+1]))
    (work / "changelog.sql").write_text(changelog)
    env.update(LIQUIBASE_COMMAND_URL=jdbc, LIQUIBASE_COMMAND_USERNAME=user,
               LIQUIBASE_COMMAND_PASSWORD=os.getenv("PGPASSWORD", ""))
    return ["liquibase", "--changelog-file=changelog.sql", "update"], env


def sample(tool, rows):
    with scratch() as name, tempfile.TemporaryDirectory() as folder:
        work = Path(folder)
        db = connect(name)
        try:
            with db.cursor() as cur:
                cmd, env = prepare(tool, 0, work, name)
                create = run(cmd, work, env)
                cur.execute("SELECT count(*) FROM orders")
                if cur.fetchone() != (0,):
                    raise RuntimeError("invalid initial table")
                cur.execute("INSERT INTO orders SELECT i, i %% 10000 FROM generate_series(1,%s) i", (rows,))
                cur.execute("ANALYZE orders")
                cmd, env = prepare(tool, 1, work, name)
                expand = run(cmd, work, env)
                noop = run(cmd, work, env)
                cur.execute("SELECT count(*), count(note), count(*) FILTER (WHERE amount <> id % 10000), sum(id) FROM orders")
                if cur.fetchone() != (rows, 0, 0, rows * (rows+1)//2):
                    raise RuntimeError("data verification failed")
                cur.execute("""SELECT i.indisvalid, pg_get_indexdef(i.indexrelid,1,true)
                               FROM pg_index i WHERE indexrelid='public.orders_amount'::regclass
                               AND indrelid='public.orders'::regclass""")
                if cur.fetchone() != (True, "amount"):
                    raise RuntimeError("invalid index")
                return create, expand, noop
        finally:
            db.close()


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--runs", type=int, default=5)
    parser.add_argument("--rows", type=int, default=1_000_000)
    parser.add_argument("--output", default="comparison.csv")
    args = parser.parse_args()
    if args.runs < 1 or not 1 <= args.rows <= 100_000_000:
        parser.error("positive runs and 1..100M rows required")
    rng = random.Random(42)
    results = {tool: [] for tool in TOOLS}
    with open(args.output, "x", newline="") as f:
        writer = csv.writer(f, lineterminator="\n")
        writer.writerow(["run", "tool", "rows", "create_ms", "expand_ms", "noop_ms"])
        for iteration in range(1, args.runs+1):
            for tool in rng.sample(TOOLS, len(TOOLS)):
                times = sample(tool, args.rows)
                writer.writerow([iteration, tool, args.rows, *times])
                f.flush()
                results[tool].append(times)
                print(iteration, tool, times, flush=True)
    for tool, samples in results.items():
        print(tool, "median ms", *(statistics.median(v) for v in zip(*samples)))
