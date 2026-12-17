"""Build provenance and ELF checks for the E8 libraries."""

import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
from tempfile import NamedTemporaryFile


PROVENANCE_KEYS = {"backend", "backend_feature", "cargo_profile", "release_settings", "rustc", "cargo",
                   "rustflags", "target", "wasmer_revision", "cosmwasm_vm_revision", "source_commit", "sha256",
                   "source_tree_sha256", "cargo_lock_sha256", "build_env_names", "build_env_sha256"}


def sha256(path):
    with path.open("rb") as file:
        return hashlib.file_digest(file, "sha256").hexdigest()


def backend_feature(backend):
    return "cosmwasm-vm/cranelift" if backend == "cranelift" else "default (singlepass)"


def compiler_backend(library):
    symbols = subprocess.run(["nm", "--demangle=rust", "--defined-only", str(library)],
                             check=True, capture_output=True, text=True).stdout
    compilers = set(re.findall(
        r"^\w+ [tT] <wasmer_compiler_(singlepass|cranelift)::compiler::\w+Compiler "
        r"as wasmer_compiler::compiler::Compiler>::compile_module$", symbols, re.MULTILINE,
    ))
    if len(compilers) != 1:
        raise ValueError(f"{library}: expected exactly one compiler implementation, found {sorted(compilers)}")
    return compilers.pop()


def manifest_path(library):
    return library.with_suffix(".so.json")


def check_pair(libraries):
    manifests = {}
    for backend, library in libraries.items():
        manifest = json.loads(manifest_path(library).read_text())
        if not PROVENANCE_KEYS <= manifest.keys() or not {"opt-level", "lto"} <= manifest["release_settings"].keys():
            raise ValueError(f"{library}: incomplete build manifest")
        names = manifest["build_env_names"]
        if (not isinstance(names, list) or not all(isinstance(name, str) for name in names)
                or names != sorted(set(names)) or "CARGO_ENCODED_RUSTFLAGS" not in names):
            raise ValueError(f"{library}: invalid build_env_names")
        for key in ("source_tree_sha256", "cargo_lock_sha256", "build_env_sha256"):
            if not re.fullmatch(r"[a-f0-9]{64}", manifest[key]):
                raise ValueError(f"{library}: invalid {key}")
        if manifest["sha256"] != sha256(library):
            raise ValueError(f"{library}: library SHA-256 differs from its manifest")
        if (manifest["backend"], manifest["backend_feature"], compiler_backend(library)) != (
            backend, backend_feature(backend), backend,
        ):
            raise ValueError(f"{library}: manifest and ELF must both identify {backend}")
        manifests[backend] = manifest
    settings = [
        {key: value for key, value in manifest.items() if key not in {"backend", "backend_feature", "sha256"}}
        for manifest in manifests.values()
    ]
    if settings[0] != settings[1]:
        raise ValueError("local library build settings differ beyond backend selection")
    return manifests


def file_identity(path):
    stat = path.stat()
    return stat.st_dev, stat.st_ino, stat.st_size, stat.st_mtime_ns, stat.st_ctime_ns


def atomic_write(path, write):
    with NamedTemporaryFile(dir=path.parent, delete=False) as temp:
        staging = Path(temp.name)
    try:
        write(staging)
        os.replace(staging, path)
    finally:
        staging.unlink(missing_ok=True)
