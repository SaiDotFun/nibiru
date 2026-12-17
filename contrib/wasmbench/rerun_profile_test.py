import importlib.util
from pathlib import Path
import tempfile
import unittest

spec = importlib.util.spec_from_file_location("rerun_profile", Path(__file__).with_name("rerun-profile.py"))
rerun = importlib.util.module_from_spec(spec)
spec.loader.exec_module(rerun)


class RerunTest(unittest.TestCase):
    def test_observations_require_complete_samples(self):
        with tempfile.TemporaryDirectory() as directory:
            log = Path(directory) / "sweep.log"
            log.write_text(
                "store=pebble " + " ".join(f"{name}={'0' * 64}" for name in ("events", "perp", "vault", "trader"))
                + "\nWBB_SWEEP sample=0 wall_ns=25 caller_user_ns=20 caller_system_ns=3 offcpu_ns=2 alloc_bytes=0\nPASS\n"
            )
            self.assertEqual(rerun.observations(log, 1)[1], [(0, 25, 20, 3, 2, 0)])
            with self.assertRaises(ValueError):
                rerun.observations(log, 2)

    def test_gc_pair_uses_process_medians_and_keeps_samples(self):
        pair = rerun.gc_pair([2, 20, 300], [3, 4, 200])
        self.assertEqual(pair["delta_ms"], 16)
        self.assertEqual(pair["gogc_100"]["samples"], [2, 20, 300])
        self.assertEqual(pair["gogc_off"]["median"], 4)


if __name__ == "__main__":
    unittest.main()
