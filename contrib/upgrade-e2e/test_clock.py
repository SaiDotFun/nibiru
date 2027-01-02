"""Exercise the clock with an append-only log and three linked RPC responses."""

import itertools
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

from clock_blocks import measure, watch


def commit(height, boot, key):
    return (
        f"INF Committed block module=consensus boot_id={boot} height={height} "
        f"event=block_committed app_hash={key * 64}\n"
    )


class TestClock(unittest.TestCase):
    def setUp(self):
        self.blocks = []
        for h, key in enumerate("ABC", 5):
            header = dict(
                height=str(h), chain_id="test", app_hash=key * 64,
                last_block_id=dict(hash=str(h - 1) * 64),
            )
            self.blocks.append(dict(block_id=dict(hash=str(h) * 64), block=dict(header=header)))

        with tempfile.TemporaryDirectory() as tmp:
            log = Path(tmp) / "node"
            output = Path(tmp) / "samples.jsonl"
            log.touch()
            chunks = iter([
                commit(4, "first", "a").rstrip(),
                "\nINF warming Wasm module cache\n",
                "INF Wasm module cache warmup ended early\n"
                "INF Completed ABCI Handshake - CometBFT and App are synced "
                f"module=consensus appHeight=4 appHash={'B' * 64}\n",
                "".join(commit(h, "next", "c") for h in range(6, 16)),
            ])

            def append(_):
                chunk = next(chunks)
                with log.open("a") as stream:
                    stream.write(chunk)
                if "height=15 " in chunk:
                    output.with_suffix(".end").touch()

            ticks = itertools.count(0, 1_000_000_000)
            with patch("clock_blocks.time.sleep", append), patch(
                "clock_blocks.time.monotonic_ns", side_effect=ticks
            ):
                watch(log, output)
            self.rows = list(map(json.loads, output.read_text().splitlines()))

    def test_replayed_upgrade(self):
        result = measure(self.rows, self.blocks, 5)
        self.assertEqual([r["kind"] for r in result["warmup"]], ["warm_start", "warm_early"])
        self.assertEqual(result["seconds_after_sync_then_each_commit"], [3] + [2] * 9)
        self.assertEqual(result["last_old_to_applied_u"]["seconds"], 7)
        self.assertEqual(result["last_old_to_first_live"], dict(
            seconds=10, min_log_seconds=8, max_log_seconds=12,
        ))

    def test_incomplete_or_duplicate(self):
        rows = self.rows
        for bad in (rows[1:], rows[:-1], rows + [rows[1]], rows[:4] + rows[5:]):
            with self.assertRaises(ValueError):
                measure(bad, self.blocks, 5)

    def test_invalid_observation(self):
        for i, changes in [
            (1, dict(previous_ns=100_000_000_000)),
            (4, dict(previous_ns=self.rows[1]["ns"])),
            (5, dict(height=5)),
            (5, dict(boot="first")),
            (5, dict(root="D" * 64)),
            (-1, dict(boot="first")),
        ]:
            rows = self.rows.copy()
            rows[i] = dict(rows[i], **changes)
            with self.subTest(index=i, changes=changes), self.assertRaises(ValueError):
                measure(rows, self.blocks, 5)

    def test_disconnected_headers(self):
        self.blocks[1]["block"]["header"]["last_block_id"]["hash"] = "D" * 64
        with self.assertRaises(ValueError):
            measure(self.rows, self.blocks, 5)
