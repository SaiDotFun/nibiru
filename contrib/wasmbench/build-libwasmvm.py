#!/usr/bin/env python3
"""Build a profiling libwasmvm. Select it with LD_LIBRARY_PATH=<output>."""

import argparse
import fcntl
import hashlib
import os
import platform
import shutil
import subprocess
import tempfile
from pathlib import Path


def stage_sources(repo, stage, jit_ranges):
    for name in ("wasmvm/libwasmvm", "cosmwasm-std", "cosmwasm-vm", "wasmer"):
        shutil.copytree(repo / "lib" / name, stage / "lib" / name,
                        ignore=shutil.ignore_patterns("target", ".git"))
    if not jit_ranges:
        return

    engine = stage / "lib/wasmer/lib/compiler/src/engine"

    def patch(path, replacements):
        source = path.read_text()
        for before, after in replacements:
            if source.count(before) != 1:
                raise ValueError(f"could not locate Wasmer JIT hook in {path.name}: {before!r}")
            source = source.replace(before, after)
        path.write_text(source)

    patch(engine / "inner.rs", [
        (".allocate(\n                    function_bodies", ".allocate(\n                    functions_len,\n                    function_bodies"),
    ])
    patch(engine / "code_memory.rs", [
        ("    mmap: Mmap,", "    jit_ranges: Option<JitRanges>,\n    mmap: Mmap,"),
        ("            mmap: Mmap::new(),", "            jit_ranges: None,\n            mmap: Mmap::new(),"),
        ("        functions: &'memory", "        function_count: usize,\n        functions: &'memory"),
        ("        Ok((\n            function_result,", "        self.jit_ranges = JitRanges::register(&function_result, function_count)\n"
         "            .map_err(|err| format!(\"write E3 JIT ranges: {err}\"))?;\n"
         "        Ok((\n            function_result,"),
    ])
    with (engine / "code_memory.rs").open("a") as stream:
        stream.write('\ninclude!("wbb_jit_ranges.rs");\n')
    shutil.copyfile(Path(__file__).with_name("wasmer-jit-ranges.rs"), engine / "wbb_jit_ranges.rs")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("output", type=Path, help="variant directory outside the checkout")
    parser.add_argument("--cranelift", action="store_true", help="use the Cranelift backend")
    parser.add_argument("--jit-ranges", action="store_true", help="emit function and trampoline ranges for E3")
    parser.add_argument("--jobs", type=int, default=4, choices=range(1, 5))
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
    output.mkdir(parents=True, exist_ok=True)
    # Cargo releases its own lock before we copy the binary.
    with (output / ".build.lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        with tempfile.TemporaryDirectory(prefix="source-", dir=output) as scratch:
            stage = Path(scratch)
            stage_sources(repo, stage, args.jit_ranges)
            subprocess.run(cargo, cwd=stage / "lib/wasmvm/libwasmvm", env=env, check=True)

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
