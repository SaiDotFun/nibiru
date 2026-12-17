#!/usr/bin/env python3
"""Build a profiling libwasmvm. Select it with LD_LIBRARY_PATH=<output>."""

import argparse
import hashlib
import os
import platform
import shutil
import subprocess
import tempfile
from pathlib import Path


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("output", type=Path, help="variant directory outside the checkout")
    parser.add_argument("--cranelift", action="store_true", help="use the Cranelift backend")
    parser.add_argument("--jobs", type=int, default=6, choices=range(1, 7))
    args = parser.parse_args()

    repo = Path(__file__).resolve().parents[2]
    output = args.output.resolve()
    if output.is_relative_to(repo):
        parser.error("use an output directory outside the checkout")
    arch = platform.machine()
    if platform.system() != "Linux" or arch not in {"x86_64", "aarch64"}:
        parser.error("this recipe requires native x86_64 or aarch64 Linux")
    target = f"{arch}-unknown-linux-gnu"
    target_dir = output / "target"
    cargo = [
        "cargo", "+1.95.0", "build", "--locked", "--release", "--target", target,
        "--target-dir", str(target_dir), "--jobs", str(args.jobs),
    ]
    if args.cranelift:
        cargo.extend(["--features", "cosmwasm-vm/cranelift"])
    env = os.environ | {
        "CC": "clang",
        "CXX": "clang++",
        "CARGO_PROFILE_RELEASE_DEBUG": "line-tables-only",
        "CARGO_ENCODED_RUSTFLAGS": "-C\x1fforce-frame-pointers=yes",
    }
    subprocess.run(cargo, cwd=repo / "lib/wasmvm/libwasmvm", env=env, check=True)

    lib = output / f"libwasmvm.{arch}.so"
    with tempfile.TemporaryDirectory(dir=output) as stage:
        staged = Path(stage) / lib.name
        shutil.copy2(target_dir / target / "release/libwasmvm.so", staged)
        with staged.open("rb") as stream:
            digest = hashlib.file_digest(stream, "sha256").hexdigest()
        staged.replace(lib)
    print(f"{digest}  {lib}")


if __name__ == "__main__":
    main()
