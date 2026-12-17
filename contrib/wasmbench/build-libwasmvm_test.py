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
