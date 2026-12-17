import hashlib
import json
from pathlib import Path
import tempfile
import unittest

from measure import trace_sequence, verify_sweep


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
