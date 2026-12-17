#!/usr/bin/env python3
"""Compare the E8 libraries on Homebox with a fresh Wasm cache per process."""

import argparse
from datetime import datetime, timezone
import hashlib
import json
import os
from pathlib import Path
import re
import shlex
from statistics import median
import subprocess
from tempfile import TemporaryDirectory
import time


def run_test(binary, library, artifacts, log, test):
    with TemporaryDirectory(dir=log.parent) as directory, log.open("w") as output:
        command = [
            "flock", "--no-fork", "/tmp/boundary-bench-timing.lock",
            "taskset", "-c", "0,2,4,6", "env", "GOMAXPROCS=4", f"LD_LIBRARY_PATH={library.parent}",
            f"SAI_SWEEP_ARTIFACTS={artifacts}", str(binary),
            "-test.run", f"^{test}$", "-test.v", "-test.count=1",
        ]
        env = os.environ | {"TMPDIR": directory}
        with subprocess.Popen(command, cwd=directory, env=env, stdout=output, stderr=subprocess.STDOUT) as process:
            mapped = None
            maps_path = Path(f"/proc/{process.pid}/maps")
            while process.poll() is None:
                try:
                    mappings = maps_path.read_text()
                except FileNotFoundError:
                    break
                paths = set(re.findall(r" (/[^\n]+/libwasmvm\.x86_64\.so)$", mappings, re.MULTILINE))
                if paths:
                    mapped, = paths
                    load = os.getloadavg()[0]
                    log.with_suffix(".maps").write_text(
                        "".join(line + "\n" for line in mappings.splitlines() if line.endswith(mapped))
                    )
                    break
                time.sleep(0.02)
            if process.wait() or mapped is None or Path(mapped).resolve() != library:
                raise RuntimeError(f"{log}: test failed or mapped {mapped} instead of {library}")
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


def sha256(path):
    with path.open("rb") as file:
        return hashlib.file_digest(file, "sha256").hexdigest()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("binary", type=Path)
    parser.add_argument("artifacts", type=Path)
    parser.add_argument("logs", type=Path, help="new directory for raw test logs")
    parser.add_argument("--shipped", type=Path, required=True)
    parser.add_argument("--singlepass", type=Path, required=True)
    parser.add_argument("--cranelift", type=Path, required=True)
    parser.add_argument("--nibiru", required=True)
    parser.add_argument("--sai-perps", required=True)
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--sweep", action="store_true", help="measure committed-state W1, W2, and W3")
    mode.add_argument("--cold-closes", action="store_true", help="measure cold deployments for W2 and W3")
    parser.add_argument("--samples", type=int, default=30)
    args = parser.parse_args()
    if args.samples < 1:
        parser.error("--samples must be positive")
    args.logs.mkdir()
    metadata = subprocess.run(["readelf", "-d", str(args.binary)], check=True, capture_output=True, text=True).stdout
    if "(NEEDED)" not in metadata or "[libwasmvm.x86_64.so]" not in metadata:
        raise RuntimeError("expected a dynamic link to libwasmvm.x86_64.so")
    (args.logs / "readelf.txt").write_text(metadata)

    artifacts = {
        f"{name}.wasm": sha256(args.artifacts / f"{name}.wasm")
        for name in ("vault_token_minter", "oracle", "perp", "vault", "sai_pulse")
    }
    variants = {
        "shipped": args.shipped.resolve(),
        "local-singlepass": args.singlepass.resolve(),
        "local-cranelift": args.cranelift.resolve(),
    }
    digests = {name: sha256(path) for name, path in variants.items()}
    if len(set(digests.values())) != len(variants):
        raise RuntimeError("expected three distinct library files")
    samples = {name: [] for name in variants}
    loads = {name: [] for name in variants}
    governor = Path("/sys/devices/system/cpu/cpu0/cpufreq/scaling_governor").read_text().strip()
    commands = {}
    expected = None
    if args.sweep:
        test = "TestWasmCompilerSweep"
    elif args.cold_closes:
        test, workloads = "TestWasmCompilerCloseCold", ("w2", "w3")
    else:
        test, workloads = "TestWasmCompilerCold", ("w1",)
    for index in range(-5, args.samples):
        order = list(variants) if index % 2 == 0 else list(reversed(variants))
        for name in order:
            log = args.logs / f"{index:03d}-{name}.log"
            command, load = run_test(args.binary.resolve(), variants[name], args.artifacts.resolve(), log, test)
            commands[name] = shlex.join(command)
            if args.sweep:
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
        if args.sweep else (("compile_ms", "ms"), ("cold_first_call_ms", "ms"))
    )
    for name, batch in samples.items():
        for key in batch[0]:
            scope = (
                {"workload": key, "store": "pebble", "fingerprint": expected[key]}
                if args.sweep else dict(zip(("workload", "contract"), key))
            )
            for (metric, unit), values in zip(metrics, zip(*(row[key] for row in batch))):
                print(json.dumps({
                    "schema": "wbb/v1", "experiment": "e8", "lane": "l8", **scope,
                    "variant": name, "metric": metric, "unit": unit,
                    "n": len(values), "min": min(values), "median": median(values),
                    "max": max(values), "samples": values,
                    "machine": "homebox", "arch": "x86_64", "governor": governor,
                    "load1": median(loads[name]), "load1_samples": loads[name],
                    "commits": {"nibiru": args.nibiru, "sai_perps": args.sai_perps},
                    "artifacts": artifacts, "lib_sha256": digests[name],
                    "command": commands[name], "at": datetime.now(timezone.utc).isoformat(timespec="seconds"),
                    "source_logs": str(args.logs),
                }, allow_nan=False))


if __name__ == "__main__":
    main()
