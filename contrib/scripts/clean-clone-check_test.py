"""Run: python3 contrib/scripts/clean-clone-check_test.py"""

import importlib.util
import os
import pathlib
import subprocess
import sys
import tempfile
import unittest

SCRIPT = pathlib.Path(__file__).with_name("clean-clone-check.py")
spec = importlib.util.spec_from_file_location("check", SCRIPT)
check = importlib.util.module_from_spec(spec)
spec.loader.exec_module(check)

# Stands in for `go build`. It writes a node that maps one library, reports one
# version and serves 10 empty blocks, so the whole check runs without a build.
FAKE_GO = """#!/usr/bin/env python3
import os, pathlib, sys
if os.environ.get("FAKE_CHANGE"):
    with open(os.environ["FAKE_LIB"], "ab") as library:
        library.write(b"stale")
node = pathlib.Path(sys.argv[sys.argv.index("-o") + 1])
node.write_text(pathlib.Path(__file__).with_name("node").read_text())
node.chmod(0o755)
"""
FAKE_NODE = """#!/usr/bin/env python3
import http.server, json, mmap, os, pathlib, sys
args = sys.argv[1:]
home = pathlib.Path(args[args.index("--home") + 1], "config")
if args[:3] == ["query", "wasm", "libwasmvm-version"]:
    print(os.environ["FAKE_VERSION"])
elif args[0] == "init":
    home.mkdir(parents=True)
    (home / "genesis.json").write_text('{"app_state": {"sudo": {"sudoers": {}}}}')
    (home / "app.toml").touch()
    (home / "config.toml").touch()
elif args[0] == "start":
    with open(os.environ["FAKE_LIB"], "rb") as library:
        mapped = mmap.mmap(library.fileno(), 0, access=mmap.ACCESS_READ)
    class Handler(http.server.BaseHTTPRequestHandler):
        def do_GET(self):
            self.send_response(200)
            self.end_headers()
            self.wfile.write(json.dumps({"result": {
                "sync_info": {"latest_block_height": "10", "latest_app_hash": "AA"},
                "n_peers": "0", "block": {"data": {"txs": []}}}}).encode())
    host, port = args[args.index("--rpc.laddr") + 1].removeprefix("tcp://").split(":")
    http.server.HTTPServer((host, int(port)), Handler).serve_forever()
"""
LIBRARY = {"amd64": "libwasmvm.x86_64.so", "arm64": "libwasmvm.aarch64.so"}


class CleanCloneTest(unittest.TestCase):
    def test_environment_cannot_name_a_library(self):
        env = check.clean_env("arm64", {
            "LD_LIBRARY_PATH": "/x", "LD_PRELOAD": "/x", "CGO_LDFLAGS": "-L/x",
            "LIBRARY_PATH": "/x", "QEMU_LD_PREFIX": "/x", "QEMU_SET_ENV": "LD_LIBRARY_PATH=/x",
            "GOENV": "/x", "NIBIRU_HOME": "/x", "GOFLAGS": "-tags=sys_wasmvm",
            "CC": "zig", "PATH": "/bin"})
        self.assertEqual(env, {"CC": "zig", "PATH": "/bin", "GOARCH": "arm64", "GOENV": "off",
                               "CGO_ENABLED": "1", "GOFLAGS": "", "GOWORK": "off"})

    def test_mapped_libraries(self):
        maps = ("7f00-7f01 r-xp 0 08:10 5   /a/libwasmvm.x86_64.so\n"
                "7f01-7f02 r--p 0 08:10 5   /a/libwasmvm.x86_64.so\n"
                "7f02-7f03 r-xp 0 08:10 6   /usr/lib/libc.so.6\n")
        self.assertEqual(check.mapped_libraries(maps), {"/a/libwasmvm.x86_64.so"})

    def test_replaced_library_is_not_the_library_of_the_clone(self):
        self.assertEqual(check.mapped_libraries("7f00-7f01 r-xp 0 08:10 5 /a/libwasmvm.so (deleted)\n"),
                         {"/a/libwasmvm.so (deleted)"})


class WholeCheckTest(unittest.TestCase):
    """Run the script itself for both architectures. Only Go and the node are fake."""

    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.root = pathlib.Path(folder.name).resolve()
        tools = self.root / "bin"
        tools.mkdir()
        for name, text in (("go", FAKE_GO), ("node", FAKE_NODE)):
            (tools / name).write_text(text)
            (tools / name).chmod(0o755)
        self.source = self.root / "source"
        (self.source / check.API).mkdir(parents=True)
        for name in LIBRARY.values():
            (self.source / check.API / name).write_text(name)
        git = ["git", "-C", str(self.source), "-c", "user.name=t", "-c", "user.email=t@localhost"]
        for args in (["init", "-q"], ["add", "."], ["commit", "-qm", "libraries"]):
            subprocess.run([*git, *args], check=True)

    def check(self, goarch, version="1.6.0", library=None, change=""):
        work = pathlib.Path(tempfile.mkdtemp(dir=self.root)) / "work"
        library = library or work / "clone" / check.API / LIBRARY[goarch]
        env = {**os.environ, "PATH": f"{self.root / 'bin'}:{os.environ['PATH']}",
               "FAKE_VERSION": version, "FAKE_LIB": str(library).replace("WORK", str(work)),
               "FAKE_CHANGE": change}
        done = subprocess.run([sys.executable, str(SCRIPT), "--commit", "HEAD",
                               "--source", str(self.source), "--work", str(work),
                               "--goarch", goarch, "--timeout", "20"],
                              env=env, capture_output=True, text=True)
        return done.returncode, done.stdout + done.stderr

    def assert_refused(self, text, goarch, **kwargs):
        code, output = self.check(goarch, **kwargs)
        self.assertEqual(code, 1, output)
        self.assertIn(text, output)
        self.assertNotIn("PASS", output)

    def test_matching_library_passes(self):
        for goarch in LIBRARY:
            with self.subTest(goarch):
                code, output = self.check(goarch)
                self.assertEqual(code, 0, output)
                self.assertIn(f"PASS {goarch}", output)

    def test_other_version_is_refused(self):
        for goarch in LIBRARY:
            for version in ("1.5.10-nibiru.1", "1.6.0-rc.1", "11.6.0", ""):
                with self.subTest(goarch, version=version):
                    self.assert_refused("libwasmvm version", goarch, version=version)

    def test_library_outside_the_clone_is_refused(self):
        for goarch, name in LIBRARY.items():
            with self.subTest(goarch):
                self.assert_refused("did not load", goarch,
                                    library=self.source / check.API / name)

    def test_library_of_the_other_architecture_is_refused(self):
        for goarch, other in (("amd64", "arm64"), ("arm64", "amd64")):
            with self.subTest(goarch):
                self.assert_refused("did not load", goarch,
                                    library=f"WORK/clone/{check.API}/{LIBRARY[other]}")

    def test_library_that_differs_from_the_commit_is_refused(self):
        for goarch in LIBRARY:
            with self.subTest(goarch):
                self.assert_refused("differs from the commit", goarch, change="1")


if __name__ == "__main__":
    unittest.main()
