import hashlib
from importlib.util import module_from_spec, spec_from_file_location
from pathlib import Path

import pytest


spec = spec_from_file_location("compiler", Path(__file__).with_name("run-compiler.py"))
compiler = module_from_spec(spec)
spec.loader.exec_module(compiler)


def test_parse_measurements_checks_artifact_and_completion(tmp_path):
    artifact = tmp_path / "perp.wasm"
    artifact.write_bytes(b"fixture")
    digest = hashlib.sha256(artifact.read_bytes()).hexdigest()
    line = f"E8_COLD workload=w1 contract=perp sha256={digest} compile_ns=12500000 first_call_ns=34000000"
    log = f"{line}\n--- PASS: TestWasmCompilerCold (2.00s)"
    test = "TestWasmCompilerCold"
    assert compiler.parse_cold(log, {"perp.wasm": compiler.sha256(artifact)}, ("w1",), test) == {("w1", "perp"): (12.5, 34)}
    with pytest.raises(ValueError, match="unexpected measurement"):
        compiler.parse_cold(log, {"perp.wasm": "0" * 64}, ("w1",), test)
    with pytest.raises(ValueError, match="incomplete"):
        compiler.parse_cold(line, {"perp.wasm": digest}, ("w1",), test)


def test_parse_sweep_checks_all_workloads_and_preserves_fingerprints():
    events, perp, vault, trader = (digit * 64 for digit in "abcd")
    lines = [
        f"E8_SWEEP workload=w{i} wall_ns=3500000 cpu_ns=3400000 commit_ns=500000 sdk_gas={i}"
        f" events={events} perp={perp} vault={vault} trader={trader}"
        for i in range(1, 4)
    ]
    log = "\n".join([*lines, "--- PASS: TestWasmCompilerSweep (2.00s)"])
    rows, fingerprints = compiler.parse_sweep(log)
    assert rows["w3"] == (3.5, 3.4, 0.5, 3)
    assert fingerprints["w2"] == {"sdk_gas": 2, "events": events, "perp": perp, "vault": vault, "trader": trader}
    with pytest.raises(ValueError, match="duplicate sweep"):
        compiler.parse_sweep(log + "\n" + lines[0])
    with pytest.raises(ValueError, match="incomplete"):
        compiler.parse_sweep(log.replace(lines[1], ""))


def test_each_variant_rotates_through_each_position():
    variants = ["shipped", "local-singlepass", "local-cranelift"]
    rounds = [compiler.sample_order(variants, index) for index in range(30)]
    for position in zip(*rounds):
        assert all(position.count(variant) == 10 for variant in variants)


def test_shipped_reference_requires_checked_in_digest(tmp_path):
    commit, digest = next(iter(compiler.SHIPPED_DIGESTS.items()))
    repo = Path(__file__).resolve().parents[2]
    reference = repo / compiler.SHIPPED_PATH
    assert compiler.shipped_digest(reference, commit) == digest
    other = tmp_path / "libwasmvm.x86_64.so"
    other.write_bytes(reference.read_bytes() + b"unrelated build")
    with pytest.raises(ValueError, match="differs from the checked-in"):
        compiler.shipped_digest(other, commit)


def test_output_guard_protects_inputs_and_directories(tmp_path):
    binary, library, manifest, artifact = (
        tmp_path / name for name in ("bin/keeper.test", "local/lib.so", "local/lib.so.json", "fixtures/perp.wasm")
    )
    files = (binary, library, manifest, artifact)
    for file in files:
        file.parent.mkdir(exist_ok=True)
        file.write_bytes(b"input")
    alias = tmp_path / "alias"
    alias.hardlink_to(manifest)
    symlink = tmp_path / "fixtures-alias"
    symlink.symlink_to(artifact.parent, target_is_directory=True)
    for output in (*files, alias, symlink / "result.jsonl", library.parent / "new/result.jsonl"):
        with pytest.raises(ValueError, match="outside the benchmark input directories"):
            compiler.output_path(output, files, (artifact.parent,))
    unrelated = tmp_path / "reports/e8-compiler.jsonl"
    assert compiler.output_path(unrelated, files, (artifact.parent,)) == unrelated
