"""Time a restart that replays the upgrade block during the ABCI handshake."""

import argparse
import json
import os
from pathlib import Path
import re
import time

ANSI = re.compile(r"\x1b\[[0-9;]*m")
HASH = re.compile("[0-9A-F]{64}")
WARMUP = {
    "warming Wasm module cache": "warm_start",
    "Wasm module cache warmup ended early": "warm_early",
    "Wasm module cache warmup finished": "warm_end",
    "could not warm Wasm module": "warm_error",
}


def event(line: str):
    clean = ANSI.sub("", line)
    fields = dict(re.findall(r"(\w+)=([^\s]+)", clean))
    for marker, kind in WARMUP.items():
        if marker in clean:
            counts = {k: int(fields[k]) for k in ("checked", "failed") if k in fields}
            return dict(kind=kind, **counts)
    if fields.get("module") != "consensus":
        return
    if fields.get("event") == "block_committed":
        return dict(
            kind="commit", height=int(fields["height"]),
            boot=fields["boot_id"], root=fields["app_hash"].upper(),
        )
    if "Completed ABCI Handshake - CometBFT and App are synced" in clean:
        # appHeight precedes replay. appHash includes replay.
        return dict(kind="synced", height=int(fields["appHeight"]), root=fields["appHash"].upper())


def watch(log: Path, output: Path):
    stop = output.with_suffix(".end")
    if stop.exists() or log.stat().st_size:
        raise ValueError("need an empty log and no stop file")
    with log.open("rb") as stream, output.open("x", buffering=1) as out:
        prior = time.monotonic_ns()
        print(json.dumps(dict(kind="ready", ns=prior)), file=out)
        observed_size = 0
        while True:
            before = time.monotonic_ns()
            pos = stream.tell()
            size = log.stat().st_size
            if not os.path.samefile(log, stream.fileno()) or size < observed_size:
                raise ValueError("log replaced or truncated")
            observed_size = size
            stopping = stop.exists()
            line = stream.readline()
            if not line.endswith(b"\n"):
                if stopping:
                    return
                stream.seek(pos)
                prior = before
                time.sleep(0.01)
                continue
            row = event(line.decode(errors="replace"))
            if row:
                row.update(previous_ns=prior, ns=time.monotonic_ns(), offset=pos)
                print(json.dumps(row), file=out)


def measure(rows, blocks, u: int):
    if u < 2 or not rows or rows[0]["kind"] != "ready":
        raise ValueError("need a ready record and a positive pre-upgrade height")
    previous = rows[0]["ns"]
    offset = -1
    for row in rows[1:]:
        if row["offset"] <= offset or row["ns"] <= previous or not (
            rows[0]["ns"] <= row["previous_ns"] <= row["ns"]
        ):
            raise ValueError("invalid observation order")
        previous, offset = row["ns"], row["offset"]

    events = [r for r in rows if r["kind"] in ("commit", "synced")]
    expected = [("commit", u - 1), ("synced", u - 1)]
    expected.extend(("commit", h) for h in range(u + 1, u + 11))
    start = next((i for i, r in enumerate(events) if r["height"] >= u - 1), len(events))
    window = events[start:start + len(expected)]
    if [(r["kind"], r["height"]) for r in window] != expected:
        raise ValueError("expected replay at U followed by ten live commits")
    for r in events[start + len(expected):]:
        if r["kind"] == "commit" and r["height"] <= u + 10:
            raise ValueError("duplicate or regressing commit height")
    old, applied, *commits = window
    live = commits[0]
    if not old["boot"] or not live["boot"] or old["boot"] == live["boot"]:
        raise ValueError("expected a restart")
    if any(r["boot"] != live["boot"] for r in commits):
        raise ValueError("expected one process change")
    if old["ns"] >= applied["previous_ns"] or applied["ns"] >= live["previous_ns"]:
        raise ValueError("overlapping observation windows")

    parent = None
    chain = None
    for height, row, block in zip(range(u, u + 3), (old, applied, live), blocks, strict=True):
        header = block["block"]["header"]
        if int(header["height"]) != height or not HASH.fullmatch(row["root"]) or (
            header["app_hash"].upper() != row["root"]
        ):
            raise ValueError(f"wrong height or root at {height}")
        if parent and (chain != header["chain_id"] or parent != header["last_block_id"]):
            raise ValueError("disconnected headers")
        chain, parent = header["chain_id"], block["block_id"]
        if not chain or not HASH.fullmatch(parent["hash"].upper()):
            raise ValueError("missing chain or block ID")

    def interval(end):
        return dict(
            seconds=(end["ns"] - old["ns"]) / 1e9,
            min_log_seconds=(end["previous_ns"] - old["ns"]) / 1e9,
            max_log_seconds=(end["ns"] - old["previous_ns"]) / 1e9,
        )

    return dict(
        chain=chain, u=u,
        warmup=[r for r in rows if r["kind"].startswith("warm_") and old["ns"] < r["ns"] <= live["ns"]],
        seconds_after_sync_then_each_commit=[
            (end["ns"] - begin["ns"]) / 1e9 for begin, end in zip(window[1:], commits)
        ],
        last_old_to_first_live=interval(live),
        last_old_to_applied_u=interval(applied),
    )


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    observe = commands.add_parser("watch")
    observe.add_argument("log", type=Path)
    observe.add_argument("output", type=Path)
    report = commands.add_parser("measure")
    report.add_argument("output", type=Path)
    report.add_argument("block_dir", type=Path)
    report.add_argument("u", type=int)
    args = parser.parse_args()
    if args.command == "watch":
        watch(args.log, args.output)
    else:
        rows = [json.loads(line) for line in args.output.read_text().splitlines()]
        blocks = [
            json.loads((args.block_dir / f"{h}.json").read_text())["result"]
            for h in range(args.u, args.u + 3)
        ]
        print(json.dumps(measure(rows, blocks, args.u), indent=2))
