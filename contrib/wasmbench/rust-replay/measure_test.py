import hashlib
import json
from pathlib import Path
import tempfile
import unittest

from measure import records, trace_sequence, verify_library, verify_sweep


class TraceGateTest(unittest.TestCase):
    def test_rejects_different_trace_with_same_calls(self):
        with tempfile.TemporaryDirectory() as directory:
            trace = Path(directory) / "trace.jsonl"
            call = dict(entry="execute", checksum="abcd", parent=None)
            original = json.dumps(call | {"gas_limit": 1}).encode()
            trace.write_bytes(original)
            gate = dict(trace_sha256=hashlib.sha256(original).hexdigest())
            self.assertEqual(trace_sequence(trace, gate), [call])
            trace.write_text(json.dumps(call | {"gas_limit": 2}))
            with self.assertRaisesRegex(ValueError, "trace digest"):
                trace_sequence(trace, gate)

    def test_rejects_call_order_module_and_parent_drift(self):
        root = dict(entry="execute", checksum="abcd", parent=None)
        child = dict(entry="query", checksum="1234", parent=0)
        sequence = [root, child]
        gate = {"hashes": {"events": "abcd"}}
        verify_sweep(gate | {"sequence": sequence}, gate, sequence)
        for drift in ([child, root], [root, child | {"checksum": "7890"}],
                      [root, child | {"parent": None}]):
            with self.assertRaisesRegex(ValueError, "call sequence"):
                verify_sweep(gate | {"sequence": drift}, gate, sequence)


    def test_rejects_running_with_a_different_library(self):
        with tempfile.TemporaryDirectory() as directory:
            library = Path(directory) / "libwasmvm.x86_64.so"
            library.write_bytes(b"same source")
            digest = hashlib.sha256(library.read_bytes()).hexdigest()
            self.assertEqual(verify_library(digest, library), digest)
            with self.assertRaisesRegex(ValueError, "mapped library"):
                verify_library("other build", library)

    def test_emits_distinct_totals_for_each_view(self):
        sample = {"endblock_ns": 30, "raw": dict(total_ns=15, entry_ns={"execute": 15}),
                  "host": dict(total_ns=22, entry_ns={"execute": 22})}
        rows = list(records({"go": [sample]}, {}, {"go": "mapped"}, {"execute"}))
        self.assertEqual({r["metric"]: r["median"] for r in rows}, {
            "vm_wall_ms": 0.000015, "vm_execute_wall_ms": 0.000015,
            "host_wall_ms": 0.000022, "host_execute_wall_ms": 0.000022,
            "endblock_wall_ms": 0.000030, "outside_vm_ms": 0.000008,
        })
        self.assertTrue(all(r["lib_sha256"] == "mapped" for r in rows))
