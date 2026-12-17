import importlib.util
import io
import json
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

spec = importlib.util.spec_from_file_location("wasmbench_profile", Path(__file__).with_name("profile.py"))
profile = importlib.util.module_from_spec(spec)
spec.loader.exec_module(profile)

API = "github.com/NibiruChain/nibiru/v2/lib/wasmvm/internal/api."
KEEPER = "github.com/NibiruChain/nibiru/v2/x/wasm/keeper.Keeper."
STORE = "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/gaskv.(*Store).Get"


class ProfileTest(unittest.TestCase):
    def test_bucket_markers(self):
        cases = {
            "b1": ("[truncated]", API + "cQueryExternal", "libwasmvm!execute", "[wasm-function]"),
            "b2": ("runtime.cgocall", "libwasmvm!wasmer_vm_call", "libwasmvm!memcpy"),
            "unresolved_leaf": ("libwasmvm!execute", "[unknown]"),
            "b3_cgo_callbacks": (API + "cGet", API + "newUnmanagedVector", "runtime.memmove"),
            "b4": (API + "cGet", STORE, "runtime.mallocgcSmallNoscan"),
            "b5": (KEEPER + "EndBlocker", STORE, "runtime.memmove"),
            "b6": (API + "cGet", STORE, "runtime.gcAssistAlloc"),
            "unclassified": ("[truncated]", "runtime.memmove"),
        }
        for bucket, stack in cases.items():
            with self.subTest(bucket=bucket):
                self.assertEqual(profile.classify(stack), bucket)

    def test_libwasmvm_json_and_callback_direction(self):
        self.assertEqual(
            profile.classify(("github.com/NibiruChain/nibiru/v2/lib/wasmvm.(*VM).Execute",
                              "encoding/json.Marshal", "runtime.memmove")),
            "b3_go_json",
        )
        self.assertEqual(
            profile.classify((API + "cQueryExternal", "runtime.cgocall", "libwasmvm!execute")),
            "b2",
        )

    def test_empty_dwarf_chain_recovers_sampled_ip(self):
        stack_script = """\
 keeper.test  123/123  1.123456788: PERF_RECORD_MMAP2 123/123: [0x7000(0x101) @ 0x7000 00:00 0 0]: r-xp //anon
 keeper.test  123/123  1.123456789:

 keeper.test  123/125  1.123456790:
              400005 runtime.gcAssistAlloc (/keeper.test)

 keeper.test  123/123  1.123456791:
              400001 runtime.cgocallback (/keeper.test)
              400002 runtime.goexit.abi0 (/keeper.test)

 keeper.test  123/123  1.123456792:
"""
        leaf_script = """\
 keeper.test  123/123  1.123456789:  7100 [unknown] (/tmp/perf-123.map)
 keeper.test  123/123  1.123456791:  400001 runtime.cgocallback (/keeper.test)
 keeper.test  123/123  1.123456792:  7101 [unknown] (/tmp/perf-123.map)
"""
        stacks = list(profile.fold(io.StringIO(stack_script), io.StringIO(leaf_script),
                                   [(1_123_456_789, 1_123_456_793, "123", "123")]))
        self.assertEqual(stacks, [
            (0, ("[truncated]", "[anon-exec 7100 [unknown]]")),
            (0, ("runtime.goexit.abi0", "runtime.cgocallback")),
            (0, ("[truncated]", "[unknown-ip 7101 [unknown]]")),
        ])

    def test_offline_fold_checks_live_sampled_ip_before_caller(self):
        # The same address is a function, unmapped, and then a trampoline.
        # Perf omitted all MMAP2 records and retained the native caller.
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            traces = []
            leaves = []
            for tick, addr in [(10, "7001 [unknown] ([unknown])"),
                               (20, "7001 [unknown] ([unknown])"),
                               (30, "7001 [unknown] ([unknown])"),
                               (40, "1001 execute (/libwasmvm.so)")]:
                header = f" keeper.test  123/123  1.{tick:09}:"
                traces.append(f"{header}\n            1001 execute (/libwasmvm.so)\n")
                leaves.append(f"{header} {addr}\n")
            (root / "stacks").write_text("".join(traces))
            (root / "leaves").write_text("".join(leaves))
            (root / "log").write_text("WBB_PROFILE start 1000000000 123 123\n"
                                      "WBB_PROFILE stop 1000000050 123 123\n")
            (root / "jit").write_text("A 1000000005 0 1\n7000 20 function\n"
                                      "F 1000000015 0\nA 1000000025 1 1\n7000 20 glue\n")
            summary = json.loads(subprocess.check_output([
                sys.executable, str(Path(profile.__file__)), "fold",
                *(str(root / name) for name in ("stacks", "leaves", "log", "folded")),
                "--jit-ranges", str(root / "jit"),
            ]))
            self.assertEqual(summary["runs"][0], dict(samples=4, b1=1, b2=1, b1_upper=2, b2_upper=3,
                                                       jit_glue=1, unresolved_leaf=1, truncated=4))

    def test_v2_json_and_callback_bookkeeping(self):
        self.assertEqual(profile.classify((API + "cQueryExternal", "encoding/json/v2.Marshal",
                                          "encoding/json/jsontext.(*Encoder).WriteToken")), "b3_go_json")
        self.assertEqual(profile.classify((API + "cNext", KEEPER + "GasConsumed")), "b3_cgo_callbacks")
        self.assertEqual(profile.classify(("cGet", "_cgo_wait_runtime_init_done")), "b3_cgo_callbacks")
        self.assertEqual(profile.classify((API + "cQueryExternal", "runtime.cgocall",
                                           "libwasmvm!wasmer_vm_call", "[wasmer-glue]")), "jit_glue")
        self.assertEqual(profile.classify((API + "cNext", "[unknown-ip 7000 missing]")), "unresolved_leaf")
        self.assertEqual(profile.classify(("libwasmvm!execute", "libc.memcpy")), "unclassified")

    def test_window_requires_one_thread(self):
        log = io.StringIO("WBB_PROFILE start 1 42 42\nWBB_PROFILE stop 2 42 43\n")
        with self.assertRaisesRegex(ValueError, "changed OS threads"):
            profile.read_windows(log, pilot=False)


if __name__ == "__main__":
    unittest.main()
