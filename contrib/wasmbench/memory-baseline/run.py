"""Run the memory baseline and print one table per workload.

    python3 run.py --contracts DIR --binary keeper.test --lib DIR \
        --rust-host rust-host --out DIR [--samples 20] [--padding N]

Every store runs in one process in alternating order, so a change in machine
load reaches all of them. DIR/results.jsonl keeps every sample with the load
average before and after its workload.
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
RUST_PARTS = {
    "Contract": "contract_ns", "JSON": "json_ns", "Get": "get_ns", "Write": "write_ns",
    "Iterate": "iterate_ns", "Query": "query_ns", "API": "api_ns", "Crossings": "crossings",
}


def spread(values: list[float]) -> str:
    """Median with the 10th and 90th percentiles."""
    ordered = sorted(values)
    at = lambda q: ordered[round(q * (len(ordered) - 1))]
    return f"{statistics.median(ordered):.2f} ({at(0.1):.2f} to {at(0.9):.2f})"


def from_rust(sample: dict) -> dict:
    """Convert a rust-host sample to the Go benchmark's form. It has no commit."""
    parts = {name: sample[key] for name, key in RUST_PARTS.items()}
    return {"Block": sample["wall_ns"], "Commit": None, "Parts": parts | {"Outside": 0}}


def table(rows: list[dict]) -> str:
    """One line per store: block and commit untimed, parts from the timed runs."""
    by_variant = {row["variant"]: row["samples"] for row in rows}
    lines = [
        "| Store | Block | Commit | " + " | ".join(PARTS) + " | Crossings |",
        "| --- |" + " ---: |" * (len(PARTS) + 3),
    ]
    for variant, samples in by_variant.items():
        if variant.endswith("+timer"):
            continue
        timed = by_variant.get(variant + "+timer", samples)
        commit = [s["Commit"] / 1e6 for s in samples if s["Commit"] is not None]
        cells = [
            spread([s["Block"] / 1e6 for s in samples]),
            spread(commit) if commit else "none",
            *(f"{statistics.median(s['Parts'][p] for s in timed) / 1e6:.2f}" for p in PARTS),
            str(timed[0]["Parts"]["Crossings"]),
        ]
        lines.append(f"| {variant} | " + " | ".join(cells) + " |")
    return "\n".join(lines)


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("contracts", "binary", "lib", "rust-host", "out"):
        parser.add_argument(f"--{name}", type=Path, required=True)
    parser.add_argument("--samples", type=int, default=20)
    parser.add_argument("--warmups", type=int, default=2)
    parser.add_argument("--padding", type=int, default=0)
    parser.add_argument("--workloads", nargs="+", choices=WORKLOADS, default=WORKLOADS)
    args = parser.parse_args()
    out = args.out.resolve()
    out.mkdir(parents=True, exist_ok=True)

    for workload in args.workloads:
        with tempfile.TemporaryDirectory() as tmp:
            raw, trace = Path(tmp, "go.jsonl"), Path(tmp, "trace")
            env = os.environ | {
                "SAI_SWEEP_ARTIFACTS": str(args.contracts.resolve()),
                "LD_LIBRARY_PATH": str(args.lib.resolve()), "TMPDIR": tmp,
                "MB_WORKLOAD": workload, "MB_OUTPUT": str(raw), "MB_TRACE": str(trace),
                "MB_SAMPLES": str(args.samples), "MB_WARMUPS": str(args.warmups),
                "MB_PADDING": str(args.padding),
            }
            before = os.getloadavg()[0]
            test = subprocess.run(
                [args.binary.resolve(), "-test.run", "^TestMemoryBaseline$", "-test.v",
                 "-test.timeout=30m"],
                cwd=tmp, env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
            )
            (out / f"{workload}.log").write_text(test.stdout)
            if test.returncode or not raw.exists():
                raise SystemExit(f"{workload} failed, see {out / workload}.log\n{test.stdout[-3000:]}")
            rows = [json.loads(line) for line in raw.read_text().splitlines()]
            if workload != "sends" and args.padding == 0:
                replay = json.loads(subprocess.run(
                    [args.rust_host.resolve(), trace / workload, Path(tmp, "cache"),
                     str(args.warmups), str(args.samples)],
                    check=True, stdout=subprocess.PIPE,
                ).stdout)
                rows += [
                    rows[0] | {"variant": v, "lib_sha256": None, "samples": list(map(from_rust, replay[v]))}
                    for v in ("rust-memory", "rust-memory+timer")
                ]
            load = [before, os.getloadavg()[0]]
        with (out / "results.jsonl").open("a") as results:
            for row in rows:
                results.write(json.dumps(row | {"load1": load}) + "\n")
        print(f"\n{workload}: {rows[0]['records']} records, load {load[0]:.1f} to {load[1]:.1f}, "
              f"{args.samples} samples, ms\n\n{table(rows)}", flush=True)


if __name__ == "__main__":
    main()
