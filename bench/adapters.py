"""Verify online MySQL DDL and resumable MongoDB backfills on local test servers."""
import argparse
import json
import os
from pathlib import Path
import re
from tempfile import TemporaryDirectory
import time
import uuid

import pymongo
import pymysql

from stress import ROOT, check, cli


def mysql_load(work, rows):
    port = int(os.getenv("MYSQL_PORT", "3306"))
    user = os.getenv("MYSQL_USER", "root")
    check(re.fullmatch("[a-zA-Z_0-9]+", user), "expected simple local user name")
    con = pymysql.connect(host="127.0.0.1", port=port, user=user, autocommit=True)
    name = "fusion_bench_" + uuid.uuid4().hex
    target = f"mysql://{user}@127.0.0.1:{port}/{name}"
    old = ROOT / "cmdControllers/mysql/live.yaml"
    new = work / "products.yaml"
    new.write_text(old.read_text().replace("      indexes:", "        - {name: note, type: TEXT, nullable: true}\n      indexes:") +
                   "        - {name: by_added, columns: [added]}\n")
    try:
        with con.cursor() as cur:
            cur.execute(f"CREATE DATABASE {name}")
            try:
                con.select_db(name)
                cli(target, "apply", "-f", old, "--yes")
                for n in range(0, rows, 5000):
                    cur.executemany("INSERT INTO products (sku,cost) VALUES (%s,%s)",
                                    [(str(i), i % 1000) for i in range(n, min(rows,n+5000))])
                cur.execute("SELECT COUNT(*), SUM(cost), SUM(id) FROM products")
                original = cur.fetchone()
                check(original[0] == rows, original)
                plan = cli(target, "plan", "-f", new, "--online", "--check")[1]
                start = time.perf_counter()
                cli(target, "apply", "-f", new, "--online", "--yes", "--expect-plan", plan["plan_id"])
                elapsed = time.perf_counter() - start
                cli(target, "drift", "-f", new)
                cur.execute("SELECT COUNT(*) FROM products FORCE INDEX(by_added) WHERE note IS NULL")
                check(cur.fetchone() == (rows,), "bad index or note column")
                cli(target, "rollback", "--yes", "--expect-revision", "2")
                cli(target, "drift", "-f", old)
                cur.execute("SELECT COUNT(*), SUM(cost), SUM(id) FROM products")
                check(cur.fetchone() == original, "rollback mismatch")
                return {"rows": rows, "online_apply_ms": round(elapsed*1000, 3), "rollback_verified": True}
            finally:
                cur.execute(f"DROP DATABASE {name}")
    finally:
        con.close()


def mongo_load(rows):
    port = int(os.getenv("MONGO_PORT", "27017"))
    name = "fusion_bench_" + uuid.uuid4().hex
    target = f"mongodb://127.0.0.1:{port}/{name}"
    with pymongo.MongoClient(target, serverSelectionTimeoutMS=5000) as client:
        orders = client[name].orders
        try:
            cli(target, "apply", "-f", ROOT/"examples/mongo-v2.yaml", "--yes")
            for start in range(0, rows, 5000):
                orders.insert_many([{"customer":"test", "reference":str(i)}
                                    for i in range(start, min(rows,start+5000))])
            parts = []
            args = ["backfill","--collection","orders","--from","reference",
                    "--to","tracking_code","--batch-size","1000","--max-batches","100"]
            left = rows
            while left:
                plan = cli(target, *args)[1]
                check(plan["documents"] == left, plan)
                start = time.perf_counter()
                res = cli(target, *args, "--yes", "--expect-plan", plan["plan_id"])[1]
                elapsed = time.perf_counter() - start
                check(res["copied"] == min(left, 100000), res)
                left -= res["copied"]
                check(res["remaining"] == left and res["status"] == ("partial" if left else "ok"), res)
                parts.append({"batches":res["batches"], "copied":res["copied"], "remaining":left,
                              "apply_ms":round(elapsed*1000, 3)})
            check(orders.count_documents({"$expr":{"$eq":["$reference","$tracking_code"]}}) == rows,
                  "incorrect copy")
            check(cli(target, *args)[1]["documents"] == 0, "unfinished backfill")
            cli(target, "apply", "-f", ROOT/"examples/mongo-v3.yaml", "--yes")
            cli(target, "drift", "-f", ROOT/"examples/mongo-v3.yaml")
            return {"documents":rows, "passes":parts, "verified":True}
        finally:
            client.drop_database(name)


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--rows", type=int, default=1_000_000)
    parser.add_argument("--documents", type=int, default=250_000)
    parser.add_argument("--output", default="adapters.json")
    args = parser.parse_args()
    check(min(args.rows, args.documents)>0, "positive sizes required")
    with TemporaryDirectory() as tmp:
        data = {"mysql":mysql_load(Path(tmp), args.rows)}
        print(data, flush=True)
        data["mongodb"] = mongo_load(args.documents)
        print(data["mongodb"], flush=True)
        with open(args.output, "x") as out:
            out.write(json.dumps(data, indent=2)+"\n")
