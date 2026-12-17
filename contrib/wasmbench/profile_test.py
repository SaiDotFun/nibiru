import importlib.util
import io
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
 keeper.test  123/123  1.123456792:  7101 [unknown] (/tmp/perf-123.map)
"""
        stacks = list(profile.fold(io.StringIO(stack_script), io.StringIO(leaf_script),
                                   [(1_123_456_789, 1_123_456_793, "123", "123")]))
        self.assertEqual(stacks, [
            (0, ("[truncated]", "[anon-exec 7100 [unknown]]")),
            (0, ("runtime.goexit.abi0", "runtime.cgocallback")),
            (0, ("[truncated]", "[unknown]")),
        ])

    def test_jit_only_uses_sampled_ip_and_positive_ranges(self):
        ranges = io.BytesIO(b"7000 40 function\n7040 10 glue\n")
        jit = profile.jit_lookup(io.StringIO(f"WBB_JIT 0 0 {len(ranges.getvalue())}\n"), ranges, 1)
        maps = [(0x7000, 0x7100, True)]
        for addr, bucket in [("7001", "b1"), ("7040", "b2"), ("7050", "unresolved_exec")]:
            frame = profile.FRAME.match(f"{addr} named (/tmp/perf-42.map)")
            self.assertEqual(profile.classify((profile.frame_name(frame, maps, jit[0]),)), bucket)
        self.assertEqual(profile.classify(("[anon-exec 7001 named]", "[unknown]")), "unclassified")

    def test_v2_json_and_callback_bookkeeping(self):
        self.assertEqual(profile.classify((API + "cQueryExternal", "encoding/json/v2.Marshal",
                                          "encoding/json/jsontext.(*Encoder).WriteToken")), "b3_go_json")
        self.assertEqual(profile.classify((API + "cNext", KEEPER + "GasConsumed")), "b3_cgo_callbacks")
        self.assertEqual(profile.classify(("cGet", "_cgo_wait_runtime_init_done")), "b3_cgo_callbacks")
        self.assertEqual(profile.classify((API + "cQueryExternal", "runtime.cgocall",
                                           "libwasmvm!wasmer_vm_call", "[wasmer-glue]")), "b2")

    def test_window_requires_one_thread(self):
        log = io.StringIO("WBB_PROFILE start 1 42 42\nWBB_PROFILE stop 2 42 43\n")
        with self.assertRaisesRegex(ValueError, "changed OS threads"):
            profile.read_windows(log, pilot=False)


if __name__ == "__main__":
    unittest.main()
