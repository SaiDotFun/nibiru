"""Run E4 from a prebuilt Homebox keeper test binary."""

import argparse
import fcntl
import json
import os
from pathlib import Path
import random
import re
import shlex
import statistics
import subprocess
import sys
import tempfile
import time


K = (0, 1, 2, 4, 8, 16)
BLOCK_LENGTHS = (2, 6)
RESAMPLES = 4_000
SEED = 42


def wait_for_quiet(loadavg, timeout):
    deadline = time.monotonic() + timeout
    while True:
        load1 = float(loadavg.read_text().split()[0])
        remaining = deadline - time.monotonic()
        if load1 < 2 or remaining <= 0:
            return load1
        time.sleep(min(5, remaining))


def bootstrap_ns(series, count):
    """Fit OLS across K medians after resampling shared blocks of rounds."""
    n = len(series[0])
    intervals = {}
    for length in BLOCK_LENGTHS:
        rng = random.Random(SEED)
        slopes = []
        for _ in range(RESAMPLES):
            blocks = rng.choices(range(0, n, length), k=n // length)
            rounds = [i for start in blocks for i in range(start, start + length)]
            medians = [statistics.median(values[i] for i in rounds) for values in series]
            slopes.append(statistics.linear_regression(K, medians).slope * 1e6 / count)
        quantiles = statistics.quantiles(slopes, n=40, method="inclusive")
        intervals[str(length)] = [quantiles[0], quantiles[-1]]
    return intervals


def annotate(records, log, provisional):
    counts = re.findall(r"dose counts operations=(\d+) nonempty_values=(\d+)", log)
    if len(counts) != 1 or not all(map(int, counts[0])):
        raise ValueError("expected one positive E4 dose count from the keeper test")
    operations, values = map(int, counts[0])
    arms = {"plain": (0, 0), "dose-zero": (0, 0)}
    for k in K[1:]:
        arms[f"round-trip-k{k}"] = (k, 0)
        arms[f"value-copy-k{k}"] = (0, k)
    metrics = ("wall_ms", "cpu_ms", "sdk_gas", "commit_ms")
    actual = {(r["variant"], r["metric"]) for r in records}
    expected = {(arm, metric) for arm in arms for metric in metrics}
    invalid_samples = any(
        (r["schema"], r["experiment"], r["workload"]) != ("wbb/v1", "e4", "w1")
        or r["n"] != 30 or len(r["samples"]) != 30
        for r in records
    )
    if len(records) != len(expected) or actual != expected or invalid_samples:
        raise ValueError("expected all 48 E4 W1 records with 30 samples each")
    wall = {r["variant"]: r["samples"] for r in records if r["metric"] == "wall_ms"}
    intervals = {
        knob: bootstrap_ns([wall["dose-zero"]] + [wall[f"{knob}-k{k}"] for k in K[1:]], count)
        for knob, count in (("round-trip", operations), ("value-copy", values))
    }
    bootstrap = {
        "block_lengths_rounds": list(BLOCK_LENGTHS),
        "resamples": RESAMPLES,
        "seed": SEED,
        "sampling": (
            "random.Random(seed).choices of consecutive nonoverlapping blocks of paired rounds, "
            "reset seed for each length and knob"
        ),
        "statistic": "OLS slope across per-K wall medians, divided by eligible operations per sweep, in ns",
        "interval": "2.5th and 97.5th percentiles, statistics.quantiles inclusive",
        "intervals_ns": intervals,
    }
    for record in records:
        trips, copies = arms[record["variant"]]
        record.update(
            provisional=provisional,
            k=trips + copies,
            storage_callbacks_per_sweep=operations,
            nonempty_values_per_sweep=values,
            round_trips_added_per_sweep=trips * operations,
            value_copies_added_per_sweep=copies * values,
            bootstrap=bootstrap,
        )


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--out", type=Path, required=True)
    parser.add_argument("--binary", type=Path, required=True)
    parser.add_argument("--artifacts", type=Path, required=True)
    parser.add_argument("--nibiru-commit", required=True)
    parser.add_argument("--sai-perps-commit", required=True)
    args = parser.parse_args()

    out = args.out.resolve()
    binary = args.binary.resolve()
    artifacts = args.artifacts.resolve()
    source = Path(__file__).resolve().parents[2]
    lib = source / "lib/wasmvm/internal/api/libwasmvm.x86_64.so"
    if not binary.is_file() or not os.access(binary, os.X_OK):
        parser.error(f"prebuilt keeper test is missing or non-executable: {binary}")
    if not artifacts.is_dir() or not lib.is_file():
        parser.error(f"expected Wasm artifacts at {artifacts} and libwasmvm at {lib}")

    with tempfile.TemporaryDirectory(prefix=".e4-", dir=out.parent) as tmp:
        staged = Path(tmp) / out.name
        log = out.with_suffix(".run.log")
        command = [
            "taskset", "-c", "0,2,4,6", "env", "GOMAXPROCS=4", f"TMPDIR={tmp}",
            f"LD_LIBRARY_PATH={lib.parent}", f"SAI_SWEEP_ARTIFACTS={artifacts}",
            f"WBB_LIBWASMVM={lib}", f"WBB_NIBIRU_COMMIT={args.nibiru_commit}",
            f"WBB_SAI_PERPS_COMMIT={args.sai_perps_commit}", f"WBB_OUTPUT={staged}",
            str(binary), "-test.run", "^TestSaiSweepDose$", "-test.count=1",
            "-test.timeout=30m", "-test.v",
        ]
        env = {**os.environ, "WBB_COMMAND": shlex.join(command)}
        with Path("/tmp/boundary-bench-timing.lock").open("a") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX)
            start_load1 = wait_for_quiet(Path("/proc/loadavg"), 600)
            provisional = start_load1 >= 2
            if provisional:
                print(
                    "Homebox load stayed at or above 2 for 10 minutes. Recording a provisional run.",
                    file=sys.stderr,
                )
            with log.open("w") as output:
                subprocess.run(command, env=env, stdout=output, stderr=subprocess.STDOUT, check=True)
            records = [json.loads(line) for line in staged.read_text().splitlines()]
            annotate(records, log.read_text(), provisional)
            with staged.open("w") as output:
                for record in records:
                    record["start_load1"] = start_load1
                    output.write(json.dumps(record, separators=(",", ":")) + "\n")
            staged.replace(out)


if __name__ == "__main__":
    main()
