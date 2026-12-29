"""CLI stress and recovery checks for disposable PostgreSQL and SQLite databases."""
import argparse
from concurrent.futures import ThreadPoolExecutor
import json
import math
import os
from pathlib import Path
import sqlite3
import subprocess
import tempfile
import threading
import time

from compare import BASE, ROOT, connect, scratch, url


def check(condition, message):
    if not condition:
        raise RuntimeError(message)


def cli(target, *args, allow_failure=False):
    res = subprocess.run([ROOT / "fusion", *args, "--json"], env=dict(os.environ, FUSION_DB=str(target)),
                         text=True, capture_output=True, timeout=150)
    reply = json.loads(res.stdout)
    if res.returncode and not allow_failure:
        raise RuntimeError(f"{args[0]} failed: {res.stderr}")
    return res.returncode, reply, res.stderr


def compete(target, file, racers):
    plan = cli(target, "plan", "--check", "-f", file)[1]["plan_id"]
    gate = threading.Barrier(racers, timeout=30)

    def apply(_):
        gate.wait()
        code, result, message = cli(target, "apply", "-f", file, "--expect-plan", plan, "--yes",
                                    allow_failure=True)
        if code == 0:
            check(result["status"] == "ok", result)
            return "committed"
        if "does not match approval" in message:
            return "stale"
        if "another Fusion migration" in message:
            return "busy"
        raise RuntimeError(message)

    with ThreadPoolExecutor(max_workers=racers) as pool:
        outcomes = list(pool.map(apply, range(racers)))
    check(outcomes.count("committed") == 1, outcomes)
    check(len(cli(target, "history")[1]["revisions"]) == 2, "revision count")
    cli(target, "drift", "-f", file)
    return {k: outcomes.count(k) for k in ("committed", "busy", "stale")}


def sqlite_recovery(work, rows, racers, crashes):
    path = work / "crash.db"
    old, new = ROOT / "examples/shop.yaml", ROOT / "examples/shop-v2.yaml"
    cli(path, "apply", "-f", old, "--yes")
    db = sqlite3.connect(path)
    try:
        db.execute("""WITH RECURSIVE seq(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM seq WHERE n<?)
                      INSERT INTO orders SELECT n,n%10000 FROM seq""", (rows,))
        db.commit()
        before = db.execute("SELECT count(*),sum(total_cents) FROM orders").fetchone()
        for _ in range(crashes):
            # A held read transaction keeps the rollback-journal writer from
            # committing before we observe its write and terminate the CLI.
            db.execute("BEGIN")
            db.execute("SELECT id FROM orders LIMIT 1").fetchone()
            proc = subprocess.Popen([ROOT / "fusion", "apply", "-f", new, "--yes", "--db", path],
                                    stdout=subprocess.PIPE, stderr=subprocess.PIPE)
            try:
                end = time.monotonic() + 10
                journal = Path(str(path) + "-journal")
                while not journal.exists() or journal.stat().st_size < 512:
                    check(proc.poll() is None and time.monotonic() < end, "no active transaction")
                    time.sleep(.001)
                time.sleep(.04)
                proc.kill()
                check(proc.wait(timeout=10) == -9, "process exited before kill")
            finally:
                if proc.poll() is None:
                    proc.kill()
                proc.communicate()
                db.rollback()
            cli(path, "drift", "-f", old)
            check(len(cli(path, "history")[1]["revisions"]) == 1, "partial revision")
            check(db.execute("PRAGMA integrity_check").fetchone() == ("ok",), "SQLite integrity")
        outcomes = compete(path, new, racers)
        check(db.execute("SELECT count(*),sum(total_cents) FROM orders").fetchone() == before, "row mismatch")
        cli(path, "rollback", "--yes", "--expect-revision", "2")
        cli(path, "drift", "-f", old)
        return {"rows": rows, "forced_exits": crashes, "contenders": outcomes}
    finally:
        db.close()


def pg_load(work, rows, writers, racers):
    base, new = work / "base.yaml", work / "new.yaml"
    base.write_text(BASE)
    new.write_text(BASE + "      indexes:\n        - {name: orders_amount, columns: [amount]}\n")
    with scratch() as name:
        target = url(name)
        cli(target, "apply", "-f", base, "--yes")
        db = connect(name)
        try:
            with db.cursor() as cur:
                cur.execute("INSERT INTO orders SELECT i,i %% 10000 FROM generate_series(1,%s) i", (rows,))
                cur.execute("ANALYZE orders")
                cur.execute("SELECT sum(amount) FROM orders")
                before = cur.fetchone()[0]
                race = compete(target, new, racers)
                cli(target, "rollback", "--yes")
                results = {"rows": rows, "writers": writers, "contenders": race}
                for mode in ("transactional", "online"):
                    flags = ["--online"] if mode == "online" else []
                    plan = cli(target, "plan", "--check", "-f", new, *flags)[1]["plan_id"]
                    gate = threading.Barrier(writers + 1, timeout=45)
                    stop = threading.Event()

                    def worker(i):
                        con = connect(name)
                        samples = []
                        try:
                            with con.cursor() as cursor:
                                cursor.execute("SET statement_timeout='60s'")
                                gate.wait()
                                while not stop.is_set():
                                    start = time.perf_counter_ns()
                                    cursor.execute("UPDATE orders SET amount=amount+1 WHERE id=%s",
                                                   (1 + i + writers * (len(samples) % (rows // writers)),))
                                    check(cursor.rowcount == 1, "missing order")
                                    samples.append((start, time.perf_counter_ns()))
                            return samples
                        finally:
                            con.close()

                    with ThreadPoolExecutor(max_workers=writers) as pool:
                        futures = [pool.submit(worker, i) for i in range(writers)]
                        try:
                            gate.wait()
                            time.sleep(.5)
                            start = time.perf_counter_ns()
                            cli(target, "apply", "-f", new, "--yes", "--expect-plan", plan, *flags)
                            end = time.perf_counter_ns()
                        finally:
                            stop.set()
                        samples = [pair for future in futures for pair in future.result()]
                    # Include requests outstanding at either boundary, including
                    # blocked requests that complete just after apply returns.
                    durations = sorted((b-a)/1e6 for a,b in samples if a <= end and b >= start)
                    done = sorted(b for _,b in samples if start <= b <= end)
                    check(durations, "no concurrent writes")
                    points = [start, *done, end]
                    cur.execute("SELECT count(*), sum(amount) FROM orders")
                    before += len(samples)
                    check(cur.fetchone() == (rows, before), "write total mismatch")
                    cur.execute("SELECT indisvalid FROM pg_index WHERE indexrelid='public.orders_amount'::regclass")
                    check(cur.fetchone() == (True,), "index invalid")
                    cli(target, "drift", "-f", new)
                    cli(target, "rollback", "--yes")
                    cli(target, "drift", "-f", base)
                    results[mode] = dict(
                        apply_ms=round((end-start)/1e6, 3), completed_during_apply=len(done),
                        writes_checked=len(samples), overlapping_writes=len(durations),
                        max_completion_gap_ms=round(max(b-a for a,b in zip(points, points[1:]))/1e6, 3),
                        **{f"p{p}_ms": round(durations[math.ceil(len(durations)*p/100)-1], 3)
                           for p in (50,95,99,100)})
                return results
        finally:
            db.close()


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--rows", type=int, default=5_000_000)
    parser.add_argument("--writers", type=int, default=64)
    parser.add_argument("--racers", type=int, default=64)
    parser.add_argument("--crashes", type=int, default=5)
    parser.add_argument("--runs", type=int, default=3)
    parser.add_argument("--output", default="stress.json")
    opts = parser.parse_args()
    check(min(opts.rows, opts.writers, opts.racers, opts.crashes, opts.runs) > 0 and
          opts.writers <= opts.rows, "invalid sizing")
    with tempfile.TemporaryDirectory() as temp:
        folder = Path(temp)
        data = {"sqlite": sqlite_recovery(folder, opts.rows, opts.racers, opts.crashes), "postgres": []}
        print(data["sqlite"], flush=True)
        for _ in range(opts.runs):
            data["postgres"].append(pg_load(folder, opts.rows, opts.writers, opts.racers))
            print(data["postgres"][-1], flush=True)
        with open(opts.output, "x") as out:
            out.write(json.dumps(data, indent=2) + "\n")
