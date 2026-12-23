"""The arithmetic of behind.py, and the check that the stream was used."""

import pathlib
import tempfile
import unittest

import behind
import run


class Checks(unittest.TestCase):
    def test_shares_of_the_time(self):
        # A block each second. One service has it 0.1 s later, the other after
        # the next one, 1.5 s later.
        node = {h: float(h) for h in range(10, 15)}
        quick = behind.compare(node, {h: t + 0.1 for h, t in node.items()}, list(node))
        self.assertEqual((quick["median_ms"], quick["max_ms"]), (100, 100))
        self.assertAlmostEqual(quick["behind"][1], 0.5 / 4.1, places=3)
        self.assertAlmostEqual(sum(quick["behind"].values()), 1, places=2)
        slow = behind.compare(node, {h: t + 1.5 for h, t in node.items()}, list(node))
        self.assertEqual(slow["median_ms"], 1500)
        self.assertNotIn(0, slow["behind"])
        # Two behind in the first half of each of the last four seconds.
        self.assertAlmostEqual(slow["behind"][2], 2 / 5.5, places=3)

    def test_a_service_can_be_first(self):
        # Both polls take time, so the service can seem to be ahead of the node.
        result = behind.compare({1: 1.0, 2: 2.0}, {1: 0.99, 2: 2.0}, [1, 2])
        self.assertEqual(result["behind"], {0: 1.0})

    def test_the_stream_must_be_in_use_at_the_end(self):
        with tempfile.TemporaryDirectory() as folder:
            log = pathlib.Path(folder) / "service.log"

            def use(*lines):
                log.write_text("\n".join(("listening on 127.0.0.1:1", *lines)))
                return run.stream_use(log)

            start = "block stream: in use from height 5"
            left = "block stream: closed. Continuing over RPC from height 9"
            self.assertEqual(use(start), "in use at the end, left 0 times")
            self.assertEqual(use(start, left, start), "in use at the end, left 1 times")
            for lines in [(), (left,), (start, left)]:
                with self.assertRaises(RuntimeError):
                    use(*lines)


if __name__ == "__main__":
    unittest.main()
