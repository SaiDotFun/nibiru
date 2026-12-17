#!/usr/bin/env python3
"""Compare JSONL from two runs of example `cldiff` of crate `cosmwasm-vm`.

Each run uses one compiler on one machine. Two runs agree when every case
has the same record, apart from the fields that name the run.

    cl_diff.py compare singlepass.jsonl cranelift.jsonl
    cl_diff.py stamp --lane c2 --machine homebox --nibiru-commit SHA \
        --binary cldiff-cl run.jsonl
"""

import argparse
import hashlib
import json
from pathlib import Path
import sys

# Fields that name the run, plus `error_text`, which can hold a code offset.
RUN_FIELDS = {"schema", "lane", "machine", "arch", "nibiru_commit", "lib_sha256", "compiler", "error_text"}


def load(path):
    """Keys each record by suite, case, and how often that case came before.

    The edge suite repeats a few calls, so runs pair repeated cases in order.
    """
    records, seen = {}, {}
    for line in Path(path).read_text().splitlines():
        record = json.loads(line)
        case = record["suite"], record["case"]
        seen[case] = seen.get(case, 0) + 1
        records[(*case, seen[case])] = record
    return records


def compare(left, right):
    """Returns one summary row and one row per case that differs."""
    if left.keys() != right.keys():
        only = sorted(left.keys() ^ right.keys())
        raise ValueError(f"the runs hold different cases, first: {only[:5]}")
    first, other = next(iter(left.values())), next(iter(right.values()))
    run = lambda record: {f: record.get(f) for f in ("machine", "arch", "compiler", "lib_sha256")}
    shared = {f: first[f] for f in ("schema", "lane", "nibiru_commit") if f in first}
    shared |= {"left_run": run(first), "right_run": run(other)}
    mismatches = []
    for key, a in left.items():
        b = right[key]
        fields = sorted(f for f in (a.keys() | b.keys()) - RUN_FIELDS if a.get(f) != b.get(f))
        if fields:
            mismatches.append(shared | {
                "kind": "mismatch", "suite": key[0], "case": key[1],
                "left": {f: a.get(f) for f in fields}, "right": {f: b.get(f) for f in fields},
            })
    summary = shared | {
        "kind": "comparison", "suites": sorted({key[0] for key in left}),
        "cases": len(left), "calls": sum(record.get("calls", 1) for record in left.values()),
        "mismatches": len(mismatches),
    }
    return [summary] + mismatches


def stamp(records, metadata):
    for record in records:
        if record["compiler"] != metadata["compiler"]:
            raise ValueError(f"record says {record['compiler']}, the binary is {metadata['compiler']}")
        yield {"schema": "cl/v1", **metadata, **record}


def binary_compiler(path):
    """The runner embeds Cranelift's code generator only when built for it."""
    data = Path(path).read_bytes()
    return hashlib.sha256(data).hexdigest(), "cranelift" if b"cranelift_codegen" in data else "singlepass"


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    commands = parser.add_subparsers(dest="command", required=True)
    cmp_parser = commands.add_parser("compare")
    cmp_parser.add_argument("left")
    cmp_parser.add_argument("right")
    stamp_parser = commands.add_parser("stamp")
    for flag in ("--lane", "--machine", "--nibiru-commit", "--binary"):
        stamp_parser.add_argument(flag, required=True)
    stamp_parser.add_argument("run")
    args = parser.parse_args(argv)

    if args.command == "compare":
        rows = compare(load(args.left), load(args.right))
        for row in rows:
            print(json.dumps(row, sort_keys=True))
        return 1 if rows[0]["mismatches"] else 0
    digest, compiler = binary_compiler(args.binary)
    metadata = {"lane": args.lane, "machine": args.machine, "nibiru_commit": args.nibiru_commit,
                "lib_sha256": digest, "compiler": compiler}
    for record in stamp(load(args.run).values(), metadata):
        print(json.dumps(record, sort_keys=True))
    return 0


if __name__ == "__main__":
    sys.exit(main())
