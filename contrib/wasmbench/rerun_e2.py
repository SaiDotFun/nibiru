"""Replay W1 using prebuilt Homebox binaries and write the E2 records."""

import argparse
import fcntl
import os
from pathlib import Path
import shlex
import subprocess
import sys
import tempfile

from rerun_e0 import wait_for_quiet


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--out", type=Path, required=True)
    parser.add_argument("--binary", type=Path, required=True)
    parser.add_argument("--lib-dir", type=Path, required=True)
    parser.add_argument("--artifacts", type=Path, required=True)
    parser.add_argument("--nibiru-commit", required=True)
    parser.add_argument("--l0-commit", required=True)
    parser.add_argument("--provisional", action="store_true")
    args = parser.parse_args()

    binary = args.binary.resolve()
    lib_dir = args.lib_dir.resolve()
    artifacts = args.artifacts.resolve()
    out = args.out.resolve()
    if not binary.is_file() or not os.access(binary, os.X_OK):
        parser.error(f"prebuilt keeper test is missing or non-executable: {binary}")
    if not (lib_dir / "libwasmvm.x86_64.so").is_file():
        parser.error(f"prebuilt benchmark libwasmvm is missing in {lib_dir}")
    if not artifacts.is_dir():
        parser.error(f"artifact directory is missing: {artifacts}")

    package = Path(__file__).resolve().parents[2] / "x/wasm/keeper"
    with Path("/tmp/boundary-bench-timing.lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        quiet = wait_for_quiet(Path("/proc/loadavg"), 600)
        if not quiet:
            print("Homebox load stayed at or above 2 for 10 minutes. Recording a provisional run.", file=sys.stderr)
        with tempfile.TemporaryDirectory(prefix=".e2-", dir=out.parent) as tmp:
            staged = Path(tmp) / out.name
            command = [
                "taskset", "-c", "0,2,4,6", "env", f"--chdir={package}", "GOMAXPROCS=4",
                f"TMPDIR={tmp}", f"LD_LIBRARY_PATH={lib_dir}", f"SAI_SWEEP_ARTIFACTS={artifacts}",
                f"WBB_NIBIRU_COMMIT={args.nibiru_commit}", f"WBB_L0_COMMIT={args.l0_commit}",
                f"WBB_E2_OUTPUT={staged}", f"WBB_QUIET_WINDOW={int(quiet and not args.provisional)}",
                str(binary), "-test.run", "^TestSaiStoreReplay$", "-test.count=1", "-test.v",
            ]
            env = os.environ.copy()
            env["WBB_COMMAND"] = shlex.join(command)
            subprocess.run(command, env=env, check=True)
            if not staged.stat().st_size:
                raise RuntimeError("keeper test wrote an empty E2 record file")
            staged.with_name(staged.name + ".trace.jsonl").replace(out.with_name(out.name + ".trace.jsonl"))
            staged.replace(out)


if __name__ == "__main__":
    main()
