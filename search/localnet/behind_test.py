"""The arithmetic of behind.py, and the check that the stream was used."""

import pathlib
import tempfile
import time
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

    def test_percentiles(self):
        values = [float(n) for n in range(1, 31)]
        self.assertEqual((behind.rank(values, 90), behind.rank(values, 99)), (27, 30))
        self.assertEqual(behind.rank([5.0], 99), 5)
        many = [float(n) for n in range(1, 201)]
        self.assertEqual(behind.rank(many, 99), 198)

    def test_commit_lines(self):
        line = '{"level":"info","event":"block_committed","schema":"x","height":42,"round":0}\n'
        self.assertEqual(behind.committed(line), 42)
        self.assertIsNone(behind.committed('{"event":"rpc_summary","height":42}\n'))
        self.assertIsNone(behind.committed("listening\n"))

    def test_the_log_is_read_as_it_grows(self):
        with tempfile.NamedTemporaryFile("w") as log:
            line = '{{"event":"block_committed","height":{}}}\n'
            log.write(line.format(1))
            log.flush()
            commits = behind.Commits(pathlib.Path(log.name))
            commits.start()
            time.sleep(0.2)
            log.write(line.format(2)[:20])
            log.flush()
            time.sleep(0.2)
            log.write(line.format(2)[20:] + line.format(3))
            log.flush()
            end = time.monotonic() + 5
            while 3 not in commits.times and time.monotonic() < end:
                time.sleep(0.01)
            commits.on = False
            commits.join()
        self.assertEqual(sorted(commits.times), [2, 3])

    def test_the_disk_of_this_directory(self):
        with tempfile.TemporaryDirectory(dir=pathlib.Path(__file__).parent) as folder:
            disk = behind.Disk(pathlib.Path(folder))
            disk.start()
            disk.on = False
            disk.join()
        self.assertIn("busy_percent", disk.summary())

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
