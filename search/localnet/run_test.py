"""The checks of run.py that would hide a failure if they were wrong."""

import pathlib
import sys
import tempfile
import types
import unittest

import run


def ranges(*pairs):
    return [{"min_height": str(a), "max_height": str(b)} for a, b in pairs]


class Checks(unittest.TestCase):
    def setUp(self):
        work = tempfile.TemporaryDirectory()
        self.addCleanup(work.cleanup)
        options = types.SimpleNamespace(work=pathlib.Path(work.name), listen=1)
        self.run_ = run.Run(options)

    def covered(self, **report):
        self.run_.service_result = lambda method: report
        return bool(self.run_.covered(10))

    def test_every_index_must_hold_every_height(self):
        full, short = ranges((1, 10)), ranges((1, 9))
        self.assertTrue(self.covered(coverage=full))
        self.assertTrue(self.covered(coverage=full, evm_coverage=full))
        self.assertFalse(self.covered(coverage=short))
        self.assertFalse(self.covered(coverage=full, evm_coverage=short))
        self.assertFalse(self.covered(coverage=full, evm_coverage=[]))
        self.assertFalse(self.covered(coverage=ranges((1, 4), (6, 10))))
        self.assertFalse(self.covered(coverage=ranges((2, 10))))

    def test_a_failed_program_fails_the_run(self):
        python = sys.executable
        self.assertIn("fine", self.run_.tool("good", python, "-c", "print('fine')"))
        bad = "print('3 differ'); raise SystemExit(1)"
        self.run_.step("compare", lambda: self.run_.tool("bad", python, "-c", bad))
        self.run_.step("next", lambda: "still runs")
        self.assertEqual(self.run_.failed, ["compare"])

    def test_a_missing_comparison_program_fails(self):
        self.run_.options.searchbench = pathlib.Path("/nowhere/searchbench")
        self.run_.step("random comparison", self.run_.random_comparison)
        self.assertEqual(self.run_.failed, ["random comparison"])
        # A program that succeeds without comparing anything.
        self.run_.options.searchbench = pathlib.Path("/bin/true")
        self.run_.options.node = self.run_.options.node_evm = "http://127.0.0.1:1"
        with self.assertRaisesRegex(RuntimeError, "no request counts for tx, "):
            self.run_.random_comparison()

    def test_every_method_must_have_matches_and_no_difference(self):
        def report(matched=30, different=0, names=run.METHODS):
            # The format of requireMatches in search/bench/live.go.
            line = "method %-26s %6d calls %6d with matches %6d errors %6d different %6d known"
            rows = [line % (name, 700, matched, 3, different, 2) for name in names]
            texts = "eth_ errors with the same code and another text: 6"
            return "\n".join(["heights 1 to 9: 40 receipts", texts, *rows]) + "\n"

        summary = (
            "6300 calls of 9 methods, 18 with a known difference, "
            "6 eth_ errors with another text"
        )
        self.assertEqual(run.read_counts(report()), summary)
        for bad in (report(matched=0), report(different=1), report(names=run.METHODS[:-1]), ""):
            with self.assertRaises(RuntimeError):
                run.read_counts(bad)

    def test_waiting_ends(self):
        with self.assertRaises(TimeoutError):
            run.wait_for("nothing", 0.1, lambda: None)
        with self.assertRaises(run.chain.NotLocalnet):
            run.wait_for("the node", 5, lambda: run.chain.loopback("http://example.com"))


if __name__ == "__main__":
    unittest.main()
