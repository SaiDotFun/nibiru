"""Run the prebuilt E0 keeper test within the Homebox timing lock."""

import argparse
import fcntl
import os
from pathlib import Path
import shlex
import subprocess
import sys
import tempfile
import time


def wait_for_quiet(loadavg: Path, timeout: float) -> bool:
    deadline = time.monotonic() + timeout
    while True:
        load1 = float(loadavg.read_text().split()[0])
        if load1 < 2:
            return True
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            return False
        time.sleep(min(5, remaining))


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--out", type=Path, required=True)
    parser.add_argument("--binary", type=Path, required=True)
    parser.add_argument("--artifacts", type=Path, required=True)
    parser.add_argument("--nibiru-commit", required=True)
    args = parser.parse_args()

    out = args.out.resolve()
    binary = args.binary.resolve()
    artifacts = args.artifacts.resolve()
    if not binary.is_file() or not os.access(binary, os.X_OK):
        parser.error(f"prebuilt keeper test is missing or non-executable: {binary}")
    if not artifacts.is_dir():
        parser.error(f"artifact directory is missing: {artifacts}")

    source = Path(__file__).resolve().parents[2]
    package = source / "x/wasm/keeper"
    lib_dir = source / "lib/wasmvm/internal/api"
    with Path("/tmp/boundary-bench-timing.lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        quiet = wait_for_quiet(Path("/proc/loadavg"), 600)
        if not quiet:
            print("Homebox load stayed at or above 2 for 10 minutes. Recording a provisional run.", file=sys.stderr)

        # Stage on the output filesystem so a failed test preserves the
        # previous baseline and the test's Pebble stores live on ext4.
        with tempfile.TemporaryDirectory(prefix=".e0-", dir=out.parent) as tmp:
            staged = Path(tmp) / out.name
            command = [
                "taskset", "-c", "0,2,4,6", "env", f"--chdir={package}",
                "GOMAXPROCS=4", f"TMPDIR={tmp}", f"LD_LIBRARY_PATH={lib_dir}",
                f"SAI_SWEEP_ARTIFACTS={artifacts}", "SAI_SWEEP_STORE=",
                f"WBB_NIBIRU_COMMIT={args.nibiru_commit}", f"WBB_OUTPUT={staged}",
                f"WBB_QUIET_WINDOW={int(quiet)}", str(binary),
                "-test.run", "^TestSaiSharedExecutorComparison$",
                "-test.count=1", "-test.timeout=30m", "-test.v",
            ]
            env = os.environ.copy()
            env["WBB_COMMAND"] = shlex.join(command)
            subprocess.run(command, env=env, check=True)
            staged.replace(out)


if __name__ == "__main__":
    main()
