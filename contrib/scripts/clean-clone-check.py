#!/usr/bin/env python3
"""Clone one commit, build it with `go build -tags pebbledb`, and commit blocks.

New node homes use Pebble, which only that tag compiles in. The clone gets no
LD_LIBRARY_PATH and no CGO flags, so the node must find the libwasmvm
that is committed beside the Go code. One offline validator with a new,
disposable key and no peers commits empty blocks. The check sends no
transactions, and every listener uses a free local port.

  clean-clone-check.py --commit SHA --work NEW_DIR
  clean-clone-check.py --commit SHA --work NEW_DIR --libs DIR
      First commit the libwasmvm.*.so files of DIR in a scratch copy, then
      clone that copy. Use it to try libraries before they are published.
  CC=... clean-clone-check.py ... --goarch arm64 --runner 'qemu-aarch64 -L ROOT'
      Cross-compile with CC and start every node command through the runner.
"""

import argparse
import json
import os
import pathlib
import platform
import re
import shlex
import shutil
import socket
import subprocess
import sys
import time
import urllib.request

ROOT = pathlib.Path(__file__).resolve().parents[2]
API = "lib/wasmvm/internal/api"
CHAIN = "clean-clone-1"
HOST_ARCH = {"x86_64": "amd64", "aarch64": "arm64"}
LIBRARY = {"amd64": "libwasmvm.x86_64.so", "arm64": "libwasmvm.aarch64.so"}
# What `query wasm libwasmvm-version` must print. Update it with
# ExpectedVersion in lib/wasmvm/wvm/api.go. Reading that file here would accept
# a commit whose Go code and libraries are both old.
VERSION = "1.6.0"


def clean_env(goarch: str, environ: dict[str, str]) -> dict[str, str]:
    """Drop everything that could point the build or the node at a library."""
    env = {k: v for k, v in environ.items()
           if not k.startswith(("LD_", "LIBRARY_PATH", "QEMU_", "CGO_", "NIBID_", "NIBIRU_"))}
    # Go reads saved settings for empty variables too, unless GOENV is off.
    env.update(GOARCH=goarch, CGO_ENABLED="1", GOENV="off", GOFLAGS="", GOWORK="off")
    return env


def mapped_libraries(maps: str) -> set[str]:
    """Return the libwasmvm files in the text of /proc/PID/maps.

    Linux adds " (deleted)" if the file was replaced. Keep it, so that the name
    does not match the file that is there now.
    """
    return set(re.findall(r"(/\S*libwasmvm\S*(?: \(deleted\))?)$", maps, re.M))


def check_library(repo: pathlib.Path, goarch: str, mapped: set[str]) -> None:
    """Require one mapped library: the one committed for goarch, unchanged."""
    name = f"{API}/{LIBRARY[goarch]}"
    if mapped != {str(repo / name)}:
        raise RuntimeError(f"the node did not load only {name} of the clone")
    git = ["git", "-C", str(repo)]
    if run([*git, "hash-object", "--no-filters", name]) != run([*git, "rev-parse", f"HEAD:{name}"]):
        raise RuntimeError(f"{name} differs from the commit")


def free_port() -> int:
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]


def run(args: list[str], **kwargs) -> str:
    """Run a command and return stdout. Show its output if it fails."""
    done = subprocess.run(args, capture_output=True, text=True, **kwargs)
    if done.returncode:
        raise RuntimeError(f"exit {done.returncode}: {shlex.join(args)[:300]}\n"
                           f"{done.stdout[-2000:]}{done.stderr[-4000:]}")
    return done.stdout


def clone(source: str, commit: str, target: pathlib.Path) -> None:
    run(["git", "clone", "-q", "--no-checkout", "--no-hardlinks", source, str(target)])
    run(["git", "-C", str(target), "checkout", "-q", "--detach", commit])


def with_libraries(source: str, commit: str, libs: pathlib.Path,
                   target: pathlib.Path) -> str:
    """Commit the given shared libraries on top of commit in a scratch copy."""
    clone(source, commit, target)
    for library in sorted(libs.glob("libwasmvm.*.so")):
        shutil.copyfile(library, target / API / library.name)
        print("overlay", library.name, run(["sha256sum", str(library)]).split()[0])
    git = ["git", "-C", str(target), "-c", "user.name=check", "-c", "user.email=check@localhost"]
    run([*git, "commit", "-qam", "Overlay libwasmvm for a local check"])
    return run([*git, "rev-parse", "HEAD"]).strip()


class Node:
    def __init__(self, command: list[str], home: pathlib.Path, env: dict[str, str]):
        self.command, self.home, self.env = command, home, env
        self.rpc = f"127.0.0.1:{free_port()}"

    def cli(self, *args: str) -> str:
        return run([*self.command, *args, "--home", str(self.home)], env=self.env)

    def get(self, path: str) -> dict:
        with urllib.request.urlopen(f"http://{self.rpc}/{path}", timeout=5) as reply:
            return json.load(reply)["result"]

    def setup(self) -> None:
        test = ("--keyring-backend", "test")
        self.cli("init", "check", "--chain-id", CHAIN)
        self.cli("keys", "add", "validator", *test)
        address = self.cli("keys", "show", "validator", "-a", *test).strip()
        self.cli("genesis", "add-genesis-account", address, "100000000000000unibi")
        path = self.home / "config/genesis.json"
        genesis = json.loads(path.read_text())
        genesis["app_state"]["sudo"]["sudoers"]["root"] = address
        path.write_text(json.dumps(genesis))
        self.cli("genesis", "gentx", "validator", "900000000unibi", "--chain-id", CHAIN, *test)
        self.cli("genesis", "collect-gentxs")
        app = self.home / "config/app.toml"
        app.write_text(re.sub(r"(?m)^enable = true", "enable = false", app.read_text()))
        config = self.home / "config/config.toml"
        config.write_text(re.sub(r'(?m)^pprof_laddr = .*', 'pprof_laddr = ""', config.read_text()))

    def start(self, log) -> subprocess.Popen:
        return subprocess.Popen(
            [*self.command, "start", "--home", str(self.home),
             "--rpc.laddr", f"tcp://{self.rpc}",
             "--p2p.laddr", f"tcp://127.0.0.1:{free_port()}", "--p2p.pex=false",
             "--minimum-gas-prices", "0unibi"],
            env=self.env, stdout=log, stderr=subprocess.STDOUT)

    def wait_height(self, height: int, process: subprocess.Popen, deadline: float) -> dict:
        while time.time() < deadline:
            if process.poll() is not None:
                raise RuntimeError(f"node exited {process.returncode}")
            try:
                sync = self.get("status")["sync_info"]
                if int(sync["latest_block_height"]) >= height:
                    return sync
            except (OSError, KeyError, ValueError):
                pass
            time.sleep(1)
        raise RuntimeError(f"no block {height} before the deadline")


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__,
                                     formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--commit", required=True)
    parser.add_argument("--work", required=True, type=pathlib.Path)
    parser.add_argument("--source", default=str(ROOT))
    parser.add_argument("--libs", type=pathlib.Path)
    parser.add_argument("--goarch", default=HOST_ARCH.get(platform.machine()))
    parser.add_argument("--runner", default="")
    parser.add_argument("--blocks", type=int, default=10)
    parser.add_argument("--tags", default="pebbledb", help="Go build tags")
    parser.add_argument("--timeout", type=int, default=90, help="seconds for the node")
    args = parser.parse_args()

    work = args.work.absolute()
    work.mkdir(parents=True)  # Must be new: an old clone would not be clean.
    source, commit = args.source, args.commit
    if args.libs:
        commit = with_libraries(source, commit, args.libs, work / "overlay")
        source = str(work / "overlay")
    repo, binary = work / "clone", work / "nibiru"
    clone(source, commit, repo)
    print("clone", run(["git", "-C", str(repo), "rev-parse", "HEAD"]).strip())
    env = clean_env(args.goarch, dict(os.environ))
    run(["go", "build", "-tags", args.tags, "-o", str(binary), "./x/cli"], cwd=repo, env=env)
    print("tags", repr(args.tags))
    print("status", repr(run(["git", "-C", str(repo), "status", "--short"])))
    print("binary", run(["file", "-b", str(binary)]).strip())

    node = Node([*shlex.split(args.runner), str(binary)], work / "home", env)
    version = node.cli("query", "wasm", "libwasmvm-version").strip()
    print("libwasmvm", version)
    if version != VERSION:
        raise RuntimeError(f"libwasmvm version is {version!r}, not {VERSION!r}")
    node.setup()
    log_path = work / "node.log"
    with log_path.open("w") as log:
        process = node.start(log)
        try:
            deadline = time.time() + args.timeout
            node.wait_height(1, process, deadline)
            libraries = mapped_libraries(pathlib.Path(f"/proc/{process.pid}/maps").read_text())
            print("loaded", sorted(libraries))
            check_library(repo, args.goarch, libraries)
            sync = node.wait_height(args.blocks, process, deadline)
            if not sync["latest_app_hash"]:
                raise RuntimeError("empty app hash")
            if node.get("net_info")["n_peers"] != "0":
                raise RuntimeError("the offline node has a peer")
            for height in range(1, args.blocks + 1):
                if txs := node.get(f"block?height={height}")["block"]["data"]["txs"]:
                    raise RuntimeError(f"block {height} has {len(txs)} transactions")
            print("height", sync["latest_block_height"], "app hash", sync["latest_app_hash"])
        finally:
            process.terminate()
            try:
                print("node exit", process.wait(30))
            except subprocess.TimeoutExpired:
                process.kill()
                print("node killed after 30 s")
    print("PASS", args.goarch)


if __name__ == "__main__":
    try:
        main()
    except RuntimeError as error:
        print("FAIL", error, file=sys.stderr)
        sys.exit(1)
