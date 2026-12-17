import json
from hashlib import sha256

import pytest

from rust_grid import bind_traces


def test_trace_binding_uses_row_digests_and_rejects_swapped_files(tmp_path):
    records = tmp_path / "go.jsonl"
    first, second = (
        json.dumps(
            {"experiment": "e6", "store": "pebble", "knobs": {"reads": n}}
        ).encode()
        for n in (0, 100)
    )
    manifest = []
    for i, row in enumerate((first, second)):
        trace = tmp_path / f"{i:03d}.jsonl"
        payload = json.dumps({"msg": json.loads(row)["knobs"]}).encode()
        trace.write_bytes(payload)
        manifest.append(
            dict(
                go_record_sha256=sha256(row).hexdigest(),
                trace=trace.name,
                trace_sha256=sha256(payload).hexdigest(),
            )
        )
    (tmp_path / "manifest.jsonl").write_text(
        "".join(json.dumps(entry) + "\n" for entry in manifest)
    )
    records.write_bytes(b"\n".join((second, first)) + b"\n")
    bound = bind_traces(records, tmp_path)
    assert [trace.name for _, trace, _, _ in bound] == ["001.jsonl", "000.jsonl"]

    records.write_bytes(b"\n".join((second, first.replace(b"0", b"1"))) + b"\n")
    with pytest.raises(ValueError, match="no trace binding"):
        bind_traces(records, tmp_path)

    records.write_bytes(b"\n".join((second, first)) + b"\n")
    one, two = tmp_path / "000.jsonl", tmp_path / "001.jsonl"
    a, b = one.read_bytes(), two.read_bytes()
    one.write_bytes(b)
    two.write_bytes(a)
    with pytest.raises(ValueError, match="trace digest mismatch"):
        bind_traces(records, tmp_path)
