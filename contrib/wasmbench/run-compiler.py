#!/usr/bin/env python3
"""Compare the E8 libraries on Homebox with a fresh Wasm cache per process."""

import argparse
from datetime import datetime, timezone
import fcntl
import hashlib
import json
import os
import platform
import socket
from pathlib import Path
import re
import shlex
from statistics import median
import subprocess
from tempfile import TemporaryDirectory, mkdtemp
import time

from compiler_artifact import atomic_write, check_pair, compiler_backend, manifest_path, sha256


TIMING_LOCK = Path("/tmp/boundary-bench-timing.lock")
SHIPPED_PATH = "lib/wasmvm/internal/api/libwasmvm.x86_64.so"
# This benchmark's prebuilt Go binary runs on a Git-free Homebox source copy.
SHIPPED_DIGESTS = {
    "421997ac124b63323a14ab3cc04a3e6c9a34c576": "0406910a3e14de37adda08313d52fa4a1db39c7b9d0948dd8291f82325382e3d",
}
FIXTURES = tuple(f"{name}.wasm" for name in ("vault_token_minter", "oracle", "perp", "vault", "sai_pulse"))


def shipped_digest(library, commit):
    if not re.fullmatch(r"[a-f0-9]{40}", commit):
        raise ValueError("--nibiru must identify the full commit of the prebuilt Go binary")
    expected = SHIPPED_DIGESTS.get(commit)
    repo = Path(__file__).resolve().parents[2]
    if expected is None and (repo / ".git").exists():
        blob = subprocess.check_output(["git", "-C", repo, "cat-file", "blob", f"{commit}:{SHIPPED_PATH}"])
        expected = hashlib.sha256(blob).hexdigest()
    if expected is None:
        raise ValueError(f"no checked-in libwasmvm digest available for {commit}")
    if sha256(library) != expected:
        raise ValueError(f"{library}: SHA-256 differs from the checked-in libwasmvm at {commit}")
    return expected


def output_path(path, files, directories):
    output = Path(os.path.abspath(path))
    locations = {output, output.resolve(), output.parent.resolve() / output.name}
    directories = {directory.resolve() for directory in directories} | {
        directory for file in files for directory in (file.parent.resolve(), file.resolve().parent)
    }
    if (any(location.is_relative_to(directory) for location in locations for directory in directories)
            or (output.exists() and any(file.exists() and output.samefile(file) for file in files))):
        raise ValueError(f"--out must be outside the benchmark input directories: {output}")
    return output


def run_test(binary, library, identity, artifacts, log, test, lock_fd):
    with TemporaryDirectory(dir=log.parent) as directory, log.open("w") as output:
        command = [
            "taskset", "-c", "0,2,4,6", "env", "GOMAXPROCS=4", f"LD_LIBRARY_PATH={library.parent}",
            f"SAI_SWEEP_ARTIFACTS={artifacts}", str(binary),
            "-test.run", f"^{test}$", "-test.v", "-test.count=1",
        ]
        env = os.environ | {"TMPDIR": directory}
        with subprocess.Popen(command, cwd=directory, env=env, stdout=output, stderr=subprocess.STDOUT,
                              pass_fds=(lock_fd,)) as process:
            mapped = None
            maps_path = Path(f"/proc/{process.pid}/maps")
            while process.poll() is None:
                try:
                    mappings = maps_path.read_text()
                except FileNotFoundError:
                    break
                entries = [line.split(maxsplit=5) for line in mappings.splitlines()]
                entries = [entry for entry in entries if len(entry) == 6 and entry[5].endswith("/libwasmvm.x86_64.so")]
                if entries:
                    mapping = {
                        (Path(path).resolve(), os.makedev(*(int(n, 16) for n in device.split(":"))), int(inode))
                        for _, _, _, device, inode, path in entries
                    }
                    mapped, = mapping
                    if mapped != (library, *identity[:2]):
                        process.terminate()
                        raise RuntimeError(f"{log}: loaded library does not match the verified file: {mapped}")
                    load = os.getloadavg()[0]
                    log.with_suffix(".maps").write_text("".join(" ".join(entry) + "\n" for entry in entries))
                    break
                time.sleep(0.02)
            if process.wait() or mapped is None or file_identity(library) != identity:
                raise RuntimeError(f"{log}: test failed or the verified library changed")
    return command, load


def parse_cold(log, artifacts, workloads, test):
    rows = {}
    for match in re.finditer(
        r"E8_COLD workload=(w[123]) contract=(\w+) sha256=([0-9a-f]{64}) compile_ns=([0-9]+) first_call_ns=([0-9]+)",
        log,
    ):
        workload, contract, digest, compile_ns, first_call_ns = match.groups()
        artifact = f"{contract}.wasm"
        key = (workload, contract)
        if workload not in workloads or artifacts.get(artifact) != digest or key in rows:
            raise ValueError(f"unexpected measurement for {artifact} ({digest})")
        rows[key] = int(compile_ns) / 1_000_000, int(first_call_ns) / 1_000_000
    if len(rows) != len(artifacts) * len(workloads) or f"--- PASS: {test}" not in log:
        raise ValueError("incomplete cold benchmark log")
    return rows


def parse_sweep(log):
    rows = {}
    fingerprints = {}
    for match in re.finditer(
        r"E8_SWEEP workload=(w[123]) wall_ns=(\d+) cpu_ns=(\d+) commit_ns=(\d+) sdk_gas=(\d+)"
        r" events=([0-9a-f]{64}) perp=([0-9a-f]{64}) vault=([0-9a-f]{64}) trader=([0-9a-f]{64})",
        log,
    ):
        workload, wall, cpu, commit, gas, events, perp, vault, trader = match.groups()
        if workload in rows:
            raise ValueError(f"duplicate sweep for {workload}")
        rows[workload] = (int(wall) / 1_000_000, int(cpu) / 1_000_000, int(commit) / 1_000_000, int(gas))
        fingerprints[workload] = {
            "sdk_gas": int(gas), "events": events, "perp": perp, "vault": vault, "trader": trader,
        }
    if rows.keys() != {"w1", "w2", "w3"} or "--- PASS: TestWasmCompilerSweep" not in log:
        raise ValueError("incomplete committed-state sweep")
    return rows, fingerprints


def file_identity(path):
    stat = path.stat()
    return stat.st_dev, stat.st_ino, stat.st_size, stat.st_mtime_ns, stat.st_ctime_ns


def sample_order(variants, round_index):
    return [variants[(round_index + index) % len(variants)] for index in range(len(variants))]


def host_metadata():
    data = subprocess.check_output(["lscpu", "--json"], text=True, env=os.environ | {"LC_ALL": "C"})
    cpu = {item["field"].rstrip(":"): item["data"] for item in json.loads(data)["lscpu"]}
    hostname = socket.gethostname()
    return {"machine": hostname, "hostname": hostname, "arch": platform.machine(),
            "cpu_model": cpu["Model name"], "core_count": int(cpu["Core(s) per socket"]) * int(cpu["Socket(s)"]),
            "logical_cpu_count": int(cpu["CPU(s)"])}


def quiet_window():
    deadline = time.monotonic() + 600
    while (load := os.getloadavg()[0]) >= 2 and time.monotonic() < deadline:
        time.sleep(min(5, max(0, deadline - time.monotonic())))
    return load


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("binary", type=Path)
    parser.add_argument("artifacts", type=Path)
    parser.add_argument("logs", type=Path, help="parent directory for raw test logs")
    parser.add_argument("--out", type=Path, required=True, help="replace this JSONL file after all checks pass")
    parser.add_argument("--shipped", type=Path, required=True)
    parser.add_argument("--singlepass", type=Path, required=True)
    parser.add_argument("--cranelift", type=Path, required=True)
    parser.add_argument("--nibiru", required=True)
    parser.add_argument("--sai-perps", required=True)
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--all", action="store_true", help="measure all sweeps and cold starts")
    mode.add_argument("--sweep", action="store_true", help="measure committed-state W1, W2, and W3")
    mode.add_argument("--cold-closes", action="store_true", help="measure cold deployments for W2 and W3")
    parser.add_argument("--samples", type=int, default=30)
    args = parser.parse_args()
    if args.samples < 1:
        parser.error("--samples must be positive")
    libraries = (args.shipped, args.singlepass, args.cranelift)
    inputs = (args.binary, *libraries, *(manifest_path(path.resolve()) for path in libraries),
              *(args.artifacts / fixture for fixture in FIXTURES))
    try:
        args.out = output_path(args.out, inputs, (args.artifacts,))
    except ValueError as err:
        parser.error(str(err))
    args.logs.mkdir(parents=True, exist_ok=True)
    args.logs = Path(mkdtemp(prefix="e8-", dir=args.logs.resolve()))
    metadata = subprocess.run(["readelf", "-d", str(args.binary)], check=True, capture_output=True, text=True).stdout
    if "(NEEDED)" not in metadata or "[libwasmvm.x86_64.so]" not in metadata:
        raise RuntimeError("expected a dynamic link to libwasmvm.x86_64.so")
    (args.logs / "readelf.txt").write_text(metadata)

    artifacts = {name: sha256(args.artifacts / name) for name in FIXTURES}
    variants = {
        "shipped": args.shipped.resolve(),
        "local-singlepass": args.singlepass.resolve(),
        "local-cranelift": args.cranelift.resolve(),
    }
    identities = {name: file_identity(path) for name, path in variants.items()}
    manifests = check_pair({backend: variants[f"local-{backend}"] for backend in ("singlepass", "cranelift")})
    if compiler_backend(variants["shipped"]) != "singlepass":
        raise ValueError("expected the shipped library to contain Singlepass")
    digests = {"shipped": shipped_digest(variants["shipped"], args.nibiru)} | {
        f"local-{backend}": manifest["sha256"] for backend, manifest in manifests.items()
    }
    if len(set(digests.values())) != len(variants):
        raise ValueError("expected three distinct library files")
    if any(file_identity(path) != identities[name] for name, path in variants.items()):
        raise ValueError("a library changed during provenance validation")

    host = host_metadata()
    records = []
    tests = [("TestWasmCompilerSweep", ()), ("TestWasmCompilerCold", ("w1",)),
             ("TestWasmCompilerCloseCold", ("w2", "w3"))]
    if not args.all:
        tests = [tests[0 if args.sweep else 2 if args.cold_closes else 1]]
    args.out.parent.mkdir(parents=True, exist_ok=True)
    with TIMING_LOCK.open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        initial_load = quiet_window()
        print(f"{host['hostname']} load at start: {initial_load:.2f}", flush=True)
        for test, workloads in tests:
            records.extend(collect(args, variants, identities, digests, manifests, artifacts, host, initial_load,
                                   test, workloads, lock.fileno()))
        atomic_write(args.out, lambda path: path.write_text("".join(
            json.dumps(record, allow_nan=False) + "\n" for record in records
        )))
    print(f"Wrote {len(records)} records to {args.out}; raw logs in {args.logs}")


def collect(args, variants, identities, digests, manifests, artifacts, host, initial_load, test, workloads, lock_fd):
    sweep = test == "TestWasmCompilerSweep"
    samples = {name: [] for name in variants}
    loads = {name: [] for name in variants}
    governor = Path("/sys/devices/system/cpu/cpu0/cpufreq/scaling_governor").read_text().strip()
    commands = {}
    expected = None
    for index in range(-5, args.samples):
        for name in sample_order(list(variants), index):
            log = args.logs / f"{test}-{index:03d}-{name}.log"
            command, load = run_test(args.binary.resolve(), variants[name], identities[name], args.artifacts.resolve(), log, test, lock_fd)
            commands[name] = shlex.join(command)
            if sweep:
                measurements, fingerprints = parse_sweep(log.read_text())
                if expected is None:
                    expected = fingerprints
                if fingerprints != expected:
                    raise ValueError(f"{log}: gas, event or state mismatch: {fingerprints} vs {expected}")
            else:
                measurements = parse_cold(log.read_text(), artifacts, workloads, test)
            if index >= 0:
                samples[name].append(measurements)
                loads[name].append(load)

    metrics = (
        (("wall_ms", "ms"), ("cpu_ms", "ms"), ("commit_ms", "ms"), ("sdk_gas", "gas"))
        if sweep else (("compile_ms", "ms"), ("cold_first_call_ms", "ms"))
    )
    for name, batch in samples.items():
        for key in batch[0]:
            scope = (
                {"workload": key, "store": "pebble", "fingerprint": expected[key]}
                if sweep else dict(zip(("workload", "contract"), key))
            )
            for (metric, unit), values in zip(metrics, zip(*(row[key] for row in batch))):
                yield {
                    "schema": "wbb/v1", "experiment": "e8", "lane": "l8", **scope,
                    "variant": name, "metric": metric, "unit": unit,
                    "n": len(values), "min": min(values), "median": median(values),
                    "max": max(values), "samples": values,
                    **host, "governor": governor, "provisional": initial_load >= 2 or args.samples < 30,
                    "initial_load1": initial_load,
                    "load1": median(loads[name]), "load1_samples": loads[name],
                    "commits": {"nibiru": args.nibiru, "sai_perps": args.sai_perps},
                    "artifacts": artifacts, "lib_sha256": digests[name],
                    "command": commands[name], "at": datetime.now(timezone.utc).isoformat(timespec="seconds"),
                    "source_logs": str(args.logs), "compiler_backend": name.removeprefix("local-") if name != "shipped" else "singlepass",
                    "build_manifest": manifests.get(name.removeprefix("local-")),
                }


if __name__ == "__main__":
    main()
