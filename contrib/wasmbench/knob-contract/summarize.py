"""Summarize E6 wall-time records using paired samples."""

import argparse
import json
from collections import defaultdict
from pathlib import Path
from statistics import median


def paired_delta(a, b):
    return median(x - y for x, y in zip(a["samples"], b["samples"], strict=True))


def threshold(points, share):
    """Return the first upward threshold crossing on the measured curve."""
    for (x0, y0), (x1, y1) in zip(points, points[1:]):
        if y0 <= share <= y1 and y1 > y0:
            return x0 + (x1 - x0) * (share - y0) / (y1 - y0)
    return None


def density(rows):
    by_size = defaultdict(lambda: defaultdict(list))
    for row in rows:
        by_size[row["seed_value_bytes"]][row.get("target_compute_us", 0)].append(row)
    print(
        "Value B | Compute ms | 5% crossings/ms | 20% crossings/ms | 50% crossings/ms"
    )
    for size, groups in sorted(by_size.items()):
        zero = next(row for row in groups[0] if row["storage_crossings"] == 0)
        for target, group in sorted(groups.items()):
            if target == 0:
                continue
            group = sorted(group, key=lambda row: row["storage_crossings"])
            baseline = group[0]
            compute = baseline["median"] - zero["median"]
            if compute <= 0:
                raise ValueError(
                    f"compute floor exceeded target at {size} B, {target} µs"
                )
            points = [
                (
                    row["storage_crossings"] / compute,
                    paired_delta(row, baseline) / row["median"],
                )
                for row in group
            ]
            crossings = [threshold(points, p) for p in (0.05, 0.20, 0.50)]
            counts = " | ".join(
                "outside grid" if x is None else f"{x:.1f}" for x in crossings
            )
            print(f"{size} | {compute:.4f} | {counts}")


def comparisons(rows):
    existence = {
        (r["variant"], r["seed_value_bytes"]): r
        for r in rows
        if r["workload"] == "existence"
    }
    read1 = existence["go-read", 1]
    print(
        "\nValue B | Get-backed has µs/check | Read value-size sensitivity vs 1 B µs/read | Has minus same-size read µs/check"
    )
    for size in (32, 1024, 16384):
        has = existence["go-has", size]
        n = has["storage_crossings"]
        read_same = existence["go-read", size]
        print(
            f"{size} | {1000 * has['median'] / n:.3f} | "
            f"{1000 * paired_delta(read_same, read1) / n:.3f} | "
            f"{1000 * paired_delta(has, read_same) / n:.3f}"
        )

    scans = {
        (r["variant"], r["seed_value_bytes"], r["knobs"].get("steps", 0)): r
        for r in rows
        if r["workload"] == "range"
    }
    print(
        "\nValue B | Steps/range | Full scan µs/step | Key-only µs/step | "
        "Key-only savings µs/step | Ideal batch-8 ceiling µs/range"
    )
    for _, size, steps in sorted(
        key for key in scans if key[0] == "go-next" and key[2] > 0
    ):
        full = scans["go-next", size, steps]
        keys = scans["go-next-key", size, steps]
        ranges = full["knobs"]["ranges"]
        full_step = (
            1000
            * (full["median"] - scans["go-next", size, 0]["median"])
            / (ranges * steps)
        )
        key_step = (
            1000
            * (keys["median"] - scans["go-next-key", size, 0]["median"])
            / (ranges * steps)
        )
        savings = full_step - key_step
        eliminated = steps - (steps + 7) // 8
        print(
            f"{size} | {steps} | {full_step:.3f} | {key_step:.3f} | "
            f"{savings:.3f} | {max(0.0, full_step) * eliminated:.3f}"
        )


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("records", type=Path)
    parser.add_argument("--store", default="pebble")
    args = parser.parse_args()
    with args.records.open() as f:
        rows = [json.loads(line) for line in f]
    go = [
        r for r in rows if r["store"] == args.store and r["variant"].startswith("go-")
    ]
    if not go:
        parser.error(f"no Go records for store {args.store}")
    density([r for r in go if r["workload"] == "density"])
    comparisons(go)


if __name__ == "__main__":
    main()
