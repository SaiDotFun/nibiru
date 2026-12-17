import pytest

from cl_diff import binary_compiler, compare, load, stamp


def run(compiler, **fields):
    record = {"suite": "edge", "case": "a", "compiler": compiler, "arch": "x86_64", "outcome": "ok", "gas_used": 5}
    return {("edge", "a", 1): record | fields}


def test_runs_that_differ_only_in_run_fields_agree():
    rows = compare(run("singlepass", error_text="at 0x1"), run("cranelift", arch="aarch64", error_text="at 0x2"))
    assert rows == [rows[0]] and rows[0]["mismatches"] == 0 and rows[0]["cases"] == 1


def test_a_gas_difference_is_reported_with_both_values():
    summary, mismatch = compare(run("singlepass"), run("cranelift", gas_used=6))
    assert summary["mismatches"] == 1
    assert (mismatch["case"], mismatch["left"], mismatch["right"]) == ("a", {"gas_used": 5}, {"gas_used": 6})


def test_runs_with_different_cases_cannot_be_compared():
    other = {("edge", "b", 1): run("cranelift")[("edge", "a", 1)]}
    with pytest.raises(ValueError, match="different cases"):
        compare(run("singlepass"), other)


def test_stamp_rejects_a_run_from_the_other_compiler(tmp_path):
    binary = tmp_path / "cldiff"
    binary.write_bytes(b"\x7fELF cranelift_codegen")
    digest, compiler = binary_compiler(binary)
    assert compiler == "cranelift"
    metadata = {"lane": "c2", "machine": "homebox", "nibiru_commit": "abc", "lib_sha256": digest, "compiler": compiler}
    record, = stamp(run("cranelift").values(), metadata)
    assert record["schema"] == "cl/v1" and record["lib_sha256"] == digest
    with pytest.raises(ValueError, match="the binary is cranelift"):
        list(stamp(run("singlepass").values(), metadata))


def test_load_pairs_repeated_cases_in_order(tmp_path):
    path = tmp_path / "run.jsonl"
    path.write_text('{"suite": "edge", "case": "a", "gas": 1}\n{"suite": "edge", "case": "a", "gas": 2}\n')
    assert [(key, record["gas"]) for key, record in load(path).items()] == [(("edge", "a", 1), 1), (("edge", "a", 2), 2)]
