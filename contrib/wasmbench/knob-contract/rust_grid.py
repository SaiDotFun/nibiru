"""Replay the E6 grid one cell at a time using the E5 Rust host."""

import argparse
from datetime import UTC, datetime
from hashlib import file_digest, sha256
import json
import os
from pathlib import Path
import shlex
from statistics import median
import subprocess
import sys


COMPARISON_CAVEATS = [
    "The Go grid loads shipped libwasmvm. The Rust replay uses a different in-tree Wasmer Singlepass compiler revision.",
    "Go measures the keeper sudo call. Rust measures the VM span over E5's B-tree storage.",
]


def bind_traces(go_records, trace_dir):
    manifest = {}
    paths = set()
    for line in (trace_dir / "manifest.jsonl").read_text().splitlines():
        entry = json.loads(line)
        key = entry["go_record_sha256"]
        name = entry["trace"]
        if key in manifest or name in paths or Path(name).name != name:
            raise ValueError(f"duplicate or invalid trace binding {name}")
        manifest[key] = entry
        paths.add(name)

    bound = []
    for line in go_records.read_bytes().splitlines():
        record = json.loads(line)
        if record["experiment"] != "e6" or record["store"] != "pebble":
            raise ValueError("expected committed-state E6 Go records")
        row_sha = sha256(line.strip()).hexdigest()
        entry = manifest.pop(row_sha, None)
        if entry is None:
            raise ValueError(f"no trace binding for Go record {row_sha}")
        trace = trace_dir / entry["trace"]
        with trace.open("rb") as f:
            trace_sha = file_digest(f, "sha256").hexdigest()
        if trace_sha != entry["trace_sha256"]:
            raise ValueError(f"trace digest mismatch for {trace}")
        bound.append((record, trace, row_sha, trace_sha))
    if not bound or manifest:
        raise ValueError("Go records and trace manifest must bind one to one")
    return bound


def sample(binary, trace, cache_dir, n):
    command = [
        str(binary),
        str(trace),
        str(trace.parent / "wasm"),
        str(cache_dir),
        "--stream",
    ]
    with subprocess.Popen(
        command, text=True, stdin=subprocess.PIPE, stdout=subprocess.PIPE
    ) as process:
        if process.stdout.readline().strip() != "REPLAY_READY":
            raise RuntimeError(f"cell {trace.name} did not load")
        values = []
        for _ in range(5 + n):
            process.stdin.write("fair\n")
            process.stdin.flush()
            result = json.loads(process.stdout.readline())
            if result["entry_ns"] != {"sudo": result["total_ns"]}:
                raise RuntimeError(f"cell {trace.name} expected one sudo call")
            values.append(result["total_ns"] / 1e6)
        process.stdin.close()
        if process.wait():
            raise RuntimeError(f"cell {trace.name} failed the replay gate")
        return values[5:]


def replay(bound, binary, cache_dir, replay_commit, command):
    with binary.open("rb") as f:
        replay_sha = file_digest(f, "sha256").hexdigest()
    governor = (
        Path("/sys/devices/system/cpu/cpu0/cpufreq/scaling_governor")
        .read_text()
        .strip()
    )
    for record, trace, row_sha, trace_sha in bound:
        at = datetime.now(UTC).isoformat()
        load1 = os.getloadavg()[0]
        samples = sample(binary, trace, cache_dir, record["n"])
        result = dict(record)
        result.pop("sdk_gas")
        result.update(
            commits={**record["commits"], "rust_replay": replay_commit},
            artifacts={**record["artifacts"], "rust-replay": replay_sha},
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
            go_record_sha256=row_sha,
            trace_sha256=trace_sha,
            comparison_caveats=COMPARISON_CAVEATS,
        )
        yield result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("go_records", type=Path)
    parser.add_argument("trace_dir", type=Path)
    parser.add_argument("replay_bin", type=Path)
    parser.add_argument("cache_dir", type=Path)
    parser.add_argument("replay_commit")
    args = parser.parse_args()
    bound = bind_traces(args.go_records, args.trace_dir)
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
    for record in replay(
        bound, args.replay_bin, args.cache_dir, args.replay_commit, command
    ):
        print(json.dumps(dict(record, provisional=True)), flush=True)


if __name__ == "__main__":
    main()
