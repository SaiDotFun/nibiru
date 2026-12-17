#!/usr/bin/env python3
"""Build a local Linux libwasmvm for benchmarks without replacing shipped artifacts."""

import argparse
import hashlib
import os
import platform
import shutil
import subprocess
from pathlib import Path


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("output", type=Path, help="directory for the built shared library")
    parser.add_argument("--cranelift", action="store_true", help="select Cranelift instead of Singlepass")
    args = parser.parse_args()
    arch = platform.machine()
    if platform.system() != "Linux" or arch not in ("x86_64", "aarch64"):
        parser.error("this recipe requires x86_64 or aarch64 Linux")

    repo = Path(__file__).resolve().parents[2]
    output = args.output.resolve()
    # Reuse compiler dependencies across builds. Cargo tracks the feature change.
    target = output.parent / "target"
    manifest = repo / "lib/wasmvm/libwasmvm/Cargo.toml"
    command = [
        "cargo", "build", "--manifest-path", str(manifest), "--locked",
        "--release", "--jobs", "6", "--target-dir", str(target),
    ]
    if args.cranelift:
        command += ["--features", "cosmwasm-vm/cranelift"]
    subprocess.run(["rustc", "-Vv"], cwd=manifest.parent, check=True)
    print(" ".join(command), flush=True)
    env = os.environ | {
        "CARGO_ENCODED_RUSTFLAGS": "-C\x1fforce-frame-pointers=yes",
        "CARGO_PROFILE_RELEASE_DEBUG": "line-tables-only",
    }
    subprocess.run(command, cwd=manifest.parent, env=env, check=True)

    output.mkdir(parents=True, exist_ok=True)
    library = output / f"libwasmvm.{arch}.so"
    shutil.copy2(target / "release/libwasmvm.so", library)
    with library.open("rb") as file:
        print(hashlib.file_digest(file, "sha256").hexdigest(), library)


if __name__ == "__main__":
    main()
