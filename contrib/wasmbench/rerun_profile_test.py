import importlib.util
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest

spec = importlib.util.spec_from_file_location("rerun_profile", Path(__file__).with_name("rerun-profile.py"))
rerun = importlib.util.module_from_spec(spec)
spec.loader.exec_module(rerun)


class RerunTest(unittest.TestCase):
    def test_observations_require_complete_samples(self):
        with tempfile.TemporaryDirectory() as directory:
            log = Path(directory) / "sweep.log"
            artifacts = {name: f"{i:064x}" for i, name in enumerate(rerun.ARTIFACT_NAMES)}
            log.write_text(
                "".join(f"    fixture_test.go:1: artifact {name} bytes=2 sha256={digest}\n"
                        for name, digest in artifacts.items())
                + "store=pebble " + " ".join(f"{name}={'0' * 64}" for name in ("events", "perp", "vault", "trader"))
                + "\nWBB_SWEEP sample=0 wall_ns=25 caller_user_ns=20 caller_system_ns=3 offcpu_ns=2 alloc_bytes=0\nPASS\n"
            )
            _, rows, loaded = rerun.observations(log, 1)
            self.assertEqual(rows, [(0, 25, 20, 3, 2, 0)])
            self.assertEqual(loaded, artifacts)
            with self.assertRaises(ValueError):
                rerun.observations(log, 2)
            with log.open("a") as stream:
                stream.write(f"    fixture_test.go:1: artifact oracle.wasm bytes=3 sha256={'0' * 64}\n")
            with self.assertRaisesRegex(ValueError, "duplicate Wasm artifact"):
                rerun.observations(log, 1)

    def test_pin_inputs_survives_source_replacement(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            wasm = root / "shared"
            wasm.mkdir()
            keeper = root / "keeper.test"
            keeper.write_bytes(b"binary")
            for name in rerun.ARTIFACT_NAMES:
                (wasm / name).write_bytes(name.encode())
            args = SimpleNamespace(artifacts=wasm, keeper=keeper)
            rerun.pin_inputs(args, root)
            keeper.write_bytes(b"replacement binary")
            (wasm / "perp.wasm").write_bytes(b"replacement Wasm")
            self.assertEqual(args.keeper.read_bytes(), b"binary")
            self.assertEqual((args.artifacts / "perp.wasm").read_bytes(), b"perp.wasm")
            self.assertEqual(args.artifact_sha256["perp.wasm"], rerun.sha(args.artifacts / "perp.wasm"))

    def test_gc_pair_uses_process_medians_and_keeps_samples(self):
        pair = rerun.gc_pair([2, 20, 300], [3, 4, 200])
        self.assertEqual(pair["delta_ms"], 16)
        self.assertEqual(pair["gogc_100"]["samples"], [2, 20, 300])
        self.assertEqual(pair["gogc_off"]["median"], 4)


if __name__ == "__main__":
    unittest.main()
