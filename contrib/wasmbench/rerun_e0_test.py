from pathlib import Path
import tempfile
import unittest

from rerun_e0 import wait_for_quiet


class QuietWindowTests(unittest.TestCase):
    def test_load_below_two_is_quiet(self):
        with tempfile.TemporaryDirectory() as tmp:
            loadavg = Path(tmp) / "loadavg"
            loadavg.write_text("1.99 3.00 4.00 1/100 1000\n")
            self.assertTrue(wait_for_quiet(loadavg, timeout=0))

    def test_load_at_two_is_provisional_at_deadline(self):
        with tempfile.TemporaryDirectory() as tmp:
            loadavg = Path(tmp) / "loadavg"
            loadavg.write_text("2.00 3.00 4.00 1/100 1000\n")
            self.assertFalse(wait_for_quiet(loadavg, timeout=0))


if __name__ == "__main__":
    unittest.main()
