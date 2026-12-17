"""Run this on Homebox under the Wasm boundary timing lock."""

import argparse
import contextlib
import datetime
import hashlib
import json
import os
import platform
import shlex
import statistics
import subprocess
import sys
from pathlib import Path


def file_sha256(path):
    with path.open("rb") as source:
        return hashlib.file_digest(source, "sha256").hexdigest()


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
    process.stdin.close()
    for line in process.stdout:
        print(line, end="", file=sys.stderr)
    code = process.wait()
    if code:
        raise subprocess.CalledProcessError(code, process.args)


def collect(go_command, rust_command, gate, sequence):
    arms = ["go", "fair", "bare"]
    measurements = {arm: [] for arm in arms}
    with contextlib.ExitStack() as stack:
        go = stack.enter_context(subprocess.Popen(
            go_command, stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True,
            env=dict(os.environ, WASM_REPLAY_STREAM="1"),
        ))
        rust = stack.enter_context(subprocess.Popen(
            rust_command + ["--stream"], stdin=subprocess.PIPE,
            stdout=subprocess.PIPE, text=True,
        ))
        try:
            read_line(go, "REPLAY_READY")
            read_line(rust, "REPLAY_READY")
            for index in range(35):
                order = arms[index % 3:] + arms[:index % 3]
                if index % 2:
                    order.reverse()
                for arm in order:
                    if arm == "go":
                        sample = command_sample(go, arm, "REPLAY_SAMPLE ")
                        verify_sweep(sample, gate, sequence)
                    else:
                        sample = command_sample(rust, arm, "")
                        sample = {"raw": sample, "host": sample["host"]}
                    if index >= 5:
                        measurements[arm].append(sample)
        finally:
            try:
                stop(go)
            finally:
                stop(rust)
    return measurements


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("go_test", type=Path)
    parser.add_argument("rust_replay", type=Path)
    parser.add_argument("trace_dir", type=Path)
    parser.add_argument("cache_dir", type=Path)
    parser.add_argument("gate_log", type=Path)
    parser.add_argument("libwasmvm", type=Path)
    parser.add_argument("nibiru_commit")
    parser.add_argument("sai_perps_commit")
    args = parser.parse_args()

    os.environ["WASM_REPLAY_W1"] = str(args.trace_dir)
    artifact_dir = Path(os.environ["SAI_SWEEP_ARTIFACTS"])
    gate = next(json.loads(line.removeprefix("REPLAY_GATE ")) for line in
                  args.gate_log.read_text().splitlines() if line.startswith("REPLAY_GATE "))
    sequence = trace_sequence(args.trace_dir / "trace.jsonl", gate)
    go = [str(args.go_test), "-test.run", "^TestWasmReplayW1$", "-test.v"]
    rust = [str(args.rust_replay), str(args.trace_dir / "trace.jsonl"),
            str(args.trace_dir / "wasm"), str(args.cache_dir)]
    # Gate both Rust arms before accepting any timing samples.
    parity = subprocess.run(rust, check=True, capture_output=False, stdout=subprocess.PIPE, text=True)
    print(f"Rust parity gate {parity.stdout.strip()}", file=sys.stderr)
    runs = collect(go, rust, gate, sequence)
    artifacts = {path.name: file_sha256(path) for path in
                 sorted(artifact_dir.glob("*.wasm"))}
    governor = Path("/sys/devices/system/cpu/cpu0/cpufreq/scaling_governor").read_text().strip()
    command = shlex.join(["flock", "/tmp/boundary-bench-timing.lock", "taskset",
                          "-c", "0,2,4,6", "env", "GOMAXPROCS=4",
                          f"SAI_SWEEP_ARTIFACTS={artifact_dir}", "python3", *sys.argv])
    shared = dict(schema="wbb/v1", experiment="e5", lane="l5", workload="w1",
                  unit="ms", machine="homebox", arch=platform.machine(),
                  governor=governor, commits={"nibiru": args.nibiru_commit,
                                              "sai_perps": args.sai_perps_commit},
                  artifacts=artifacts, lib_sha256=file_sha256(args.libwasmvm),
                  command=command, correctness_hashes=gate["hashes"],
                  trace_sha256=gate["trace_sha256"])
    for arm, samples in runs.items():
        metrics = {}
        for view, prefix in (("raw", "vm"), ("host", "host")):
            spans = [sample[view] for sample in samples]
            metrics[f"{prefix}_wall_ms"] = [span["total_ns"] / 1e6 for span in spans]
            entries = sorted(spans[0]["entry_ns"])
            if any(sorted(span["entry_ns"]) != entries for span in spans):
                raise RuntimeError(f"entry point set differs across {arm} {view} samples")
            for entry in entries:
                metrics[f"{prefix}_{entry}_wall_ms"] = [
                    span["entry_ns"][entry] / 1e6 for span in spans
                ]
        for metric, values in metrics.items():
            print(json.dumps(dict(
                shared, variant=arm, metric=metric, n=len(values), samples=values,
                min=min(values), median=statistics.median(values), max=max(values),
                load1=os.getloadavg()[0], at=datetime.datetime.now(datetime.UTC).isoformat(),
            )))


if __name__ == "__main__":
    main()
