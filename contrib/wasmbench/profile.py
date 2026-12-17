#!/usr/bin/env python3
"""Record and classify user-space samples from the timed sweep."""

import argparse
from bisect import bisect_right
import hashlib
import json
import os
import re
import shutil
import subprocess
from collections import Counter, defaultdict
from pathlib import Path


HEADER = re.compile(r"^\s*.+?\s+(\d+)/(\d+)\s+(\d+)\.(\d{9}):\s*(.*)$")
MMAP = re.compile(r"^PERF_RECORD_MMAP2 \S+: \[0x([0-9a-f]+)\(0x([0-9a-f]+)\).*\]: (\S+) (.+)$")
FRAME = re.compile(r"^\s*([0-9a-f]+) (.+) \((.*)\)$")
CALLBACK = re.compile(
    r"(?:/lib/wasmvm/internal/api\.|(?:^|\W)_?cgoexp_[0-9a-f]+_)"
    r"c(?:Get|Set|Delete|Scan|Next(?:Key|Value)?|QueryExternal|HumanAddress|CanonicalAddress)(?:$|\.|_cgo)"
    r"|^c(?:Get|Set|Delete|Scan|Next(?:Key|Value)?|QueryExternal|HumanAddress|CanonicalAddress)(?:_cgo)?$"
)
STORE = re.compile(r"/(?:store/(?:gaskv|cachekv|prefix|iavl)|cosmos/iavl|cockroachdb/pebble)[/.]")
BOUNDARY = re.compile(
    r"^runtime\.(?:cgocall|cgocallback\w*|exitsyscall\w*|entersyscall\w*)(?:\.|$)"
    r"|^crosscall2(?:\.|$)|_C2?func_|^_cgo_wait_runtime_init_done$|C\.GoBytes"
    r"|(?:^|\.)(?:newUnmanagedVector|copyAndDestroyUnmanagedVector|copyU8Slice|"
    r"storeIterator|retrieveIterator|recoverPanic)(?:\.|$)"
    r"|^libwasmvm!(?:new_unmanaged_vector|destroy_unmanaged_vector)$"
)
GC = re.compile(r"^runtime\.(?:gcBgMarkWorker|gcAssistAlloc|bgsweep|mallocgcLarge|"
                r"gcStart|gcMarkDone|gcDrain|scanObject|sweepone|deductAssistCredit|\(\*mcache\)\.refill)")
KEEPER = re.compile(r"/x/wasm/|\.EndBlock(?:er)?(?:\.|$)")
ANCHOR = re.compile(r"^runtime\.(?:goexit|mstart|rt0_go|main)(?:\.|$)|"
                    r"\.compareSweepSamples$|\.EndBlock(?:er)?(?:\.|$)")
JSON = re.compile(r"^encoding/json(?:/[^.]+)?\.(?:Marshal|Unmarshal)|^encoding/json/")
BUCKETS = ("b1", "b2", "b3", "b3_cgo_callbacks", "b3_go_json", "b4", "b5", "b6",
           "unresolved_exec", "jit_glue", "unclassified", "truncated")


def classify(stack):
    """Walk from the leaf and use the nearest marker. Input is root first."""
    inward = stack[::-1]
    leaf = inward[0]
    if leaf == "[wasm-function]":
        return "b1"
    if leaf == "[wasmer-glue]":
        return "b2"
    if leaf.startswith("[anon-exec"):
        return "unresolved_exec"
    for i, frame in enumerate(inward):
        callers = inward[i + 1:]
        callback = any(CALLBACK.search(f) for f in callers)
        if GC.search(frame):
            return "b6"
        if STORE.search(frame) and callback:
            return "b4"
        if JSON.search(frame) and any("/lib/wasmvm." in f or "/lib/wasmvm/" in f for f in callers):
            return "b3_go_json"
        if CALLBACK.search(frame) or BOUNDARY.search(frame):
            return "b3_cgo_callbacks"
        if frame.startswith("libwasmvm!"):
            # The outer Go-to-Rust call can itself be nested inside a callback.
            for caller in callers:
                if CALLBACK.search(caller) or (BOUNDARY.search(caller) and not caller.startswith("runtime.")):
                    return "b3_cgo_callbacks"
                if caller.startswith(("runtime.cgocall", "libwasmvm!wasmer_")):
                    break
            return "b2"
        if KEEPER.search(frame) and "_test." not in frame:
            # Nested queries can enter a new VM call. Its preceding leaf-side
            # markers take precedence over this callback's bookkeeping.
            return "b3_cgo_callbacks" if callback else "b5"
    return "unclassified"


def jit_lookup(log, ranges, n):
    """Read the address ranges emitted while each sweep's fixture was live."""
    lookup = [None] * n
    for line in log:
        if not line.startswith("WBB_JIT "):
            continue
        _, index, lo, hi = line.split()
        index, lo, hi = int(index), int(lo), int(hi)
        if not (0 <= index < n and 0 <= lo <= hi) or lookup[index] is not None:
            raise ValueError("invalid JIT range window")
        ranges.seek(lo)
        entries = set()
        for row in ranges.read(hi - lo).splitlines():
            address, length, kind = row.split()
            start, size = int(address, 16), int(length, 16)
            if kind not in (b"function", b"glue"):
                raise ValueError(f"unknown Wasmer code kind {kind!r}")
            if size:
                entries.add((start, start + size, kind))
        entries = sorted(entries)
        if not entries or any(a[1] > b[0] for a, b in zip(entries, entries[1:])):
            raise ValueError(f"missing or overlapping Wasmer ranges for sweep {index}")
        lookup[index] = ([start for start, _, _ in entries], entries)
    if any(entry is None for entry in lookup):
        raise ValueError("missing Wasmer range window")
    return lookup


def fold(script, leaves, windows, jit=None):
    """Yield (window, folded stack), retaining every sample in each window."""
    maps = defaultdict(list)
    frames = []
    current = None
    leaf = None
    leaf_ip = None
    # perf script can print an empty callchain even when the sampled IP is known.
    sampled_ips = {}
    for line in leaves:
        if (header := HEADER.match(line)) and (frame := FRAME.match(header[5])):
            sampled_ips[header.groups()[:4]] = frame
    for line in script:
        header = HEADER.match(line)
        if header:
            if current is not None:
                yield current, folded(([leaf] if leaf is not None else []) + frames or ["[unknown]"])
            current = None
            frames = []
            pid, tid, seconds, nanos, message = header.groups()
            event = MMAP.match(message)
            if event:
                address, length, perms, path = event.groups()
                start = int(address, 16)
                maps[pid].append((start, start + int(length, 16), "x" in perms and path == "//anon"))
            if not message:
                now = int(seconds) * 1_000_000_000 + int(nanos)
                for i, (start, stop, process, thread) in enumerate(windows):
                    if start <= now < stop and process == pid and thread in (None, tid):
                        current = i
                        sample = sampled_ips.get(header.groups()[:4])
                        leaf_ip = sample[1] if sample else None
                        leaf = frame_name(sample, maps[pid], jit[i] if jit else None) if sample else None
                        break
        elif current is not None and (frame := FRAME.match(line)):
            if frames or leaf_ip != frame[1]:
                frames.append(frame_name(frame, maps[pid]))
    if current is not None:
        yield current, folded(([leaf] if leaf is not None else []) + frames or ["[unknown]"])


def frame_name(frame, maps, jit=None):
    if frame is None:
        return "[unknown]"
    address, symbol, library = frame.groups()
    ip = int(address, 16)
    anonymous = (
        (library in ("[unknown]", "//anon", "[anon]") or library.endswith(".map"))
        and next((anon for begin, end, anon in reversed(maps) if begin <= ip < end), False)
    )
    if anonymous:
        if jit:
            starts, entries = jit
            i = bisect_right(starts, ip) - 1
            if i >= 0 and ip < entries[i][1]:
                return "[wasm-function]" if entries[i][2] == b"function" else "[wasmer-glue]"
        return f"[anon-exec {ip:x} {symbol.replace(';', ',')}]"
    if Path(library).name.startswith("libwasmvm"):
        return "libwasmvm!" + symbol.replace(";", ",")
    return symbol.replace(";", ",")


def folded(frames):
    truncated = not any(ANCHOR.search(frame) for frame in frames) or "[unknown]" in frames
    return tuple((["[truncated]"] if truncated else []) + frames[::-1])


def read_windows(log, pilot):
    starts = {}
    windows = []
    marker = "END_BLOCK" if pilot else "WBB_PROFILE"
    for line in log:
        fields = line.split()
        if len(fields) != 5 or fields[0] != marker:
            continue
        _, action, ns, pid, tid = fields
        if action == "start":
            starts[pid] = (int(ns), tid)
        elif action == "stop":
            if pilot and pid not in starts:
                continue
            start, start_tid = starts.pop(pid)
            if not pilot and start_tid != tid:
                raise ValueError("the timed sweep changed OS threads")
            windows.append((start, int(ns), pid, None if pilot else tid))
    if starts or not windows:
        raise ValueError("missing sweep start/stop markers")
    # The old test runs a probe and two warm-ups ahead of its eight samples.
    if pilot and len(windows) != 11:
        raise ValueError(f"old test should yield 11 EndBlock windows, got {len(windows)}")
    return windows[3:] if pilot else windows


def summarize(script, leaves, windows, output, jit=None):
    stacks = Counter()
    runs = [Counter() for _ in windows]
    for window, stack in fold(script, leaves, windows, jit):
        stacks[stack] += 1
        counts = runs[window]
        counts["samples"] += 1
        bucket = classify(stack)
        counts[bucket] += 1
        if bucket.startswith("b3_"):
            counts["b3"] += 1
        if stack[-1] == "[wasmer-glue]":
            counts["jit_glue"] += 1
        if stack[0] == "[truncated]":
            counts["truncated"] += 1
    if any(not counts for counts in runs):
        raise ValueError("at least one timed sweep has no recorded samples")
    with output.open("w") as stream:
        for stack, count in sorted(stacks.items()):
            stream.write(f"{';'.join(stack)} {count}\n")
    overall = sum(runs, Counter())
    return {
        "samples": overall["samples"],
        "shares": {bucket: overall[bucket] / overall["samples"] for bucket in BUCKETS},
        "runs": [dict(counts) for counts in runs],
    }


def record(args):
    output = args.output.resolve()
    output.mkdir()
    source = args.library.resolve(strict=True)
    library = output / source.name
    shutil.copyfile(source, library)
    library.chmod(0o444)
    executable = args.command[0]
    links = subprocess.check_output(["readelf", "-d", executable], text=True)
    (output / "readelf.txt").write_text(links)
    if not re.search(r"\(NEEDED\).*\[" + re.escape(library.name) + r"\]", links):
        raise ValueError(f"{executable} does not need {library.name}")
    control, ack = (output / name for name in ("control", "ack"))
    for fifo in (control, ack):
        os.mkfifo(fifo)
    # Open both ends so startup and child exit work in either order.
    ctl_fd = os.open(control, os.O_RDWR)
    ack_fd = os.open(ack, os.O_RDWR)
    env = {name: value for name, value in os.environ.items()
           if name not in {"WBB_PROFILE_ALLOC", "WBB_JIT_RANGES"}}
    env.update({
        "WBB_PROFILE_CONTROL": str(control),
        "WBB_PROFILE_ACK": str(ack),
        "LD_LIBRARY_PATH": os.pathsep.join(filter(None, (str(library.parent), os.environ.get("LD_LIBRARY_PATH")))),
    })
    if args.jit_ranges:
        ranges = output / "jit-ranges.txt"
        ranges.touch()
        env["WBB_JIT_RANGES"] = str(ranges)
    perf_data = output / "perf.data"
    perf = [
        args.perf, "record", "-D", "-1", "--control", f"fd:{ctl_fd},{ack_fd}",
        "--clockid", "mono", "--user-callchains", "-e", "task-clock:u", "-F", "997",
        "--call-graph", "dwarf,8192", "-o", str(perf_data), "--",
    ]
    log = output / "sweep.log"
    try:
        with log.open("w") as stream:
            subprocess.run(perf + args.command, env=env, stdout=stream, stderr=subprocess.STDOUT,
                           pass_fds=(ctl_fd, ack_fd), check=True)
    finally:
        os.close(ctl_fd)
        os.close(ack_fd)
        control.unlink()
        ack.unlink()
    mapped = {Path(line.removeprefix("WBB_LIB ").strip()) for line in log.read_text().splitlines()
              if line.startswith("WBB_LIB ")}
    if mapped != {library}:
        raise ValueError(f"expected {library} in the live process maps, saw {mapped}")
    with library.open("rb") as stream:
        digest = hashlib.file_digest(stream, "sha256").hexdigest()
    (output / "lib.sha256").write_text(f"{digest}  {library}\n")
    script = [args.perf, "script", "-i", str(perf_data), "--ns", "--show-mmap-events",
              "-F", "comm,pid,tid,time,ip,sym,dso"]
    for name, options in (("perf.script", ["--no-inline"]), ("leaves.script", ["-G"])):
        with (output / name).open("w") as stream:
            subprocess.run(script + options, env=env, stdout=stream, check=True)
    with (output / "perf.script").open() as stacks, (output / "leaves.script").open() as leaves, log.open() as windows:
        intervals = read_windows(windows, pilot=False)
        jit = None
        if args.jit_ranges:
            windows.seek(0)
            with ranges.open("rb") as addresses:
                jit = jit_lookup(windows, addresses, len(intervals))
        return summarize(stacks, leaves, intervals, output / "sweep.folded.txt", jit)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="action", required=True)
    collect = commands.add_parser("record", help="record a test with sweep control markers")
    collect.add_argument("--perf", default="perf")
    collect.add_argument("--jit-ranges", action="store_true")
    collect.add_argument("--library", required=True, type=Path)
    collect.add_argument("--output", required=True, type=Path)
    collect.add_argument("command", nargs=argparse.REMAINDER)
    parse = commands.add_parser("fold", help="analyze perf script output against sweep windows")
    parse.add_argument("script", type=Path)
    parse.add_argument("leaves", type=Path)
    parse.add_argument("windows", type=Path)
    parse.add_argument("output", type=Path)
    parse.add_argument("--pilot", action="store_true", help="process-wide windows from the old test")
    args = parser.parse_args()
    if args.action == "record":
        args.command = args.command[1:] if args.command[:1] == ["--"] else args.command
        if not args.command:
            parser.error("record requires a test command after --")
        print(json.dumps(record(args)))
    else:
        with args.script.open() as script, args.leaves.open() as leaves, args.windows.open() as windows:
            print(json.dumps(summarize(script, leaves, read_windows(windows, args.pilot), args.output)))


if __name__ == "__main__":
    main()
