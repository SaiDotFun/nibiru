"""Run E7 on Homebox using an existing executable and seed manifest."""

import argparse
import fcntl
import json
import os
from pathlib import Path
import shlex
import subprocess
import sys
import tempfile
import time


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--inputs", type=Path, required=True)
    parser.add_argument("--out", type=Path, required=True)
    parser.add_argument("--provisional", action="store_true")
    args = parser.parse_args()
    inputs = json.loads(args.inputs.read_text())
    output = args.out.resolve()
    seeds = Path(inputs["seeds"])
    manifest = json.loads((seeds / "manifest.json").read_text())
    for seed in manifest["Seeds"]:
        if not (seeds / (seed["Name"] + ".db") / "CURRENT").is_file():
            raise SystemExit(f"missing Pebble checkpoint for {seed['Name']}")

    for name in ("binary", "artifacts"):
        if not Path(inputs[name]).is_absolute() or not Path(inputs[name]).exists():
            raise SystemExit(f"{name} must be an existing absolute path")

    with open("/tmp/boundary-bench-timing.lock", "a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        deadline = time.monotonic() + 600
        load = os.getloadavg()[0]
        while load >= 2 and time.monotonic() < deadline:
            time.sleep(5)
            load = os.getloadavg()[0]

        provisional = args.provisional or load >= 2
        print(f"Homebox load1={load:.2f}, provisional={provisional}", flush=True)
        with tempfile.TemporaryDirectory(dir=output.parent) as scratch:
            raw = Path(scratch) / "raw.jsonl"
            variables = {
                "GOMAXPROCS": "4",
                "SAI_SWEEP_ARTIFACTS": inputs["artifacts"],
                "TMPDIR": str(seeds),
                "WBB_QUIET_WINDOW": str(int(not provisional)),
                "WBB_E7_SEEDS": str(seeds),
                "WBB_E7_OUTPUT": str(raw),
                "WBB_E7_PREPARE": "",
                "WBB_E7_MAINNET_KEYS": str(inputs.get("mainnet_keys", "")),
                "WBB_E7_LOAD1": str(load),
                "WBB_NIBIRU_COMMIT": inputs["nibiru"],
                "WBB_L0_COMMIT": inputs["l0"],
                "WBB_COMMAND": shlex.join(["python3", *sys.argv]),
            }
            subprocess.run(
                ["taskset", "-c", "0,2,4,6", inputs["binary"],
                 "-test.run", "^TestSaiStateSize$", "-test.v", "-test.timeout", "50m"],
                env={**os.environ, **variables},
                check=True,
            )
            rows = [json.loads(line) for line in raw.read_text().splitlines()]
            # Four metrics for each of three execution arms, one store timer,
            # and four extra metrics for each layout's largest no-prune cell.
            expected = 13 * len(manifest["Seeds"]) + 8
            if len(rows) != expected or any(
                row["schema"] != "wbb/v1" or row["n"] != (30 if row["unit"] == "ms" else 1)
                for row in rows
            ):
                raise SystemExit("unexpected E7 record count or schema")

            result = Path(scratch) / "report.jsonl"
            with result.open("w") as file:
                for row in rows:
                    row["provisional"] = provisional
                    file.write(json.dumps(row, separators=(",", ":")) + "\n")
            result.replace(output)


if __name__ == "__main__":
    main()
