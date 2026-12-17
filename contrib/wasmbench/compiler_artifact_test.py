import json
import subprocess

import pytest

from compiler_artifact import PROVENANCE_KEYS, backend_feature, check_pair, manifest_path, sha256


def library_with_compiler(tmp_path, backend):
    # Export the same Rust trait symbol spelling that nm sees in libwasmvm.
    compiler = {"singlepass": "SinglepassCompiler", "cranelift": "CraneliftCompiler"}[backend]
    name = f"$LT$wasmer_compiler_{backend}..compiler..{compiler}$u20$as$u20$wasmer_compiler..compiler..Compiler$GT$"
    symbol = f"_ZN{len(name)}{name}14compile_module17h05cf509046609cecE"
    library = tmp_path / f"{backend}.so"
    subprocess.run(["cc", "-shared", "-x", "c", "-", "-o", str(library)], check=True, text=True,
                   input=f'void compile_module(void) __asm__("{symbol}");\nvoid compile_module(void) {{}}\n')
    manifest = dict.fromkeys(PROVENANCE_KEYS, "fixture") | {
        "backend": backend, "backend_feature": backend_feature(backend), "sha256": sha256(library),
        "release_settings": {"opt-level": 3, "lto": False},
        "source_tree_sha256": "a" * 64, "cargo_lock_sha256": "b" * 64,
        "build_env_names": ["CARGO_ENCODED_RUSTFLAGS", "PATH"], "build_env_sha256": "d" * 64,
    }
    manifest_path(library).write_text(json.dumps(manifest))
    return library, manifest


def test_manifest_must_match_elf_digest_and_build_settings(tmp_path):
    singlepass, _ = library_with_compiler(tmp_path, "singlepass")
    cranelift, manifest = library_with_compiler(tmp_path, "cranelift")
    pair = {"singlepass": singlepass, "cranelift": cranelift}
    assert set(check_pair(pair)) == set(pair)
    with pytest.raises(ValueError, match="must both identify singlepass"):
        check_pair({"singlepass": cranelift, "cranelift": singlepass})
    manifest_path(cranelift).write_text(json.dumps(manifest | {"sha256": "0" * 64}))
    with pytest.raises(ValueError, match="SHA-256"):
        check_pair(pair)
    manifest_path(cranelift).write_text(json.dumps(manifest | {"release_settings": {"opt-level": 3, "lto": True}}))
    with pytest.raises(ValueError, match="build settings differ"):
        check_pair(pair)


@pytest.mark.parametrize(("field", "different"), [
    ("source_tree_sha256", "c" * 64),
    ("cargo_lock_sha256", "c" * 64),
    ("build_env_names", ["CARGO_ENCODED_RUSTFLAGS", "HOME", "PATH"]),
    ("build_env_sha256", "c" * 64),
])
def test_pair_rejects_missing_or_different_provenance_with_same_commit(tmp_path, field, different):
    singlepass, _ = library_with_compiler(tmp_path, "singlepass")
    cranelift, manifest = library_with_compiler(tmp_path, "cranelift")
    pair = {"singlepass": singlepass, "cranelift": cranelift}
    manifest_path(cranelift).write_text(json.dumps(manifest | {field: different}))
    with pytest.raises(ValueError, match="build settings differ"):
        check_pair(pair)
    del manifest[field]
    manifest_path(cranelift).write_text(json.dumps(manifest))
    with pytest.raises(ValueError, match="incomplete build manifest"):
        check_pair(pair)
