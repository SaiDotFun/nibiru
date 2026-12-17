"""Build E5's matched Go and Rust artifacts from one synced checkout."""

import argparse
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tempfile

from measure import file_sha256

TOOLCHAIN = "1.95.0"


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--out-dir", type=Path, required=True)
    parser.add_argument("--target-dir", type=Path, required=True)
    parser.add_argument("--nibiru-commit", required=True,
                        help="full commit SHA of the checkout synced from userbox")
    args = parser.parse_args()
    if not re.fullmatch(r"[0-9a-f]{40}", args.nibiru_commit):
        parser.error("provide the full commit SHA of the synced checkout")

    repo = Path(__file__).resolve().parents[3]
    out = args.out_dir.resolve()
    target = args.target_dir.resolve()
    out.mkdir(parents=True, exist_ok=True)
    cargo = shutil.which("cargo") or str(Path.home() / ".cargo/bin/cargo")
    pinned = ["taskset", "-c", "8-15"]
    release = pinned + [cargo, f"+{TOOLCHAIN}", "build", "--release", "--locked",
                        "-j4", "--target-dir", str(target), "--manifest-path"]
    for manifest in ("lib/wasmvm/libwasmvm/Cargo.toml",
                     "contrib/wasmbench/rust-replay/Cargo.toml"):
        subprocess.run(release + [str(repo / manifest)], cwd=repo, check=True)

    with tempfile.TemporaryDirectory(prefix=".e5-build-", dir=out) as stage:
        stage = Path(stage)
        files = {"go_test_sha256": "keeper.test", "rust_replay_sha256": "rust-replay",
                 "matched_lib_sha256": "lib/libwasmvm.x86_64.so"}
        (stage / "lib").mkdir()
        subprocess.run(
            pinned + ["go", "test", "-c", "-p=4", "-tags", "wasmbench,pebbledb",
                      "-o", str(stage / files["go_test_sha256"]), "./x/wasm/keeper"],
            cwd=repo, env=os.environ | {"GOMAXPROCS": "4"}, check=True,
        )
        shutil.copy2(target / "release/rust-replay", stage / files["rust_replay_sha256"])
        shutil.copy2(target / "release/libwasmvm.so", stage / files["matched_lib_sha256"])
        metadata = dict(nibiru_commit=args.nibiru_commit, profile="release", rust_toolchain=TOOLCHAIN,
                        hashes={key: file_sha256(stage / name) for key, name in files.items()})
        (stage / "build.json").write_text(json.dumps(metadata, indent=2) + "\n")
        (out / "lib").mkdir(exist_ok=True)
        for name in [*files.values(), "build.json"]:
            (stage / name).replace(out / name)


if __name__ == "__main__":
    main()
