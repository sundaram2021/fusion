"""Validate the four raw endurance artifacts before updating the README."""

import json
import os
import statistics
from pathlib import Path


def render(folder, run):
    lines = [
        "### Four hours of continuous writes",
        "",
        f"[Run {run}](https://github.com/sundaram2021/fusion/actions/runs/{run}) exercised each engine on a separate Linux runner with one million rows or documents. Each worker incremented a value, then read it back. Fusion repeatedly planned, added, verified and rolled back an index while those workers ran.",
        "",
        "| Engine | Workers | Verified writes | p99 write + read¹ | Cycles | Median apply |",
        "| --- | ---: | ---: | ---: | ---: | ---: |",
    ]
    engines = {
        "postgres": ("PostgreSQL", 64),
        "mysql": ("MySQL", 32),
        "mongo": ("MongoDB", 24),
        "sqlite": ("SQLite", 8),
    }
    writes = cycles = busy = 0
    for key, (label, workers) in engines.items():
        name = f"soak-{key}.json"
        r = json.loads((folder / name).read_text())
        if not (
            r["engine"] == key
            and r["duration_s"] >= 14400
            and r["interval_s"] == 60
            and r["revision"] == os.environ["GITHUB_SHA"]
            and r["rows"] == 1000000
            and r["workers"] == workers == len(r["pairs_by_worker"])
            and min(r["pairs_by_worker"]) > 0
            and r["migrations"] == r["verified_rollbacks"] == len(r["apply_ms"]) >= 200
            and r["writes"]
            == r["reads"]
            == sum(r["pairs_by_worker"])
            == sum(r["latency_buckets"].values())
            and r["mismatched_rows"] == 0
        ):
            raise ValueError(f"unverified run for {key}")
        writes += r["writes"]
        cycles += r["migrations"]
        if key == "sqlite":
            busy = r["client_busy_retries"]
        lines.append(
            f"| [{label}](bench/results/{name}) | {workers} | {r['writes']:,} | {r['pair_p99_upper_ms']:,.2f} ms | {r['migrations']} | {statistics.median(r['apply_ms']):,.1f} ms |"
        )
    lines[2:2] = [
        f"**{writes:,} verified writes · {cycles:,} migration and rollback cycles · zero mismatched records**",
        "",
    ]
    lines.extend(
        [
            "",
            f"SQLite clients retried the writer lock {busy:,} times before starting transactions. Latency includes that wait. Each [synthetic workload](bench/README.md#endurance) used a single database instance.",
            "",
            "¹ Each p99 estimate uses the upper edge of the latency bucket containing the 99th percentile.",
        ]
    )
    return "\n".join(lines)


if __name__ == "__main__":
    readme = Path("Readme.md")
    start, end = "<!-- endurance:start -->", "<!-- endurance:end -->"
    original = readme.read_text()
    if original.count(start) != 1 or original.count(end) != 1:
        raise RuntimeError("README boundaries missing")
    block = render(Path("bench/results"), int(os.environ["GITHUB_RUN_ID"]))
    readme.write_text(
        original.split(start)[0]
        + start
        + "\n"
        + block
        + "\n"
        + end
        + original.split(end)[1]
    )
    print(block)
