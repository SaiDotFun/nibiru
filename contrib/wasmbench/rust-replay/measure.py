"""Run a quiet-window comparison on Homebox using prebuilt binaries."""

import argparse
import contextlib
import datetime
import fcntl
import hashlib
import json
import os
import platform
import shlex
import statistics
import subprocess
import sys
import tempfile
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from rerun_e0 import wait_for_quiet


def file_sha256(path):
    with path.open("rb") as source:
        return hashlib.file_digest(source, "sha256").hexdigest()


def verify_build(path, commit, artifacts):
    build = json.loads(path.read_text())
    if build["nibiru_commit"] != commit or build["profile"] != "release":
        raise ValueError("build metadata does not match the requested revision and release profile")
    for name, artifact in artifacts.items():
        if build["hashes"][name] != file_sha256(artifact):
            raise ValueError(f"{artifact} does not match its recorded build digest")
    return build


def trace_sequence(path, gate):
    with path.open("rb") as source:
        digest = hashlib.sha256()
        sequence = []
        for line in source:
            digest.update(line)
            call = json.loads(line)
            sequence.append({key: call[key] for key in ("entry", "checksum", "parent")})
    if not sequence or digest.hexdigest() != gate["trace_sha256"]:
        raise ValueError("trace digest differs from the untimed sweep gate")
    return sequence


def verify_sweep(sample, gate, sequence):
    if sample["hashes"] != gate["hashes"]:
        raise ValueError("timed Go sample state or events differ from the untimed sweep gate")
    if sample["sequence"] != sequence:
        raise ValueError("timed Go call sequence differs from the trace")


def read_line(process, prefix):
    for line in process.stdout:
        if line.startswith(prefix):
            return line[len(prefix):].strip()
        print(line, end="", file=sys.stderr)
    raise RuntimeError(f"{process.args[0]} ended before emitting {prefix}")


def command_sample(process, mode, prefix):
    process.stdin.write(mode + "\n")
    process.stdin.flush()
    return json.loads(read_line(process, prefix))


def stop(process):
    for line in process.stdout:
        print(line, end="", file=sys.stderr)
    code = process.wait()
    if code:
        raise subprocess.CalledProcessError(code, process.args)


def verify_library(actual, library):
    if actual != file_sha256(library):
        raise ValueError(f"Go mapped library hash {actual}, expected the hash of {library}")
    return actual


def collect(go_command, rust_command, go_env, libraries, worker_dirs, gate, sequence):
    arms = ["go", "fair", "go-shipped", "bare"]
    measurements = {arm: [] for arm in arms}
    mapped = {}
    with contextlib.ExitStack() as stack:
        def start(command, env, cwd):
            return stack.enter_context(subprocess.Popen(
                command, stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True, env=env,
                cwd=cwd,
            ))

        go_workers = {arm: start(go_command, go_env | {
            "WASM_REPLAY_STREAM": "1", "LD_LIBRARY_PATH": str(lib.parent),
            "TMPDIR": str(worker_dirs[arm] / "tmp"),
        }, worker_dirs[arm]) for arm, lib in libraries.items()}
        rust = start(rust_command + ["--stream"], os.environ | {"GOMAXPROCS": "4"},
                     worker_dirs["rust"])
        try:
            for arm, process in go_workers.items():
                actual = json.loads(read_line(process, "REPLAY_READY "))
                mapped[arm] = verify_library(actual, libraries[arm])
            if mapped["go"] != gate["lib_sha256"]:
                raise ValueError("matched Go sampled a different library from the gate")
            read_line(rust, "REPLAY_READY")
            for index in range(35):
                # Rotate opposite arm orders across each block of four sweeps.
                order = arms[(index // 2) % 4:] + arms[:(index // 2) % 4]
                if index % 2:
                    order.reverse()
                for arm in order:
                    if arm in go_workers:
                        sample = command_sample(go_workers[arm], "go", "REPLAY_SAMPLE ")
                        verify_sweep(sample, gate, sequence)
                    else:
                        raw_and_host = command_sample(rust, arm, "")
                        sample = {"raw": raw_and_host, "host": raw_and_host["host"]}
                    if index >= 5:
                        measurements[arm].append(sample)
        finally:
            # Signal every worker before draining output, including on a gate failure.
            for process in [*go_workers.values(), rust]:
                process.stdin.close()
            for process in [*go_workers.values(), rust]:
                stop(process)
    return measurements, mapped


def records(runs, shared, mapped, entries):
    def record(arm, view, metric, values, provenance):
        return dict(
            shared, variant=arm, view=view, metric=metric, n=len(values), samples=values,
            min=min(values), median=statistics.median(values), max=max(values),
            load1=os.getloadavg()[0], at=datetime.datetime.now(datetime.UTC).isoformat(),
            **provenance,
        )

    for arm, samples in runs.items():
        provenance = {"lib_sha256": mapped[arm]} if arm in mapped else {}
        for view, prefix in (("raw", "vm"), ("host", "host")):
            spans = [sample[view] for sample in samples]
            if any(set(span["entry_ns"]) != entries for span in spans):
                raise ValueError(f"entry point set differs from the trace in {arm} {view}")
            if any(sum(span["entry_ns"].values()) != span["total_ns"] for span in spans):
                raise ValueError(f"exclusive entry point times do not sum to the total in {arm} {view}")
            metrics = {f"{prefix}_wall_ms": [span["total_ns"] / 1e6 for span in spans]}
            for entry in sorted(entries):
                metrics[f"{prefix}_{entry}_wall_ms"] = [sample["entry_ns"][entry] / 1e6 for sample in spans]
            for metric, values in metrics.items():
                yield record(arm, view, metric, values, provenance)
        if arm in mapped:
            endblocks = [sample["endblock_ns"] for sample in samples]
            outside = [wall - sample["host"]["total_ns"] for wall, sample in zip(endblocks, samples)]
            if any(value < 0 for value in outside):
                raise ValueError(f"host-complete VM spans exceed EndBlock wall time in {arm}")
            for metric, values in (("endblock_wall_ms", endblocks), ("outside_vm_ms", outside)):
                yield record(arm, "endblock", metric, [n / 1e6 for n in values],
                             provenance)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", type=Path, required=True)
    parser.add_argument("--rust-replay", type=Path, required=True)
    parser.add_argument("--matched-lib", type=Path, required=True)
    parser.add_argument("--build-metadata", type=Path, required=True)
    parser.add_argument("--shipped-lib", type=Path, required=True)
    parser.add_argument("--artifacts", type=Path, required=True)
    parser.add_argument("--work-dir", type=Path, required=True)
    parser.add_argument("--nibiru-commit", required=True)
    parser.add_argument("--sai-perps-commit", required=True)
    parser.add_argument("--out", type=Path, required=True)
    parser.add_argument("--provisional", action="store_true")
    args = parser.parse_args()
    if platform.node() not in {"homebox", "ud-alienware-x14r2"}:
        parser.error("run E5 on Homebox")

    args.work_dir = args.work_dir.resolve()
    worker_dirs = {arm: args.work_dir / arm for arm in ("gate", "go", "go-shipped", "rust")}
    for worker in worker_dirs.values():
        (worker / "tmp").mkdir(parents=True, exist_ok=True)
    trace_dir = args.work_dir / "trace"
    trace = trace_dir / "trace.jsonl"
    build = verify_build(args.build_metadata, args.nibiru_commit, {
        "go_test_sha256": args.binary, "rust_replay_sha256": args.rust_replay,
        "matched_lib_sha256": args.matched_lib,
    })
    rust_sha = build["hashes"]["rust_replay_sha256"]
    libraries = {"go": args.matched_lib.resolve(), "go-shipped": args.shipped_lib.resolve()}
    if file_sha256(args.matched_lib) == file_sha256(args.shipped_lib):
        parser.error("matched and shipped libraries must be distinct")
    go_env = os.environ | {"GOMAXPROCS": "4", "SAI_SWEEP_ARTIFACTS": str(args.artifacts.resolve()),
                           "WASM_REPLAY_W1": str(trace_dir), "WASM_REPLAY_STREAM": "0",
                           "TMPDIR": str(worker_dirs["gate"] / "tmp")}
    go_test = [str(args.binary.resolve()), "-test.run", "^TestWasmReplayW1$",
               "-test.count=1", "-test.timeout=30m", "-test.v"]
    rust_replay = [str(args.rust_replay.resolve()), str(trace), str(trace_dir / "wasm"),
                   str(worker_dirs["rust"] / f"cache-{rust_sha[:16]}")]

    with Path("/tmp/boundary-bench-timing.lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        checked = subprocess.run(
            ["taskset", "-c", "8-15", *go_test], stdout=subprocess.PIPE,
            text=True, env=go_env | {"LD_LIBRARY_PATH": str(libraries["go"].parent)},
            cwd=worker_dirs["gate"],
        )
        (args.work_dir / "go-gate.log").write_text(checked.stdout)
        checked.check_returncode()
        gate = next(json.loads(line.removeprefix("REPLAY_GATE ")) for line in
                    checked.stdout.splitlines() if line.startswith("REPLAY_GATE "))
        verify_library(gate["lib_sha256"], args.matched_lib)
        sequence = trace_sequence(trace, gate)
        parity = subprocess.run(
            ["taskset", "-c", "8-15", *rust_replay], check=True, stdout=subprocess.PIPE, text=True,
            cwd=worker_dirs["rust"],
        )
        (args.work_dir / "rust-gate.log").write_text(parity.stdout)
        quiet = wait_for_quiet(Path("/proc/loadavg"), 600)
        if not quiet:
            print("Homebox load stayed at or above 2 for 10 minutes. Recording a provisional run.",
                  file=sys.stderr)
        start_load = os.getloadavg()[0]
        pinned = ["taskset", "-c", "0,2,4,6"]
        runs, mapped = collect(
            pinned + go_test, pinned + rust_replay, go_env,
            libraries, worker_dirs, gate, sequence,
        )
        end_load = os.getloadavg()[0]
        governor = Path("/sys/devices/system/cpu/cpu0/cpufreq/scaling_governor").read_text().strip()
        shared = dict(schema="wbb/v1", experiment="e5", lane="l5", workload="w1",
                      unit="ms", machine="homebox", arch=platform.machine(), governor=governor,
                      provisional=args.provisional or not quiet,
                      timing_start_load1=start_load, timing_end_load1=end_load,
                      commits={"nibiru": args.nibiru_commit, "sai_perps": args.sai_perps_commit},
                      artifacts={p.name: file_sha256(p) for p in sorted(args.artifacts.glob("*.wasm"))},
                      command=shlex.join(["python3", *sys.argv]), correctness_hashes=gate["hashes"],
                      trace_sha256=gate["trace_sha256"], rust_replay_sha256=rust_sha,
                      go_test_sha256=build["hashes"]["go_test_sha256"],
                      rust_toolchain=build["rust_toolchain"], rust_profile=build["profile"])
        entries = {item["entry"] for item in sequence}
        with tempfile.TemporaryDirectory(prefix=".e5-", dir=args.out.parent) as stage:
            staged = Path(stage) / args.out.name
            with staged.open("w") as output:
                for record in records(runs, shared, mapped, entries):
                    print(json.dumps(record), file=output)
            staged.replace(args.out)


if __name__ == "__main__":
    main()
