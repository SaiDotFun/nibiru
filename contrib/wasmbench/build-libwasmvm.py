#!/usr/bin/env python3
"""Build a local Linux libwasmvm and its E8 provenance manifest."""

import argparse
import hashlib
import json
import os
import re
import platform
import shutil
import subprocess
from pathlib import Path
from tempfile import TemporaryDirectory
import tomllib

from compiler_artifact import atomic_write, backend_feature, compiler_backend, manifest_path, sha256


RUSTFLAGS = "-C\x1fforce-frame-pointers=yes"


def output_directory(path, repo):
    output = path.resolve()
    if output.is_relative_to(repo.resolve()):
        raise ValueError(f"build output must be outside the repository checkout: {output}")
    return output


def source_revision(path):
    digest = hashlib.sha256()
    for file in sorted(path.rglob("*")):
        if file.is_file():
            digest.update(os.fsencode(file.relative_to(path)) + b"\0" + bytes.fromhex(sha256(file)))
    return digest.hexdigest()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("output", type=Path, help="directory outside the checkout for the shared library")
    parser.add_argument("--cranelift", action="store_true", help="select Cranelift instead of Singlepass")
    parser.add_argument("--source-commit", help="source commit of a source copy without Git metadata")
    args = parser.parse_args()
    arch = platform.machine()
    if platform.system() != "Linux" or arch not in ("x86_64", "aarch64"):
        parser.error("this recipe requires x86_64 or aarch64 Linux")

    repo = Path(__file__).resolve().parents[2]
    try:
        output = output_directory(args.output, repo)
    except ValueError as err:
        parser.error(str(err))
    manifest = repo / "lib/wasmvm/libwasmvm/Cargo.toml"
    if (repo / ".git").exists():
        source_commit = subprocess.check_output(["git", "-C", repo, "rev-parse", "HEAD"], text=True).strip()
        source_inputs = ["lib/wasmvm/libwasmvm", "lib/cosmwasm-vm", "lib/cosmwasm-std", "lib/wasmer"]
        if subprocess.check_output(["git", "-C", repo, "status", "--porcelain", "--", *source_inputs]):
            parser.error("commit changes to the Rust sources before building")
        if args.source_commit and args.source_commit != source_commit:
            parser.error("--source-commit differs from HEAD")
    elif args.source_commit:
        source_commit = args.source_commit
    else:
        parser.error("provide --source-commit for a source copy without .git")

    if not re.fullmatch(r"[a-f0-9]{40}", source_commit):
        parser.error("source commit must be a full Git SHA")
    env = {
        key: value for key, value in os.environ.items()
        if not key.startswith(("CARGO_PROFILE_", "CARGO_BUILD_", "CARGO_TARGET_", "RUSTC_")) and key not in {"RUSTC", "CARGO_INCREMENTAL"}
    }
    env["CARGO_ENCODED_RUSTFLAGS"] = RUSTFLAGS
    release = tomllib.loads(manifest.read_text())["profile"]["release"] | {"debug": "line-tables-only"}
    target = f"{arch}-unknown-linux-gnu"
    backend = "cranelift" if args.cranelift else "singlepass"
    provenance = {
        "backend": backend, "backend_feature": backend_feature(backend), "cargo_profile": "release",
        "release_settings": release, "rustflags": RUSTFLAGS.split("\x1f"), "target": target,
        "source_commit": source_commit,
        "native_toolchain_env_sha256": hashlib.sha256(json.dumps({
            key: env[key] for key in sorted(env)
            if key.split("_", 1)[0] in {"CC", "CXX", "AR", "CFLAGS", "CXXFLAGS", "CPPFLAGS", "LDFLAGS"}
        }).encode()).hexdigest(),
        "cargo_config_sha256": {
            str(config): sha256(config) for directory in [Path(env.get("CARGO_HOME", Path.home() / ".cargo")),
                                               *(parent / ".cargo" for parent in manifest.parents)]
            for config in (directory / "config", directory / "config.toml") if config.is_file()
        },
        "wasmer_revision": source_revision(repo / "lib/wasmer"),
        "cosmwasm_vm_revision": source_revision(repo / "lib/cosmwasm-vm"),
    }
    for tool in ("rustc", "cargo"):
        provenance[tool] = subprocess.check_output([tool, "-Vv"], cwd=manifest.parent, env=env, text=True).strip()

    output.mkdir(parents=True, exist_ok=True)
    # A private target directory keeps overlapping builds from replacing each other's artifact.
    with TemporaryDirectory(prefix=f"target-{backend}-", dir=output) as build_dir:
        command = ["cargo", "build", "--manifest-path", str(manifest), "--locked",
                   "--release", "--jobs", "4", "--target", target, "--target-dir", build_dir]
        for key, value in release.items():
            command += ["--config", f"profile.release.{key}={json.dumps(value)}"]
        if args.cranelift:
            command += ["--features", "cosmwasm-vm/cranelift"]
        subprocess.run(command, cwd=manifest.parent, env=env, check=True)
        built = Path(build_dir) / target / "release/libwasmvm.so"
        if compiler_backend(built) != backend:
            raise ValueError(f"{built}: compiled backend differs from {backend}")
        provenance["sha256"] = sha256(built)
        library = output / f"libwasmvm.{arch}.so"
        atomic_write(library, lambda staging: shutil.copy2(built, staging))
        atomic_write(manifest_path(library), lambda staging: staging.write_text(json.dumps(provenance, indent=2) + "\n"))
    print(provenance["sha256"], library)


if __name__ == "__main__":
    main()
