"""Build the benchmark's test binary without changing files outside this folder.

Go's -overlay adds baseline_test.go to x/wasm/keeper and applies keepers.patch,
which lets a test wrap the app's Wasm engine. It also gives bindings.h an
include guard, because two cgo files with exports include it.
"""

import json
import os
import subprocess
import sys
import tempfile
from pathlib import Path

HERE = Path(__file__).resolve().parent
REPO = HERE.parents[2]
TAGS = "membaseline,wasmbench,pebbledb"


def main() -> None:
    """Run `go ARGS` with the overlay, for example `overlay.py vet`."""
    with tempfile.TemporaryDirectory() as tmp:
        keepers = Path(tmp, "app/keepers.go")
        keepers.parent.mkdir()
        committed = subprocess.run(
            ["git", "show", "HEAD:app/keepers.go"],
            cwd=REPO, check=True, stdout=subprocess.PIPE,
        ).stdout
        keepers.write_bytes(committed)
        subprocess.run(
            ["patch", "-s", "-p1", "-i", str(HERE / "keepers.patch")], cwd=tmp, check=True
        )
        header = REPO / "lib/wasmvm/internal/api/bindings.h"
        guarded = Path(tmp, "bindings.h")
        guarded.write_text("#pragma once\n" + header.read_text())
        overlay = Path(tmp, "overlay.json")
        overlay.write_text(json.dumps({"Replace": {
            str(header): str(guarded),
            str(REPO / "app/keepers.go"): str(keepers),
            str(REPO / "x/wasm/keeper/memory_baseline_test.go"): str(HERE / "baseline_test.go"),
        }}))
        command, *rest = sys.argv[1:]
        args = ["go", command, f"-overlay={overlay}", f"-tags={TAGS}", *rest, "./x/wasm/keeper"]
        sys.exit(subprocess.run(args, cwd=REPO, env=os.environ).returncode)


if __name__ == "__main__":
    main()
