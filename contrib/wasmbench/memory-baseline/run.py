"""Run the memory baseline and print one table per workload.

    python3 run.py --contracts DIR --binary keeper.test --lib DIR \
        --rust-host rust-host --out DIR [--samples 15] [--padding N]

Each round runs every store once, and the next round reverses the order, so a
change in machine load reaches all of them. DIR/results.jsonl keeps every
sample with the load average before and after its workload.
"""

import argparse
import json
import os
import statistics
import subprocess
import tempfile
from pathlib import Path

WORKLOADS = ("w1", "w2", "w3", "sends")
PARTS = ("Contract", "JSON", "Get", "Write", "Iterate", "Query", "API", "Outside")
# What each step removes, as the difference between two rows.
STEPS = (
    ("Disk", "iavl-pebble", "iavl-memory"),
    ("Tree and hashing", "iavl-memory", "memory"),
    ("Go around the Wasm calls", "memory", "rust-memory"),
)


def spread(values: list[float]) -> str:
    """Median with the full range."""
    return f"{statistics.median(values):.1f} ({min(values):.1f} to {max(values):.1f})"


def totals(samples: list[dict], phase: str, clock: str) -> list[float]:
    """Milliseconds of a phase, or nothing for the Rust host's commit."""
    return [s[phase][clock] / 1e6 for s in samples if s.get(phase)]


def table(rows: list[dict]) -> str:
    """Block and commit from the untimed runs of each store."""
    lines = ["| Store | Block | Block CPU | Commit | Commit CPU |", "| --- | ---: | ---: | ---: | ---: |"]
    for row in rows:
        if row["variant"].endswith("+timer"):
            continue
        cells = [totals(row["samples"], p, c) for p in ("Block", "Commit") for c in ("Wall", "CPU")]
        lines.append(f"| {row['variant']} | " + " | ".join(spread(c) if c else "none" for c in cells) + " |")
    return "\n".join(lines)


def parts_table(rows: list[dict]) -> str:
    """Median time per part from the runs with part timers."""
    lines = ["| Store | " + " | ".join(PARTS) + " | Crossings |", "| --- |" + " ---: |" * (len(PARTS) + 1)]
    for row in rows:
        name, timed = row["variant"].removesuffix("+timer"), row["variant"].endswith("+timer")
        if timed:
            parts = [s["Parts"] for s in row["samples"]]
            cells = [f"{statistics.median(p.get(n, 0) for p in parts) / 1e6:.1f}" for n in PARTS]
            lines.append(f"| {name} | " + " | ".join([*cells, str(parts[0]["Crossings"])]) + " |")
    return "\n".join(lines) if len(lines) > 2 else ""


def steps_table(rows: list[dict]) -> str:
    """Block plus commit that each step removes, paired within a round.

    Runs of one round are close in time, so pairing cancels much of the load.
    """
    by_variant = {row["variant"]: row["samples"] for row in rows}
    lines = ["| Step removes | Wall | CPU |", "| --- | ---: | ---: |"]

    def whole(sample: dict, clock: str) -> float:
        return sum(sample[p][clock] / 1e6 for p in ("Block", "Commit") if sample.get(p))

    for name, slow, fast in STEPS:
        if slow in by_variant and fast in by_variant:
            pairs = list(zip(by_variant[slow], by_variant[fast], strict=True))
            cells = [spread([whole(a, c) - whole(b, c) for a, b in pairs]) for c in ("Wall", "CPU")]
            lines.append(f"| {name} | " + " | ".join(cells) + " |")
    return "\n".join(lines)


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("contracts", "binary", "lib", "rust-host", "out"):
        parser.add_argument(f"--{name}", type=Path, required=True)
    parser.add_argument("--samples", type=int, default=15)
    parser.add_argument("--warmups", type=int, default=1)
    parser.add_argument("--padding", type=int, default=0, help="extra Sai records in the state")
    parser.add_argument("--workloads", nargs="+", choices=WORKLOADS, default=WORKLOADS)
    args = parser.parse_args()
    out = args.out.resolve()
    out.mkdir(parents=True, exist_ok=True)

    for workload in args.workloads:
        with tempfile.TemporaryDirectory() as tmp:
            raw = Path(tmp, "samples.jsonl")
            env = os.environ | {
                "SAI_SWEEP_ARTIFACTS": str(args.contracts.resolve()),
                "LD_LIBRARY_PATH": str(args.lib.resolve()), "TMPDIR": tmp,
                "MB_WORKLOAD": workload, "MB_OUTPUT": str(raw),
                "MB_SAMPLES": str(args.samples), "MB_WARMUPS": str(args.warmups),
                "MB_PADDING": str(args.padding),
            }
            if args.padding == 0:  # a trace copies the whole contract state per call
                env["MB_RUST_HOST"] = str(args.rust_host.resolve())
            load = [os.getloadavg()[0]]
            test = subprocess.run(
                [args.binary.resolve(), "-test.run", "^TestMemoryBaseline$", "-test.v", "-test.timeout=30m",
                 f"-test.cpuprofile={out / workload}.prof"],
                cwd=tmp, env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
            )
            load.append(os.getloadavg()[0])
            (out / f"{workload}.log").write_text(test.stdout)
            if test.returncode or not raw.exists():
                raise SystemExit(f"{workload} failed, see {out / workload}.log\n{test.stdout[-3000:]}")
            rows = [json.loads(line) for line in raw.read_text().splitlines()]
        with (out / "results.jsonl").open("a") as results:
            for row in rows:
                results.write(json.dumps(row | {"load1": load}) + "\n")
        print(f"\n### {workload}\n\n{rows[0]['records']} records, {args.samples} samples, "
              f"load {load[0]:.0f} to {load[1]:.0f}, milliseconds.\n", flush=True)
        for text in (table(rows), steps_table(rows), parts_table(rows)):
            if text:
                print(text + "\n", flush=True)


if __name__ == "__main__":
    main()
