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
INHERITED_BUILD_ENV = ("PATH", "HOME", "CARGO_HOME", "RUSTUP_HOME", "RUSTUP_TOOLCHAIN")
VM_CRATE = Path("lib/wasmvm/libwasmvm")
SOURCE_DIRS = (VM_CRATE, Path("lib/cosmwasm-vm"), Path("lib/cosmwasm-std"), Path("lib/wasmer"))


def build_environment(inherited):
    env = {name: inherited[name] for name in INHERITED_BUILD_ENV if name in inherited}
    env["CARGO_ENCODED_RUSTFLAGS"] = RUSTFLAGS
    return env


def environment_manifest(env):
    return {
        "build_env_names": sorted(env),
        "build_env_sha256": hashlib.sha256(json.dumps(env, sort_keys=True).encode()).hexdigest(),
    }


def output_directory(path, repo):
    output = path.resolve()
    if output.is_relative_to(repo.resolve()):
        raise ValueError(f"build output must be outside the repository checkout: {output}")
    return output


def source_revision(path, *, excluded=()):
    digest = hashlib.sha256()
    for file in sorted(path.rglob("*")):
        if file in excluded:
            continue
        if file.is_symlink() and not file.is_file():
            raise ValueError(f"cannot fingerprint source symlink: {file}")
        if file.is_file():
            digest.update(os.fsencode(file.relative_to(path)) + b"\0" + bytes.fromhex(sha256(file)))
    return digest.hexdigest()


def source_inputs(repo, source_dirs):
    digest = hashlib.sha256()
    # build.rs regenerates this header. The native library does not read it.
    excluded = (repo / VM_CRATE / "bindings.h",)
    for directory in sorted(source_dirs):
        revision = source_revision(repo / directory, excluded=excluded)
        digest.update(os.fsencode(directory) + b"\0" + bytes.fromhex(revision))
    return {
        "cargo_lock_sha256": sha256(repo / VM_CRATE / "Cargo.lock"),
        "source_tree_sha256": digest.hexdigest(),
    }


def cargo_source_dirs(repo, manifest, target, env):
    # Resolve both backends' path dependencies from the same locked graph.
    metadata = subprocess.check_output([
        "cargo", "metadata", "--locked", "--format-version", "1", "--filter-platform", target,
        "--manifest-path", str(manifest), "--features", "cosmwasm-vm/cranelift",
    ], cwd=manifest.parent, env=env, text=True)
    directories = set(SOURCE_DIRS)
    for package in json.loads(metadata)["packages"]:
        if package["source"] is not None:
            continue
        path = Path(package["manifest_path"]).resolve().parent
        if not path.is_relative_to(repo):
            raise ValueError(f"Cargo path dependency must be inside the checkout: {path}")
        relative = path.relative_to(repo)
        if not any(relative.is_relative_to(root) for root in SOURCE_DIRS):
            directories.add(relative)
    return directories


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("output", type=Path, help="directory outside the checkout for the shared library")
    parser.add_argument("--cranelift", action="store_true", help="select Cranelift instead of Singlepass")
    parser.add_argument("--source-commit", help="source commit of a source copy without Git metadata")
    parser.add_argument("--jobs", type=int, default=4, help="parallel Cargo jobs; use 3 on userbox")
    args = parser.parse_args()
    arch = platform.machine()
    if platform.system() != "Linux" or arch not in ("x86_64", "aarch64"):
        parser.error("this recipe requires x86_64 or aarch64 Linux")

    repo = Path(__file__).resolve().parents[2]
    try:
        output = output_directory(args.output, repo)
    except ValueError as err:
        parser.error(str(err))
    manifest = repo / VM_CRATE / "Cargo.toml"
    if (repo / ".git").exists():
        source_commit = subprocess.check_output(["git", "-C", repo, "rev-parse", "HEAD"], text=True).strip()
        if subprocess.check_output(["git", "-C", repo, "status", "--porcelain", "--", *SOURCE_DIRS]):
            parser.error("commit changes to the Rust sources before building")
        if args.source_commit and args.source_commit != source_commit:
            parser.error("--source-commit differs from HEAD")
    elif args.source_commit:
        source_commit = args.source_commit
    else:
        parser.error("provide --source-commit for a source copy without .git")

    if not re.fullmatch(r"[a-f0-9]{40}", source_commit):
        parser.error("source commit must be a full Git SHA")
    env = build_environment(os.environ)
    release = tomllib.loads(manifest.read_text())["profile"]["release"] | {"debug": "line-tables-only"}
    target = f"{arch}-unknown-linux-gnu"
    backend = "cranelift" if args.cranelift else "singlepass"
    source_dirs = cargo_source_dirs(repo, manifest, target, env)
    inputs = source_inputs(repo, source_dirs)
    provenance = {
        "backend": backend, "backend_feature": backend_feature(backend), "cargo_profile": "release",
        "release_settings": release, "rustflags": RUSTFLAGS.split("\x1f"), "target": target,
        "source_commit": source_commit,
        **environment_manifest(env),
        "cargo_config_sha256": {
            str(config): sha256(config) for directory in [Path(env.get("CARGO_HOME", Path.home() / ".cargo")),
                                               *(parent / ".cargo" for parent in manifest.parents)]
            for config in (directory / "config", directory / "config.toml") if config.is_file()
        },
        "wasmer_revision": source_revision(repo / "lib/wasmer"),
        "cosmwasm_vm_revision": source_revision(repo / "lib/cosmwasm-vm"),
        **inputs,
    }
    for tool in ("rustc", "cargo"):
        provenance[tool] = subprocess.check_output([tool, "-Vv"], cwd=manifest.parent, env=env, text=True).strip()

    output.mkdir(parents=True, exist_ok=True)
    # A private target directory keeps overlapping builds from replacing each other's artifact.
    with TemporaryDirectory(prefix=f"target-{backend}-", dir=output) as build_dir:
        command = ["cargo", "build", "--manifest-path", str(manifest), "--locked",
                   "--release", "--jobs", str(args.jobs), "--target", target, "--target-dir", build_dir]
        for key, value in release.items():
            command += ["--config", f"profile.release.{key}={json.dumps(value)}"]
        if args.cranelift:
            command += ["--features", "cosmwasm-vm/cranelift"]
        subprocess.run(command, cwd=manifest.parent, env=env, check=True)
        if source_inputs(repo, source_dirs) != inputs:
            raise ValueError("Rust sources or Cargo.lock changed during the build")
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
