#!/usr/bin/env python3
"""Start and verify the local nodes used by history-replay."""

import argparse
import json
import os
import platform
import select
import signal
import socket
import subprocess
import sys
import time
from tempfile import mkdtemp
from contextlib import ExitStack
from datetime import datetime, timedelta, timezone
from pathlib import Path



def linux_identity(stat):
    return os.major(stat.st_dev), os.minor(stat.st_dev), stat.st_ino


def mapped_library(proc, library):
    identity = linux_identity(library.stat())
    rows = [row.split(maxsplit=5) for row in (proc / "maps").read_text().splitlines()]
    mappings = [row for row in rows if len(row) == 6 and Path(row[5]).name.startswith("libwasmvm.")]
    if not mappings:
        raise ValueError(f"{proc.name}: no libwasmvm in the process memory map")
    for row in mappings:
        device = tuple(int(part, 16) for part in row[3].split(":"))
        if row[5] != str(library) or (*device, int(row[4])) != identity:
            raise ValueError(f"{proc.name}: unexpected libwasmvm mapping: {' '.join(row)}")
    return identity


def listener_inode(port):
    address = f"0100007F:{port:04X}"
    rows = [row.split() for row in Path("/proc/net/tcp").read_text().splitlines()[1:]]
    listeners = [row[9] for row in rows if row[1] == address and row[3] == "0A"]
    if len(listeners) > 1:
        raise ValueError(f"multiple loopback listeners on port {port}")
    return listeners[0] if listeners else None


def verify_listener(proc, port, inode):
    for fd in (proc / "fd").iterdir():
        try:
            if os.readlink(fd) == f"socket:[{inode}]":
                return
        except FileNotFoundError:
            continue
    raise ValueError(f"{proc.name} does not own the loopback listener on port {port}")


def handshake(path):
    with path.open() as log:
        for line in log:
            try:
                event = json.loads(line)
            except json.JSONDecodeError:
                continue
            if event.get("message") == "ABCI Handshake App Info":
                return int(event["height"]), event["hash"]
    return None


def terminate(child):
    if child.poll() is None:
        child.terminate()
        try:
            child.wait(timeout=30)
        except subprocess.TimeoutExpired:
            child.kill()
            child.wait()


def start_node(stack, name, home, exe, library, port, log_dir):
    cache = home / "data/wasm/cache"
    if cache.is_symlink():
        raise ValueError(f"refusing a symbolic link at {cache}")
    if cache.exists():
        previous = Path(mkdtemp(prefix="cache-before-", dir=cache.parent))
        cache.rename(previous / "cache")
    cache.mkdir()
    if any(cache.iterdir()):
        raise ValueError(f"non-empty Wasm cache before launching: {cache}")
    cache_inode = cache.stat().st_ino

    env = {"HOME": str(Path.home()), "PATH": os.defpath, "LD_LIBRARY_PATH": str(library.parent), "GOMAXPROCS": "2"}
    version = json.loads(subprocess.check_output(
        [exe, "version", "--long", "--output", "json"], env=env, timeout=15))
    log_path = log_dir / f"{name}.log"
    log = stack.enter_context(log_path.open("xb"))
    child = subprocess.Popen(
        [exe, "start", "--home", home, "--rpc.laddr", f"tcp://127.0.0.1:{port}",
         "--app-db-backend", "goleveldb", "--db_backend", "goleveldb", "--log_format", "json"],
        stdin=subprocess.DEVNULL, stdout=log, stderr=subprocess.STDOUT, env=env)
    stack.callback(terminate, child)
    return child, log_path, cache_inode, version["commit"]


def attest(child, port, exe, library, manifest, log_path, sha256):
    proc = Path(f"/proc/{child.pid}")
    deadline = time.monotonic() + 90
    while time.monotonic() < deadline:
        if child.poll() is not None:
            raise ValueError(f"node exited during startup: {log_path}")
        baseline = handshake(log_path)
        listener = listener_inode(port)
        if baseline is not None and listener is not None:
            break
        time.sleep(0.25)
    else:
        raise TimeoutError(f"no handshake and listener for {log_path}")

    verify_listener(proc, port, listener)
    actual_exe = proc / "exe"
    if not actual_exe.samefile(exe):
        raise ValueError(f"{child.pid}: unexpected executable")
    identity = mapped_library(proc, library)
    lib_sha = sha256(library)
    if lib_sha != manifest["sha256"]:
        raise ValueError(f"{child.pid}: mapped library changed since manifest verification")
    return {
        "pid": child.pid,
        "rpc": f"http://127.0.0.1:{port}",
        "listener_inode": listener,
        "compiler": manifest["backend"],
        "executable": str(exe),
        "executable_sha256": sha256(actual_exe),
        "lib_sha256": lib_sha,
        "library": str(library),
        "library_device_inode": identity,
        "library_manifest": manifest,
        "baseline_height": baseline[0],
        "baseline_app_hash": baseline[1],
    }


def launch(args):
    from compiler_artifact import check_pair, sha256

    variants = ("singlepass", "cranelift")
    homes = dict(zip(variants, (args.singlepass_home.resolve(strict=True), args.cranelift_home.resolve(strict=True))))
    ports = dict(zip(variants, (args.singlepass_port, args.cranelift_port)))
    wasm_dirs = {name: home / "data/wasm" for name, home in homes.items()}
    if (homes["singlepass"].samefile(homes["cranelift"])
            or wasm_dirs["singlepass"].samefile(wasm_dirs["cranelift"])
            or len(set(ports.values())) != 2):
        raise ValueError("the replay requires distinct node homes and loopback ports")
    bins = {v: (args.bin_dir / v / "nibid").resolve(strict=True) for v in variants}
    if sha256(bins["singlepass"]) != sha256(bins["cranelift"]):
        raise ValueError("the node executables differ")
    arch = platform.machine()
    libraries = {v: bins[v].with_name(f"libwasmvm.{arch}.so").resolve(strict=True) for v in variants}
    manifests = check_pair(libraries)
    for port in ports.values():
        with socket.socket() as guard:
            guard.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
            guard.bind(("127.0.0.1", port))
    args.log_dir.mkdir()
    with ExitStack() as stack:
        children = {}
        nodes = []
        commits = set()
        for name in variants:
            child, log_path, cache_inode, commit = start_node(
                stack, name, homes[name], bins[name], libraries[name], ports[name], args.log_dir)
            children[name] = child
            commits.add(commit)
            info = attest(child, ports[name], bins[name], libraries[name], manifests[name], log_path, sha256)
            info.update(home=str(homes[name]), fresh_cache_inode=cache_inode)
            nodes.append(info)
        if len(commits) != 1 or len(next(iter(commits))) != 40:
            raise ValueError("the executables do not identify the same source commit")
        baselines = {(n["baseline_height"], n["baseline_app_hash"]) for n in nodes}
        if len(baselines) != 1:
            raise ValueError(f"node starting commitments differ: {baselines}")
        if len({n["executable_sha256"] for n in nodes}) != 1:
            raise ValueError("the running executables differ")

        height, app_hash = baselines.pop()
        start = datetime.now(timezone.utc)
        deadline = start + timedelta(seconds=args.seconds)
        session = dict(
            chain_id=args.chain_id, reference=args.reference, machine=args.machine, arch=arch,
            nibiru_commit=commits.pop(), baseline_height=height, baseline_app_hash=app_hash,
            started_at=start.isoformat(), deadline=deadline.isoformat(), nodes=nodes,
            log_dir=str(args.log_dir.resolve()),
        )
        evidence = json.dumps(session, indent=2) + "\n"
        (args.log_dir / "session.json").write_text(evidence)
        print(evidence, end="", flush=True)
        while True:
            readable, _, _ = select.select([sys.stdin], [], [], 1)
            if readable and not os.read(sys.stdin.fileno(), 1):
                break
            for info in nodes:
                child = children[info["compiler"]]
                if child.poll() is not None:
                    raise ValueError(f"node stopped during comparison: {child.pid}")
                verify_listener(Path(f"/proc/{child.pid}"), ports[info["compiler"]], info["listener_inode"])
    (args.log_dir / "finished-at").write_text(datetime.now(timezone.utc).isoformat() + "\n")


def main():
    cli = argparse.ArgumentParser(prog="history-replay", description=__doc__, add_help=False)
    cli.add_argument("--help", "-h", action="store_true")
    for arg in ("bin-dir", "singlepass-home", "cranelift-home", "log-dir"):
        cli.add_argument(f"--{arg}", type=Path, required=True)
    cli.add_argument("--singlepass-port", type=int, required=True)
    cli.add_argument("--cranelift-port", type=int, required=True)
    cli.add_argument("--reference", required=True)
    cli.add_argument("--chain-id", default="cataclysm-1")
    cli.add_argument("--machine", default=socket.gethostname())
    cli.add_argument("--seconds", type=int, default=10800)
    if "--help" in sys.argv or "-h" in sys.argv:
        cli.print_help(file=sys.stderr)
        return
    args = cli.parse_args()
    if platform.system() != "Linux" or args.seconds <= 0:
        cli.error("Linux and a positive duration are required")

    def interrupted(signum, _frame):
        raise SystemExit(128 + signum)

    signal.signal(signal.SIGTERM, interrupted)
    launch(args)


if __name__ == "__main__":
    main()
