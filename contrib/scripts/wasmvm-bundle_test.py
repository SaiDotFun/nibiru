"""Run: python3 contrib/scripts/wasmvm-bundle_test.py"""

import hashlib
import importlib.util
import pathlib
import tempfile
import unittest

SCRIPT = pathlib.Path(__file__).with_name("wasmvm-bundle.py")
spec = importlib.util.spec_from_file_location("bundle", SCRIPT)
bundle = importlib.util.module_from_spec(spec)
spec.loader.exec_module(bundle)


class BundleTest(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.root = pathlib.Path(folder.name, "repo")
        self.assets = pathlib.Path(folder.name, "assets")
        for path in (bundle.API, "contrib/scripts", "lib/wasmvm/wvm"):
            (self.root / path).mkdir(parents=True)
        self.assets.mkdir()
        (self.root / "lib/wasmvm/wvm/api.go").write_text(
            'const ExpectedVersion = "1.6.0"\n'
            'const BuildMetadataPrefix = "+wasmvm."\n')
        self.write_assets("1.6.0+wasmvm.singlepass")

    def write_assets(self, version):
        lines = []
        for name in sorted(set(bundle.SHARED) | bundle.STATIC):
            offset, magic = bundle.SHARED.get(name, (0, b""))
            data = b"\0" * offset + magic + name.encode() + version.encode()
            (self.assets / name).write_bytes(data)
            lines.append(f"{hashlib.sha256(data).hexdigest()}  {name}\n")
        (self.assets / "checksums.txt").write_text("".join(lines))

    def assert_refused(self, text):
        self.assertIn(text, "\n".join(bundle.install(self.root, self.assets)))
        self.assertEqual(list((self.root / bundle.API).iterdir()), [])
        self.assertFalse((self.root / bundle.MANIFEST).exists())

    def test_install_then_check(self):
        self.assertEqual(bundle.install(self.root, self.assets), [])
        self.assertEqual(bundle.check(self.root), [])

    def test_check_finds_one_replaced_library(self):
        bundle.install(self.root, self.assets)
        path = self.root / bundle.API / "libwasmvm.aarch64.so"
        path.write_bytes(path.read_bytes() + b"x")
        self.assertEqual(bundle.check(self.root),
                         ["libwasmvm.aarch64.so: digest differs from the manifest"])

    def test_old_abi_is_refused(self):
        self.write_assets("1.5.10-nibiru.1")
        self.assert_refused("libwasmvm.dylib: does not contain ABI 1.6.0+wasmvm.")

    def test_changed_static_library_is_refused(self):
        (self.assets / "libwasmvm_muslc.x86_64.a").write_bytes(b"other")
        self.assert_refused("libwasmvm_muslc.x86_64.a: digest differs")

    def test_swapped_platforms_are_refused(self):
        x86, arm = "libwasmvm.x86_64.so", "libwasmvm.aarch64.so"
        manifest = self.assets / "checksums.txt"
        a, b = (self.assets / x86).read_bytes(), (self.assets / arm).read_bytes()
        (self.assets / x86).write_bytes(b)
        (self.assets / arm).write_bytes(a)
        text = manifest.read_text().replace(x86, "TMP").replace(arm, x86)
        manifest.write_text(text.replace("TMP", arm))
        self.assert_refused(f"{arm}: wrong platform")

    def test_missing_asset_is_refused(self):
        (self.assets / "libwasmvm.dylib").unlink()
        self.assert_refused("libwasmvm.dylib: missing")


if __name__ == "__main__":
    unittest.main()
