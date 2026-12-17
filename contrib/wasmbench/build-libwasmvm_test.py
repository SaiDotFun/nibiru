from importlib.util import module_from_spec, spec_from_file_location
from pathlib import Path

import pytest

from compiler_artifact import atomic_write


spec = spec_from_file_location("build_wasmvm", Path(__file__).with_name("build-libwasmvm.py"))
build = module_from_spec(spec)
spec.loader.exec_module(build)


def test_refuses_output_in_checkout_through_symlink(tmp_path):
    repo = tmp_path / "repo"
    shipped_dir = repo / "lib/wasmvm/internal/api"
    shipped_dir.mkdir(parents=True)
    alias = tmp_path / "alias"
    alias.symlink_to(shipped_dir, target_is_directory=True)
    for path in (repo, shipped_dir, repo / "target", alias):
        with pytest.raises(ValueError, match="outside the repository"):
            build.output_directory(path, repo)
    assert build.output_directory(tmp_path / "local", repo) == tmp_path / "local"


@pytest.mark.parametrize("hardlink", [True, False])
def test_replaces_target_entry_without_touching_shipped_file(tmp_path, hardlink):
    shipped = tmp_path / "shipped.so"
    shipped.write_bytes(b"shipped")
    destination = tmp_path / "local.so"
    if hardlink:
        destination.hardlink_to(shipped)
    else:
        destination.symlink_to(shipped)
    atomic_write(destination, lambda path: path.write_bytes(b"local"))
    assert destination.read_bytes() == b"local"
    assert shipped.read_bytes() == b"shipped"


def test_source_inputs_cover_all_local_crates_and_lockfile(tmp_path):
    directories = (*build.SOURCE_DIRS, Path("lib/another-cosmwasm-crate"))
    sources = [tmp_path / path / "src" / "lib.rs" for path in directories]
    for file in sources:
        file.parent.mkdir(parents=True)
        file.write_text("pub const VERSION: u8 = 1;")
    lockfile = tmp_path / build.VM_CRATE / "Cargo.lock"
    lockfile.write_text("version = 4")
    initial = build.source_inputs(tmp_path, directories)
    for file in sources:
        original = file.read_text()
        file.write_text("pub const VERSION: u8 = 2;")
        assert build.source_inputs(tmp_path, directories)["source_tree_sha256"] != initial["source_tree_sha256"]
        file.write_text(original)
    (lockfile.parent / "bindings.h").write_text("cbindgen output")
    assert build.source_inputs(tmp_path, directories) == initial
    lockfile.write_text("# Changed dependency lock\nversion = 4")
    assert build.source_inputs(tmp_path, directories)["cargo_lock_sha256"] != initial["cargo_lock_sha256"]


def test_build_environment_normalizes_inherited_compiler_overrides():
    allowed = {
        "PATH": "/toolchain/bin:/usr/bin",
        "HOME": "/build-user",
        "CARGO_HOME": "/cargo-cache",
        "RUSTUP_HOME": "/rustup",
        "RUSTUP_TOOLCHAIN": "stable",
    }
    overrides = {
        "CFLAGS": "-O0", "CXXFLAGS": "-O0", "HOST_CFLAGS": "-O0", "TARGET_CFLAGS": "-O0",
        "CFLAGS_x86_64_unknown_linux_gnu": "-O0", "CC_x86_64-unknown-linux-gnu": "other-cc",
        "CC": "other-cc", "HOST_CXX": "other-cxx", "AR": "other-ar", "CXX": "other-cxx",
        "RUSTFLAGS": "-C opt-level=0", "CARGO_ENCODED_RUSTFLAGS": "-C\x1fopt-level=0",
        "CARGO_BUILD_RUSTFLAGS": "-C opt-level=0", "CARGO_PROFILE_RELEASE_OPT_LEVEL": "0",
        "CARGO_TARGET_X86_64_UNKNOWN_LINUX_GNU_RUSTFLAGS": "-C opt-level=0",
        "CARGO_TARGET_DIR": "/unrelated-target", "UNRELATED_TOKEN": "fixture",
    }
    env = build.build_environment(allowed | overrides)
    assert env == allowed | {"CARGO_ENCODED_RUSTFLAGS": build.RUSTFLAGS}
    manifest = build.environment_manifest(env)
    assert manifest["build_env_names"] == sorted(env)
    assert manifest == build.environment_manifest(build.build_environment(allowed))
    assert manifest != build.environment_manifest(env | {"PATH": "/other-toolchain/bin"})
