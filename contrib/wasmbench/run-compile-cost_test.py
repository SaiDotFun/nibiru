import importlib.util
import json
from pathlib import Path

import pytest


spec = importlib.util.spec_from_file_location("run_compile_cost", Path(__file__).with_name("run-compile-cost.py"))
run_compile_cost = importlib.util.module_from_spec(spec)
spec.loader.exec_module(run_compile_cost)


@pytest.mark.parametrize("initial,before,after,provisional", [
    (1.0, 1.1, 1.9, False),
    (2.0, 1.1, 1.9, True),
    (1.0, 2.0, 1.9, True),
    (1.0, 1.1, 2.0, True),
])
def test_timing_record_marks_busy_measurement(tmp_path, initial, before, after, provisional):
    path = tmp_path / "measurements.jsonl"
    manifest = {"source_commit": "a" * 40, "sha256": "b" * 64, "backend": "cranelift"}
    measured = {"load_1m_before": before, "load_1m_after": after, "lib_mapped_device": 7, "lib_mapped_inode": 9}
    with path.open("w") as file:
        run_compile_cost.emit(file, manifest, measured, 325, initial)
    row = json.loads(path.read_text())
    assert row["provisional"] is provisional
    assert row["initial_load_1m"] == initial
    assert all(row[key] == value for key, value in measured.items())
    assert row["compiler"] == manifest["backend"]
    assert row["lib_sha256"] == manifest["sha256"]
