"""Capture both E6 grids from prebuilt Homebox binaries."""

import argparse
import fcntl
import json
import os
from pathlib import Path
import shlex
import subprocess
import sys
from tempfile import NamedTemporaryFile, mkdtemp
import time

from rust_grid import COMPARISON_CAVEATS, bind_traces, replay


def wait_for_quiet():
    deadline = time.monotonic() + 600
    while (load := os.getloadavg()[0]) >= 2:
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            print(
                f"Load is {load:.2f} after 10 minutes. Records will be provisional.",
                file=sys.stderr,
            )
            return False
        time.sleep(min(10, remaining))
    return True


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--out", required=True, type=Path)
    parser.add_argument("--lane-dir", type=Path, default=Path("/w/ud/wbb/l6"))
    parser.add_argument("--go-commit", required=True)
    parser.add_argument("--replay-commit", required=True)
    args = parser.parse_args()
    lane = args.lane_dir.resolve()
    go_binary = lane / "keeper.test"
    trace_binary = lane / "replay.test"
    rust_binary = lane / "rust-replay"
    library = lane / "nibiru/lib/wasmvm/internal/api/libwasmvm.x86_64.so"
    artifacts = lane / "artifacts"
    for path in (
        go_binary,
        trace_binary,
        rust_binary,
        library,
        artifacts / "knob.wasm",
        artifacts / "knob-key-only.wasm",
    ):
        if not path.is_file():
            parser.error(f"missing prebuilt input {path}")
    run_dir = Path(mkdtemp(prefix="quiet-", dir=lane))
    print(f"Raw output and traces in {run_dir}", file=sys.stderr)
    go_records = run_dir / "go.jsonl"
    trace_dir = run_dir / "traces"
    env = dict(
        os.environ,
        GOMAXPROCS="4",
        WBB_KNOB_ARTIFACTS=str(artifacts),
        WBB_KNOB_LIB=str(library),
        WBB_KNOB_COMMIT=args.go_commit,
        WBB_KNOB_STORE="pebble",
    )
    env.pop("WBB_KNOB_REPLAY_INPUT", None)
    env.pop("WBB_KNOB_JSONL", None)
    test_args = ["-test.run", "^TestKnobDensity$", "-test.v"]
    with open("/tmp/boundary-bench-timing.lock", "a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        go_quiet = wait_for_quiet()
        subprocess.run(
            ["taskset", "-c", "0,2,4,6", str(go_binary), *test_args],
            env=dict(env, WBB_KNOB_JSONL=str(go_records)),
            check=True,
        )
        subprocess.run(
            ["taskset", "-c", "8-15", str(trace_binary), *test_args],
            env=dict(
                env,
                WBB_KNOB_REPLAY_INPUT=str(go_records),
                WBB_KNOB_REPLAY_DIR=str(trace_dir),
            ),
            check=True,
        )
        bound = bind_traces(go_records, trace_dir)
        if len(bound) != 119 or any(record["n"] != 30 for record, *_ in bound):
            raise ValueError("expected 119 cells with 30 samples each")
        rust_quiet = wait_for_quiet()
        os.sched_setaffinity(0, {0, 2, 4, 6})
        command = shlex.join(["python3", *sys.argv])
        provisional = not (go_quiet and rust_quiet)
        with (run_dir / "rust.jsonl").open("w") as out:
            for record in replay(
                bound, rust_binary, run_dir / "rust-cache", args.replay_commit, command
            ):
                out.write(json.dumps(dict(record, provisional=provisional)) + "\n")
    with NamedTemporaryFile(dir=args.out.parent, delete=False) as out:
        pending = Path(out.name)
        try:
            for record, _, row_sha, trace_sha in bound:
                marked = dict(
                    record,
                    provisional=provisional,
                    comparison_caveats=COMPARISON_CAVEATS,
                    go_record_sha256=row_sha,
                    trace_sha256=trace_sha,
                )
                out.write((json.dumps(marked) + "\n").encode())
            out.write((run_dir / "rust.jsonl").read_bytes())
            out.flush()
            pending.replace(args.out)
        finally:
            pending.unlink(missing_ok=True)


if __name__ == "__main__":
    main()
