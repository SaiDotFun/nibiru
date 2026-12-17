"""Replay the E6 grid one cell at a time using the E5 Rust host."""

import argparse
from datetime import UTC, datetime
from hashlib import file_digest
import json
import os
from pathlib import Path
import shlex
from statistics import median
import subprocess
import sys


def sample(binary, run_dir, cache_dir, index, n):
    command = [
        str(binary),
        str(run_dir / f"{index:03d}.jsonl"),
        str(run_dir / "wasm"),
        str(cache_dir),
        "--stream",
    ]
    with subprocess.Popen(
        command, text=True, stdin=subprocess.PIPE, stdout=subprocess.PIPE
    ) as process:
        if process.stdout.readline().strip() != "REPLAY_READY":
            raise RuntimeError(f"cell {index} did not load")
        values = []
        for _ in range(5 + n):
            process.stdin.write("fair\n")
            process.stdin.flush()
            result = json.loads(process.stdout.readline())
            if result["entry_ns"] != {"sudo": result["total_ns"]}:
                raise RuntimeError(f"cell {index} expected one sudo call")
            values.append(result["total_ns"] / 1e6)
        process.stdin.close()
        if process.wait():
            raise RuntimeError(f"cell {index} failed the replay gate")
        return values[5:]


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("go_records", type=Path)
    parser.add_argument("trace_dir", type=Path)
    parser.add_argument("replay_bin", type=Path)
    parser.add_argument("cache_dir", type=Path)
    parser.add_argument("replay_commit")
    args = parser.parse_args()
    with args.go_records.open() as f:
        records = [json.loads(line) for line in f]
    if not records or any(
        r["experiment"] != "e6" or r["store"] != "pebble" for r in records
    ):
        parser.error("expected committed-state E6 Go records in trace order")
    with args.replay_bin.open("rb") as f:
        replay_sha = file_digest(f, "sha256").hexdigest()
    governor = (
        Path("/sys/devices/system/cpu/cpu0/cpufreq/scaling_governor")
        .read_text()
        .strip()
    )
    command = shlex.join(
        [
            "flock",
            "/tmp/boundary-bench-timing.lock",
            "taskset",
            "-c",
            "0,2,4,6",
            "env",
            "GOMAXPROCS=4",
            "python3",
            *sys.argv,
        ]
    )
    for i, record in enumerate(records):
        at = datetime.now(UTC).isoformat()
        load1 = os.getloadavg()[0]
        n = record["n"]
        samples = sample(args.replay_bin, args.trace_dir, args.cache_dir, i, n)
        record.pop("sdk_gas")
        record["commits"]["rust_replay"] = args.replay_commit
        record["artifacts"]["rust-replay"] = replay_sha
        record.update(
            variant="rust-fair-" + record["variant"].removeprefix("go-"),
            store="rust-btree-fair",
            metric="vm_wall_ms",
            governor=governor,
            command=command,
            at=at,
            load1=load1,
            samples=samples,
            min=min(samples),
            median=median(samples),
            max=max(samples),
        )
        print(json.dumps(record), flush=True)


if __name__ == "__main__":
    main()
