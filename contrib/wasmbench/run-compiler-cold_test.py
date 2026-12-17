import hashlib
from importlib.util import module_from_spec, spec_from_file_location
from pathlib import Path

import pytest


spec = spec_from_file_location("cold", Path(__file__).with_name("run-compiler-cold.py"))
cold = module_from_spec(spec)
spec.loader.exec_module(cold)


def test_parse_measurements_checks_artifact_and_completion(tmp_path):
    artifact = tmp_path / "perp.wasm"
    artifact.write_bytes(b"fixture")
    digest = hashlib.sha256(artifact.read_bytes()).hexdigest()
    line = f"E8_COLD contract=perp sha256={digest} compile_ns=12500000 first_call_ns=34000000"
    log = f"{line}\n--- PASS: TestWasmCompilerCold (2.00s)"
    assert cold.parse_measurements(log, {"perp.wasm": cold.sha256(artifact)}) == {"perp": (12.5, 34)}
    with pytest.raises(ValueError, match="unexpected measurement"):
        cold.parse_measurements(log, {"perp.wasm": "0" * 64})
    with pytest.raises(ValueError, match="incomplete"):
        cold.parse_measurements(line, {"perp.wasm": digest})
