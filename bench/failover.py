"""Disposable process-level failover drills on Linux. No external database targets."""

import argparse
import json
import os
import shutil
import signal
import socket
import subprocess
import tempfile
import threading
import time
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack, contextmanager
from pathlib import Path

import psycopg2
from stress import ROOT, check, cli, sqlite_recovery


def eventually(probe, timeout=45):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if value := probe():
            return value
        time.sleep(0.04)
    raise TimeoutError(probe.__name__)


def port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


@contextmanager
def node(args, log):
    with log.open("wb") as out:
        p = subprocess.Popen(args, stdout=out, stderr=subprocess.STDOUT)
        try:
            yield p
        finally:
            if p.poll() is None:
                p.send_signal(
                    signal.SIGINT if args[0] == "postgres" else signal.SIGTERM
                )
                try:
                    p.wait(15)
                except subprocess.TimeoutExpired:
                    p.kill()
                    p.wait()


@contextmanager
def migrating(target, args):
    p = subprocess.Popen(
        [ROOT / "fusion", *args, "--json"],
        env=dict(os.environ, FUSION_DB=target),
        text=True,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
    )
    try:
        yield p
    finally:
        if p.poll() is None:
            p.kill()
        p.communicate()


def query(db, sql, args=None):
    with db.cursor() as c:
        c.execute(sql, args)
        return c.fetchone() if c.description else None


def reject_stale(target, args, approval):
    code, _, message = cli(
        target, *args, "--yes", "--expect-plan", approval, allow_failure=True
    )
    check(
        code != 0 and "does not match approval" in message,
        f"expected stale plan rejection, got {message}",
    )


def pg_ready(url):
    try:
        db = psycopg2.connect(url, connect_timeout=2)
        db.autocommit = True
        return db
    except psycopg2.OperationalError:
        return None


class PgTraffic:
    """One monotonic counter per client, with no blind replay after disconnect."""

    def __init__(self, old, new, workers):
        self.old, self.new = old, new
        self.workers = workers
        self.stopping = threading.Event()
        self.failing = threading.Event()
        self.promoted = threading.Event()
        self.ready = threading.Barrier(workers + 1, timeout=30)

    def start(self, stack):
        if not self.workers:
            return
        pool = stack.enter_context(ThreadPoolExecutor(max_workers=self.workers))
        stack.callback(self.promoted.set)
        stack.callback(self.stopping.set)
        self.futures = [pool.submit(self.run, i + 2) for i in range(self.workers)]
        self.ready.wait()
        time.sleep(5)

    def run(self, key):
        sql = "UPDATE entries SET cents=cents+1 WHERE id=%s RETURNING cents"
        conn = pg_ready(self.old)
        check(conn, "writer connection failed")
        before = 0
        try:
            while not self.stopping.is_set():
                try:
                    value = query(conn, sql, (key,))[0]
                except (psycopg2.OperationalError, psycopg2.InterfaceError):
                    if not self.failing.is_set():
                        raise
                    break
                before += 1
                check(value == key + before, "unexpected counter on original writer")
                if before == 1:
                    self.ready.wait()
        finally:
            conn.close()
        check(
            self.promoted.wait(30) and not self.stopping.is_set(),
            "promotion unavailable",
        )
        conn = eventually(lambda: pg_ready(self.new), timeout=15)
        try:
            observed = query(conn, "SELECT cents FROM entries WHERE id=%s", (key,))[0]
            # Exactly one request may have been executing at disconnect. Count
            # its outcome from the replacement instead of issuing it again.
            in_flight = observed - key - before
            check(in_flight in (0, 1), "lost acknowledgment or duplicated write")
            after = 0
            while not self.stopping.is_set():
                value = query(conn, sql, (key,))[0]
                after += 1
                check(
                    value == observed + after, "unexpected counter on promoted writer"
                )
            check(before > 0 and after > 0, "missing traffic on one side of failover")
            return before, in_flight, after
        finally:
            conn.close()

    def finish(self, db):
        if not self.workers:
            return {}
        time.sleep(5)
        self.stopping.set()
        samples = [future.result() for future in self.futures]
        expected = [(i + 2, sum(counts)) for i, counts in enumerate(samples)]
        with db.cursor() as cursor:
            cursor.execute(
                "SELECT id,cents-id FROM entries WHERE cents<>id ORDER BY id"
            )
            check(cursor.fetchall() == expected, "incorrect counter set after failover")
        return {
            "writers": self.workers,
            "acknowledged_before": sum(x[0] for x in samples),
            "in_flight_committed": sum(x[1] for x in samples),
            "acknowledged_after": sum(x[2] for x in samples),
            "mismatches": 0,
        }


def postgres_loaded(work, rows):
    return postgres(work, rows, workers=64)


def postgres(work, rows, workers=0):
    first, second = work / "first", work / "second"
    a, b = port(), port()
    subprocess.run(
        [
            "initdb",
            "-U",
            "postgres",
            "-A",
            "trust",
            "-D",
            first,
            "-E",
            "UTF8",
            "--locale=C",
        ],
        stdout=subprocess.DEVNULL,
        check=True,
    )
    # Both copies start from the same cleanly shut down initdb snapshot.
    shutil.copytree(first, second)
    (second / "standby.signal").touch()
    with (second / "postgresql.auto.conf").open("a") as f:
        f.write(
            f"primary_conninfo='host=127.0.0.1 port={a} user=postgres application_name=fusion_replica'\n"
        )

    def pg(folder, number):
        return [
            "postgres",
            "-D",
            folder,
            "-h",
            "127.0.0.1",
            "-p",
            str(number),
            "-c",
            "unix_socket_directories=",
            "-c",
            "wal_keep_size=512MB",
            "-c",
            "wal_retrieve_retry_interval=200ms",
            "-c",
            "max_connections=120",
        ]

    old, new = [
        f"postgres://postgres@127.0.0.1:{p}/postgres?sslmode=disable" for p in (a, b)
    ]
    base = ROOT / "examples/ledger.yaml"
    change = ROOT / "examples/ledger-index.yaml"
    flags = ["--online", "-f", change]
    primary = pg(first, a) + [
        "-c",
        "synchronous_standby_names=fusion_replica",
        "-c",
        "synchronous_commit=remote_apply",
    ]
    with (
        node(primary, work / "primary.log"),
        node(pg(second, b), work / "replica.log"),
        ExitStack() as stack,
    ):
        src = eventually(lambda: pg_ready(old))
        dst = eventually(lambda: pg_ready(new))
        eventually(
            lambda: query(
                src,
                "SELECT 1 FROM pg_stat_replication WHERE state='streaming' AND sync_state='sync'",
            )
        )
        check(query(dst, "SELECT pg_is_in_recovery()")[0], "expected standby")
        cli(old, "apply", "-f", base, "--yes")
        query(src, "INSERT INTO accounts VALUES(1)")
        query(
            src,
            "INSERT INTO entries SELECT i,1,i FROM generate_series(1,%s) i",
            (rows,),
        )
        eventually(lambda: query(dst, "SELECT count(*) FROM entries")[0] == rows)
        code, _, message = cli(new, "apply", "-f", base, "--yes", allow_failure=True)
        check(
            code != 0 and "read-only" in message,
            "expected a read-only standby rejection",
        )
        initial = cli(old, "plan", *flags, "--check")[1]["plan_id"]
        traffic = PgTraffic(old, new, workers)
        traffic.start(stack)
        # Hold an uncommitted writer. The first CONCURRENTLY phase commits an
        # invalid catalog entry before waiting for older writers to finish.
        query(src, "BEGIN")
        query(src, "UPDATE entries SET cents=0 WHERE id=1")
        invalid = """SELECT c.relname FROM pg_index i JOIN pg_class c ON c.oid=i.indexrelid
                     WHERE c.relname LIKE 'fusion_build_%' AND NOT indisvalid"""
        with migrating(
            old, ["apply", *flags, "--yes", "--expect-plan", initial]
        ) as proc:
            stage = eventually(lambda: query(dst, invalid), timeout=12)[0]
            check(proc.poll() is None, "missing in-flight migration")
            traffic.failing.set()
            start = time.monotonic()
            subprocess.run(
                ["pg_ctl", "-D", first, "-m", "immediate", "-w", "stop"],
                check=True,
                stdout=subprocess.DEVNULL,
            )
            subprocess.run(
                ["pg_ctl", "-D", second, "-w", "promote"],
                check=True,
                stdout=subprocess.DEVNULL,
            )
            eventually(lambda: not query(dst, "SELECT pg_is_in_recovery()")[0])
            promoted = time.monotonic()
            traffic.promoted.set()
            check(proc.wait(15) != 0, "interrupted apply reported success")
        src.close()
        history = cli(new, "history")[1]["revisions"]
        check(
            history[0]["state"] == "pending" and history[0]["staging_index"] == stage,
            "lost staging intent",
        )
        reject_stale(new, ["apply", *flags], initial)
        plan = cli(new, "plan", *flags, "--check")[1]
        check(
            plan["changes"][0]["action"] == "replace invalid staging index",
            "missing rebuild notice",
        )
        cli(new, "apply", *flags, "--yes", "--expect-plan", plan["plan_id"])
        recovered = time.monotonic()
        cli(new, "drift", "-f", change)
        counts = traffic.finish(dst)
        delta = sum(
            counts.get(key, 0)
            for key in (
                "acknowledged_before",
                "in_flight_committed",
                "acknowledged_after",
            )
        )
        check(
            query(dst, "SELECT count(*),sum(cents) FROM entries")
            == (rows, rows * (rows + 1) // 2 + delta),
            "data mismatch",
        )
        check(
            query(
                dst,
                "SELECT indisvalid FROM pg_index WHERE indexrelid='public.entries_account'::regclass",
            )
            == (True,),
            "bad index",
        )
        check(query(dst, invalid) is None, "invalid index remained")
        check(len(cli(new, "history")[1]["revisions"]) == 2, "duplicate revision")
        cli(new, "rollback", "--yes", "--expect-revision", "2")
        cli(new, "drift", "-f", base)
        version = query(dst, "SHOW server_version")[0]
        dst.close()
        return {
            **counts,
            "engine": "postgresql",
            "version": version,
            "nodes": 2,
            "rows": rows,
            "replication": "synchronous remote_apply",
            "promotion_ms": round((promoted - start) * 1000),
            "verified_apply_ms": round((recovered - start) * 1000),
            "stale_rejected": True,
            "rollback": True,
        }


def mysql(work, rows):
    import secrets

    import pymysql

    a, b = port(), port()
    daemon = Path(shutil.which("mysqld")).resolve()

    def command(folder, number, server):
        base = [
            daemon,
            "--no-defaults",
            "--basedir=" + str(daemon.parent.parent),
            "--datadir=" + str(folder),
        ]
        subprocess.run(
            base + ["--initialize-insecure"],
            check=True,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
        )
        return base + [
            "--socket=",
            "--mysqlx=OFF",
            "--bind-address=127.0.0.1",
            f"--port={number}",
            f"--server-id={server}",
            "--gtid-mode=ON",
            "--enforce-gtid-consistency=ON",
            "--log-bin=binlog",
            "--sync-binlog=1",
            "--innodb-flush-log-at-trx-commit=1",
        ]

    def ready(p):
        try:
            return pymysql.connect(
                host="127.0.0.1",
                port=p,
                user="root",
                autocommit=True,
                connect_timeout=2,
            )
        except pymysql.OperationalError:
            return None

    old, new = [f"mysql://root@127.0.0.1:{p}/ledger" for p in (a, b)]
    base = work / "base.yaml"
    change = work / "next.yaml"
    base.write_text("""database: mysql
metadata: {name: ledger}
spec:
  charset: utf8mb4
  collation: utf8mb4_unicode_ci
  tables:
    - name: accounts
      columns:
        - {name: id, type: BIGINT, primary_key: true}
    - name: orders
      columns:
        - {name: id, type: BIGINT, primary_key: true}
        - {name: cents, type: INT}
""")
    change.write_text(
        base.read_text().replace(
            "    - name: orders",
            "        - {name: note, type: INT, nullable: true}\n    - name: orders",
        )
        + "      indexes:\n        - {name: by_cents, columns: [cents]}\n"
    )
    flags = ["--online", "-f", change]
    with (
        node(command(work / "first", a, 1), work / "source.log") as source,
        node(command(work / "second", b, 2), work / "replica.log"),
    ):
        src = eventually(lambda: ready(a))
        dst = eventually(lambda: ready(b))
        password = secrets.token_hex(16)
        query(src, "CREATE USER 'repl'@'127.0.0.1' IDENTIFIED BY %s", (password,))
        query(src, "GRANT REPLICATION SLAVE ON *.* TO 'repl'@'127.0.0.1'")
        query(
            dst,
            "CHANGE REPLICATION SOURCE TO SOURCE_HOST='127.0.0.1',SOURCE_PORT=%s,SOURCE_USER='repl',SOURCE_PASSWORD=%s,SOURCE_AUTO_POSITION=1,GET_SOURCE_PUBLIC_KEY=1",
            (a, password),
        )
        query(dst, "SET GLOBAL read_only=ON")
        query(dst, "START REPLICA")
        query(src, "CREATE DATABASE ledger")
        cli(old, "apply", "-f", base, "--yes")
        query(src, "SET SESSION cte_max_recursion_depth=%s", (rows + 1,))
        query(
            src,
            """INSERT INTO ledger.orders WITH RECURSIVE s(i) AS
                   (SELECT 1 UNION ALL SELECT i+1 FROM s WHERE i<%s) SELECT i,i FROM s""",
            (rows,),
        )

        def sync():
            gtid = query(src, "SELECT @@GLOBAL.gtid_executed")[0]
            check(
                query(dst, "SELECT WAIT_FOR_EXECUTED_GTID_SET(%s,60)", (gtid,)) == (0,),
                "replica not caught up",
            )

        sync()
        code, _, message = cli(new, "apply", "-f", base, "--yes", allow_failure=True)
        check(
            code != 0 and "read-only" in message, "read-only MySQL node accepted apply"
        )
        plan = cli(old, "plan", "--check", *flags)[1]["plan_id"]
        locker = ready(a)
        query(locker, "LOCK TABLES ledger.orders READ")
        with migrating(old, ["apply", *flags, "--yes", "--expect-plan", plan]) as proc:
            eventually(
                lambda: query(
                    src,
                    """SELECT 1 FROM information_schema.processlist
                           WHERE STATE LIKE 'Waiting for table metadata lock%' AND INFO LIKE 'ALTER TABLE%'""",
                ),
                timeout=5,
            )
            sync()
            check(
                query(
                    dst,
                    "SELECT phase FROM ledger._fusion_mysql_revisions ORDER BY id DESC LIMIT 1",
                )
                == ("applying",),
                "missing intent",
            )
            check(
                query(
                    dst,
                    "SELECT COUNT(*) FROM information_schema.COLUMNS WHERE TABLE_SCHEMA='ledger' AND TABLE_NAME='accounts' AND COLUMN_NAME='note'",
                )
                == (1,),
                "first change missing",
            )
            check(proc.poll() is None, "missing blocked ALTER")
            start = time.monotonic()
            source.kill()
            source.wait(timeout=10)
            query(dst, "STOP REPLICA")
            query(dst, "SET GLOBAL read_only=OFF")
            promoted = time.monotonic()
            check(proc.wait(15) != 0, "interrupted MySQL apply reported success")
        src.close()
        locker.close()
        reject_stale(new, ["apply", *flags], plan)
        fresh = cli(new, "plan", *flags, "--check")[1]
        check(
            len(fresh["changes"]) == 1
            and fresh["changes"][0]["action"] == "create index",
            "incorrect resume",
        )
        cli(new, "apply", *flags, "--yes", "--expect-plan", fresh["plan_id"])
        recovered = time.monotonic()
        cli(new, "drift", "-f", change)
        check(len(cli(new, "history")[1]["revisions"]) == 2, "duplicate revision")
        cli(new, "rollback", "--yes", "--expect-revision", "2")
        cli(new, "drift", "-f", base)
        check(
            query(dst, "SELECT COUNT(*),SUM(cents) FROM ledger.orders")
            == (rows, rows * (rows + 1) // 2),
            "data mismatch",
        )
        version = query(dst, "SELECT VERSION()")[0]
        dst.close()
        return {
            "engine": "mysql",
            "version": version,
            "rows": rows,
            "nodes": 2,
            "replication": "GTID async, verified catch-up",
            "promotion_ms": round((promoted - start) * 1000),
            "verified_apply_ms": round((recovered - start) * 1000),
            "stale_rejected": True,
            "read_only_rejected": True,
            "rollback": True,
        }


def mongo(work, rows):

    from pymongo import MongoClient
    from pymongo.errors import PyMongoError

    with ExitStack() as stack:
        procs = {}
        hosts = []
        for i in range(3):
            number = port()
            folder = work / str(i)
            folder.mkdir()
            args = [
                "mongod",
                "--dbpath",
                folder,
                "--port",
                str(number),
                "--bind_ip",
                "127.0.0.1",
                "--nounixsocket",
                "--replSet",
                "fusion_drill",
                "--wiredTigerCacheSizeGB",
                "0.25",
                "--oplogSize",
                "256",
            ]
            procs[number] = stack.enter_context(node(args, work / f"node{i}.log"))
            hosts.append(f"127.0.0.1:{number}")

        def ping(url):
            try:
                with MongoClient(
                    url, directConnection=True, serverSelectionTimeoutMS=600
                ) as c:
                    return c.admin.command("ping")
            except PyMongoError:
                return None

        for host in hosts:
            eventually(lambda host=host: ping(host))
        with MongoClient(hosts[0], directConnection=True) as init:
            init.admin.command(
                "replSetInitiate",
                {
                    "_id": "fusion_drill",
                    "members": [{"_id": i, "host": h} for i, h in enumerate(hosts)],
                    "settings": {"electionTimeoutMillis": 2500},
                },
            )
        uri = "mongodb://" + ",".join(hosts) + "/shop?replicaSet=fusion_drill"
        client = stack.enter_context(
            MongoClient(
                uri,
                w="majority",
                serverSelectionTimeoutMS=20000,
                heartbeatFrequencyMS=500,
            )
        )
        client.admin.command("ping")
        eventually(
            lambda: (
                sum(
                    m["stateStr"] == "SECONDARY"
                    for m in client.admin.command("replSetGetStatus")["members"]
                )
                == 2
            )
        )
        cli(uri, "apply", "-f", ROOT / "examples/mongo-v2.yaml", "--yes")
        coll = client.shop.orders
        for start in range(0, rows, 5000):
            coll.insert_many(
                [
                    {"_id": i, "customer": "test", "reference": str(i)}
                    for i in range(start, min(start + 5000, rows))
                ]
            )
        flags = [
            "backfill",
            "--collection",
            "orders",
            "--from",
            "reference",
            "--to",
            "tracking_code",
            "--batch-size",
            "500",
        ]
        initial = cli(uri, *flags)[1]
        primary = client.primary
        with migrating(
            uri, [*flags, "--yes", "--expect-plan", initial["plan_id"]]
        ) as proc:
            eventually(
                lambda: coll.find_one({"_id": 499, "tracking_code": {"$exists": True}})
            )
            check(proc.poll() is None, "backfill finished before failover")
            start = time.monotonic()
            procs[primary[1]].kill()
            procs[primary[1]].wait(timeout=10)
            eventually(lambda: client.primary and client.primary != primary)
            client.admin.command("ping")
            promoted = time.monotonic()
            code = proc.wait(timeout=90)
        left = coll.count_documents({"tracking_code": {"$exists": False}})
        check(0 <= left < rows, "no replicated progress")
        check(code != 0 or left == 0, "interrupted command falsely succeeded")

        # Respect a surviving lease. Never modify it in the test.
        def free():
            lock = client.shop["_fusion_revisions"].find_one({"_id": "lock"})
            return (
                not lock or lock["expires"] < client.admin.command("hello")["localTime"]
            )

        eventually(free, 150)
        reject_stale(uri, flags, initial["plan_id"])
        fresh = cli(uri, *flags)[1]
        check(fresh["documents"] == left, "resume count mismatch")
        if left:
            done = cli(uri, *flags, "--yes", "--expect-plan", fresh["plan_id"])[1]
            check(done["copied"] == left and done["remaining"] == 0, "resume failed")
        recovered = time.monotonic()
        check(
            coll.count_documents(
                {
                    "$expr": {
                        "$and": [
                            {"$eq": ["$reference", "$tracking_code"]},
                            {"$eq": ["$reference", {"$toString": "$_id"}]},
                        ]
                    }
                }
            )
            == rows,
            "copy mismatch",
        )
        cli(uri, "apply", "-f", ROOT / "examples/mongo-v3.yaml", "--yes")
        cli(uri, "drift", "-f", ROOT / "examples/mongo-v3.yaml")
        cli(uri, "rollback", "--yes", "--expect-revision", "2")
        cli(uri, "drift", "-f", ROOT / "examples/mongo-v2.yaml")
        return {
            "engine": "mongodb",
            "version": client.server_info()["version"],
            "nodes": 3,
            "documents": rows,
            "replication": "replica set, majority writes",
            "promotion_ms": round((promoted - start) * 1000),
            "verified_apply_ms": round((recovered - start) * 1000),
            "initial_exit": code,
            "resumed": left,
            "stale_rejected": True,
            "rollback": True,
        }


def sqlite(work, rows):
    return sqlite_recovery(work, rows, racers=64, crashes=10)


DRILLS = {
    "postgres-loaded": postgres_loaded,
    "postgres": postgres,
    "mysql": mysql,
    "mongo": mongo,
    "sqlite": sqlite,
}


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("engine", choices=sorted(DRILLS))
    parser.add_argument("--rows", type=int, default=1000000)
    parser.add_argument("--runs", type=int, default=1)
    parser.add_argument("--output")
    opts = parser.parse_args()
    check(opts.rows >= 1000 and opts.runs > 0, "use at least 1000 rows and one run")
    results = []
    for _ in range(opts.runs):
        with tempfile.TemporaryDirectory(prefix="fusion-failover-") as tmp:
            work = Path(tmp)
            try:
                result = DRILLS[opts.engine](work, opts.rows)
            except Exception:
                for log in work.glob("*.log"):
                    print(log.name, log.read_text(errors="replace")[-1200:])
                raise
            print(json.dumps(result), flush=True)
            results.append(result)
    if opts.output:
        with open(opts.output, "x") as out:
            out.write(json.dumps(results, indent=2) + "\n")


if __name__ == "__main__":
    main()
