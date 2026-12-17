#!/usr/bin/env python3
"""Rerun E3 on Homebox from prebuilt binaries and atomically replace its JSONL."""

import argparse
import fcntl
from datetime import datetime, timezone
import hashlib
import json
import os
from pathlib import Path
import re
import shlex
import shutil
from statistics import median
import subprocess
import sys
import tempfile
import time


HASHES = re.compile(r"store=pebble events=(\w{64}) perp=(\w{64}) vault=(\w{64}) trader=(\w{64})")
SWEEP = re.compile(r"^WBB_SWEEP sample=(\d+) wall_ns=(\d+) caller_user_ns=(\d+) "
                   r"caller_system_ns=(\d+) offcpu_ns=(\d+) alloc_bytes=(\d+)$", re.M)
ARTIFACT = re.compile(r"^\s+\S+\.go:\d+: artifact ([\w]+\.wasm) bytes=\d+ sha256=([0-9a-f]{64})$", re.M)
ARTIFACT_NAMES = ("oracle.wasm", "perp.wasm", "sai_pulse.wasm", "vault.wasm", "vault_token_minter.wasm")
JIT_COVERAGE = {
    "exported": ["contract_function_bodies", "function_call_trampolines", "dynamic_import_trampolines"],
    "excluded": ["singlepass_static_import_trampolines_in_executable_custom_sections"],
}
TIMES = ("wall_ms", "caller_user_ms", "caller_system_ms", "caller_offcpu_ms")
PROFILE_GATES = ("WBB_PROFILE_CONTROL", "WBB_PROFILE_ACK", "WBB_PROFILE_ALLOC",
                 "WBB_PROFILE_METRICS", "WBB_JIT_RANGES")
TIMING_LOCK = "/tmp/boundary-bench-timing.lock"


def load1():
    return os.getloadavg()[0]


def wait_for_quiet():
    deadline = time.monotonic() + 600
    while time.monotonic() < deadline and load1() >= 2:
        time.sleep(5)
    return load1()


def sha(path):
    with path.open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def observations(log, n):
    text = log.read_text()
    hashes = HASHES.search(text)
    rows = [tuple(map(int, row)) for row in SWEEP.findall(text)]
    if not hashes or "\nPASS\n" not in text or [row[0] for row in rows] != list(range(n)):
        raise ValueError(f"incomplete benchmark log {log}")
    entries = ARTIFACT.findall(text)
    artifacts = dict(entries)
    if len(entries) != len(ARTIFACT_NAMES) or artifacts.keys() != set(ARTIFACT_NAMES):
        raise ValueError(f"missing or duplicate Wasm artifact digests in {log}")
    return dict(zip(("events", "perp", "vault", "trader"), hashes.groups())), rows, artifacts


def pin_inputs(args, root):
    inputs = root / "inputs"
    inputs.mkdir()
    keeper = inputs / args.keeper.name
    shutil.copyfile(args.keeper, keeper)
    keeper.chmod(0o555)
    artifacts = inputs / "wasm"
    artifacts.mkdir()
    for name in ARTIFACT_NAMES:
        path = artifacts / name
        shutil.copyfile(args.artifacts / name, path)
        path.chmod(0o444)
    args.keeper = keeper
    args.artifacts = artifacts
    args.keeper_sha256 = sha(keeper)
    args.artifact_sha256 = {name: sha(artifacts / name) for name in ARTIFACT_NAMES}


def replay_command(root, out, settings, command, library, *, sampled, allocation):
    unset = [flag for gate in PROFILE_GATES if gate not in settings for flag in ("-u", gate)]
    argv = ["flock", TIMING_LOCK, "env", *unset, *(f"{key}={value}" for key, value in settings.items()), *command]
    words = [shlex.quote(word) for word in argv]
    if sampled:
        words[argv.index("--library") + 1] = shlex.quote(str(out / library.name))
        words[argv.index("--output") + 1] = '"${wbb_replay}/profile"'
    if allocation:
        words[argv.index(f"WBB_PROFILE_ALLOC={settings['WBB_PROFILE_ALLOC']}")] = '"WBB_PROFILE_ALLOC=${wbb_replay}/allocs"'
    template = shlex.quote(str(root / f"{out.name}-replay-XXXXXX"))
    log = "summary.json" if sampled else "sweep.log"
    return (f'wbb_replay=$(mktemp -d -- {template}) && printf "%s\\n" "$wbb_replay" && '
            + " ".join(words) + f' > "${{wbb_replay}}/{log}"')


def gc_pair(default, off):
    def describe(samples):
        return dict(n=len(samples), min=min(samples), median=median(samples), max=max(samples), samples=samples)
    on, disabled = describe(default), describe(off)
    return {"gogc_100": on, "gogc_off": disabled, "delta_ms": on["median"] - disabled["median"]}


def run(args, root, name, n, library, *, sampled=False, jit=False, gc="100", allocation=False):
    out = root / name
    log = out / "sweep.log"
    settings = dict(GOMAXPROCS="4", GOGC=gc, WBB_PROFILE_SAMPLES=str(n),
                    SAI_SWEEP_ARTIFACTS=str(args.artifacts), TMPDIR=str(root),
                    LD_LIBRARY_PATH=f"{library.parent}:{args.perf.parent.parent / 'lib'}")
    test = [str(args.keeper), "-test.run=^TestSaiSweepProfile$", "-test.v", "-test.timeout=30m",
            "-wbb-require-profile"]
    command = ["taskset", "-c", "0,2,4,6"]
    if sampled:
        command.extend([sys.executable, str(Path(__file__).with_name("profile.py")), "record",
                        "--perf", str(args.perf), "--library", str(library), "--output", str(out)])
        if jit:
            command.append("--jit-ranges")
        command.append("--")
    else:
        out.mkdir()
        if allocation:
            settings["WBB_PROFILE_ALLOC"] = str(out / "allocs")
            test.append("-test.memprofilerate=4096")
        else:
            settings["WBB_PROFILE_METRICS"] = "1"
    command.extend(test)
    env = {key: value for key, value in os.environ.items() if key not in PROFILE_GATES} | settings
    meta = {"load1": load1(), "at": datetime.now(timezone.utc).isoformat(timespec="seconds"),
            "command": replay_command(root, out, settings, command, library,
                                       sampled=sampled, allocation=allocation),
            "keeper_sha256": args.keeper_sha256}
    print(f"{name} -> {out}", file=sys.stderr, flush=True)
    with (root / f"{name}.json" if sampled else log).open("w") as stream:
        subprocess.run(command, env=env, stdout=stream, check=True)
    hashes, rows, artifacts = observations(log, n)
    if artifacts != args.artifact_sha256:
        raise ValueError(f"benchmark loaded different Wasm artifacts in {log}")
    meta["artifacts"] = artifacts
    if allocation:
        with (out / "callback-allocs.top.txt").open("w") as stream:
            subprocess.run(["go", "tool", "pprof", "-top", "-sample_index=alloc_space", "-base",
                            str(out / "allocs.before.pprof"), "-focus", r"lib/wasmvm/internal/api\.c[A-Z]",
                            str(args.keeper), str(out / "allocs.after.pprof")],
                           stdout=stream, stderr=subprocess.STDOUT, check=True)
    return meta, hashes, rows


def experiment(args, root, gate_load):
    governor = Path("/sys/devices/system/cpu/cpu0/cpufreq/scaling_governor").read_text().strip()
    records = []
    expected = None

    def checked(name, n, library, **options):
        nonlocal expected
        meta, hashes, rows = run(args, root, name, n, library, **options)
        if expected is None:
            expected = hashes
        if expected != hashes:
            raise ValueError(f"W1 event and state hashes changed in {name}")
        return meta, rows

    def emit(variant, metric, unit, data, meta, library, **extra):
        records.append(dict(
            schema="wbb/v1", experiment="e3", lane="l3", workload="w1", variant=variant,
            metric=metric, unit=unit, n=len(data), min=min(data), median=median(data), max=max(data),
            samples=data, machine="homebox", arch="x86_64", governor=governor,
            lib_sha256=library, hashes=expected, commits={"nibiru": args.nibiru, "sai_perps": args.sai_perps},
            provisional=gate_load >= 2 or meta["load1"] >= 2, gate_load1=gate_load, **meta, **extra,
        ))

    ship = "shipped-singlepass-pebble"
    n = 30
    for name, variant, source, jit in (("primary", ship, args.library, False),
                                       ("jit", "jit-ranges-singlepass-pebble", args.jit_library, True)):
        meta, timings = checked(name, n, source, sampled=True, jit=jit)
        library = (root / name / "lib.sha256").read_text().split()[0]
        profile = json.loads((root / f"{name}.json").read_text())
        counts = profile["runs"]
        if len(counts) != n:
            raise ValueError(f"profiling window count changed in {name}")
        if jit and profile["shares"]["b1"] == 0:
            raise ValueError("range build did not resolve any sampled contract code")
        for bucket, pooled in profile["shares"].items():
            data = [row.get(bucket, 0) / row["samples"] for row in counts]
            bound = {"b1": "lower", "b1_upper": "upper", "b2": "lower", "b2_upper": "upper"}.get(bucket)
            emit(variant, f"share_{bucket}", "fraction", data, meta, library,
                 pooled=pooled, denominator="caller_user_mode_samples",
                 sample_counts=[row["samples"] for row in counts],
                 b1_address_source="live_wasmer_ranges" if jit else "shipped_without_ranges",
                 **({"jit_range_coverage": JIT_COVERAGE} if jit else {}),
                 **({"bound": bound} if bound else {}))
        for i, metric in enumerate(TIMES, start=1):
            emit(variant, metric, "ms", [row[i] / 1e6 for row in timings], meta, library)
        for metric, shares in (
            ("caller_user_share", [row[2] / row[1] for row in timings]),
            ("caller_system_share", [row[3] / row[1] for row in timings]),
            ("caller_offcpu_share", [row[4] / row[1] for row in timings]),
            ("caller_system_offcpu_share", [(row[3] + row[4]) / row[1] for row in timings]),
        ):
            emit(variant, metric, "fraction", shares, meta, library, denominator="sweep_wall_time")

    pinned = root / "primary" / args.library.name
    shipped = sha(pinned)
    meta, allocated = checked("alloc", n, pinned, allocation=True)
    emit(ship, "alloc_bytes_per_sweep", "bytes", [row[5] for row in allocated], meta, shipped)

    pairs = []
    for i, size in enumerate((8, 8, 7, 7)):
        pair = {}
        for gc in (("100", "off") if i % 2 == 0 else ("off", "100")):
            meta, timings = checked(f"gc-{i}-{gc}", size, pinned, gc=gc)
            pair[gc] = [row[1] / 1e6 for row in timings], meta
        pair_record = gc_pair(pair["100"][0], pair["off"][0])
        for mode, (samples, meta) in pair.items():
            emit(f"{ship}-gogc-{mode}-pair-{i + 1}", "wall_ms", "ms", samples, meta, shipped,
                 pair=i + 1, order=list(pair))
        pairs.append(dict(pair=i + 1, order=list(pair), **pair_record,
                          observations=[meta for _, meta in pair.values()]))
    gc_meta = {**pairs[0]["observations"][0],
               "load1": max(meta["load1"] for pair in pairs for meta in pair["observations"])}
    emit(ship, "gogc_off_process_pair_delta_ms", "ms", [pair["delta_ms"] for pair in pairs],
         gc_meta, shipped, process_pairs=pairs, delta="median(default) minus median(off)")
    return records


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("out", "keeper", "library", "jit-library", "artifacts", "perf", "raw-dir"):
        parser.add_argument(f"--{name}", required=True, type=lambda arg: Path(arg).resolve())
    parser.add_argument("--nibiru", required=True)
    parser.add_argument("--sai-perps", required=True)
    args = parser.parse_args()
    if os.uname().machine != "x86_64" or os.uname().nodename not in ("homebox", "ud-alienware-x14r2"):
        parser.error("run E3 on x86_64 Homebox")
    for file in (args.keeper, args.library, args.jit_library, args.perf):
        if not file.is_file():
            parser.error(f"missing prebuilt input {file}")
    args.raw_dir.mkdir(parents=True, exist_ok=True)
    root = Path(tempfile.mkdtemp(prefix="e3-", dir=args.raw_dir))
    pin_inputs(args, root)
    with Path(TIMING_LOCK).open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        load = wait_for_quiet()
        records = experiment(args, root, load)
    with tempfile.NamedTemporaryFile(mode="w", dir=args.out.parent, delete=False) as stage:
        for row in records:
            print(json.dumps(row, separators=(",", ":")), file=stage)
    os.replace(stage.name, args.out)


if __name__ == "__main__":
    main()
