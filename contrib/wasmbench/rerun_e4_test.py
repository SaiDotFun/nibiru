import tempfile
import unittest
from pathlib import Path

from rerun_e4 import K, annotate, wait_for_quiet


class RerunE4Test(unittest.TestCase):
    def test_load_threshold(self):
        with tempfile.TemporaryDirectory() as directory:
            loadavg = Path(directory) / "loadavg"
            for load in (1.99, 2.0):
                loadavg.write_text(f"{load} 2.1 3.0 1/2 3\n")
                self.assertEqual(wait_for_quiet(loadavg, timeout=0), load)

    def test_annotations_use_the_correct_denominator_for_each_arm(self):
        arms = {"plain": 0, "dose-zero": 0}
        for k in K[1:]:
            arms[f"round-trip-k{k}"] = arms[f"value-copy-k{k}"] = k
        records = [
            {"schema": "wbb/v1", "experiment": "e4", "workload": "w1", "variant": arm,
             "metric": metric, "n": 30, "samples": [200 + k] * 30}
            for arm, k in arms.items()
            for metric in ("wall_ms", "cpu_ms", "sdk_gas", "commit_ms")
        ]
        log = "sai_dose_test.go:55: dose counts operations=5340 nonempty_values=3187\n"
        with self.assertRaisesRegex(ValueError, "expected all 48"):
            annotate(records[:-1], log, provisional=True)
        annotate(records, log, provisional=True)

        for record in records:
            self.assertTrue(record["provisional"])
            arm = record["variant"]
            k = arms[arm]
            self.assertEqual(record["k"], k)
            self.assertEqual(record["round_trips_added_per_sweep"], 5340 * k if arm.startswith("round-trip") else 0)
            self.assertEqual(record["value_copies_added_per_sweep"], 3187 * k if arm.startswith("value-copy") else 0)
            self.assertEqual(record["samples"], [200 + k] * 30)
        intervals = records[0]["bootstrap"]["intervals_ns"]
        for knob, count in (("round-trip", 5340), ("value-copy", 3187)):
            for bounds in intervals[knob].values():
                for bound in bounds:
                    self.assertAlmostEqual(bound, 1e6 / count)
