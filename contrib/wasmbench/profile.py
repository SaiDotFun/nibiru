#!/usr/bin/env python3
"""Record and classify user-space samples from the timed sweep."""

import argparse
import hashlib
import json
import os
import re
import subprocess
from collections import Counter, defaultdict
from pathlib import Path


HEADER = re.compile(r"^\s*.+?\s+(\d+)/(\d+)\s+(\d+)\.(\d{9}):\s*(.*)$")
MMAP = re.compile(r"^PERF_RECORD_MMAP2 \S+: \[0x([0-9a-f]+)\(0x([0-9a-f]+)\).*\]: (\S+) (.+)$")
FRAME = re.compile(r"^\s*([0-9a-f]+) (.+) \((.*)\)$")
CALLBACK = re.compile(
    r"(?:/lib/wasmvm/internal/api\.|(?:^|\W)_?cgoexp_[0-9a-f]+_)"
    r"c(?:Get|Set|Delete|Scan|Next(?:Key|Value)?|QueryExternal|HumanAddress|CanonicalAddress)(?:$|\.|_cgo)"
    r"|^c(?:Get|Set|Delete|Scan|Next(?:Key|Value)?|QueryExternal)_cgo$"
)
STORE = re.compile(r"/(?:store/(?:gaskv|cachekv|prefix|iavl)|cosmos/iavl|cockroachdb/pebble)[/.]")
BOUNDARY = re.compile(
    r"^runtime\.(?:cgocall|cgocallback\w*|exitsyscall\w*|entersyscall\w*)(?:\.|$)"
    r"|^crosscall2(?:\.|$)|_Cfunc_|C\.GoBytes"
    r"|(?:^|\.)(?:newUnmanagedVector|copyAndDestroyUnmanagedVector|copyU8Slice|"
    r"storeIterator|retrieveIterator|recoverPanic)(?:\.|$)"
    r"|^libwasmvm!(?:new_unmanaged_vector|destroy_unmanaged_vector)$"
)
GC = re.compile(r"^runtime\.(?:gcBgMarkWorker|gcAssistAlloc|bgsweep|mallocgcLarge|"
                r"gcStart|gcMarkDone|gcDrain|scanObject|sweepone|deductAssistCredit|\(\*mcache\)\.refill)")
KEEPER = re.compile(r"/x/wasm/|\.EndBlock(?:er)?(?:\.|$)")
ANCHOR = re.compile(r"^runtime\.(?:goexit|mstart|rt0_go|main)(?:\.|$)|"
                    r"\.compareSweepSamples$|\.EndBlock(?:er)?(?:\.|$)")
BUCKETS = ("b1", "b2", "b3", "b4", "b5", "b6", "unclassified", "truncated")


def classify(stack):
    """Walk from the leaf and use the nearest marker. Input is root first."""
    inward = stack[::-1]
    for i, frame in enumerate(inward):
        callers = inward[i + 1:]
        if frame == "[anon-exec]":
            return "b1"
        if GC.search(frame):
            return "b6"
        if STORE.search(frame) and any(CALLBACK.search(f) for f in callers):
            return "b4"
        if CALLBACK.search(frame) or BOUNDARY.search(frame):
            return "b3"
        if frame.startswith("libwasmvm!"):
            # Only a callback marker reached before the outer Go-to-Rust call
            # can make a native frame part of the Go boundary.
            for caller in callers:
                if CALLBACK.search(caller) or (BOUNDARY.search(caller) and not caller.startswith("runtime.")):
                    return "b3"
                if caller.startswith(("runtime.cgocall", "libwasmvm!wasmer_")):
                    break
            return "b2"
        if frame.startswith(("encoding/json.Marshal", "encoding/json.Unmarshal")):
            if any("/lib/wasmvm." in f or "/lib/wasmvm/" in f for f in callers):
                return "b3"
        if KEEPER.search(frame) and "_test." not in frame:
            return "b5"
    return "unclassified"


def fold(script, leaves, windows):
    """Yield (window, folded stack), retaining every sample in each window."""
    maps = defaultdict(list)
    frames = []
    current = None
    leaf = None
    # perf script can print an empty callchain even when the sampled IP is known.
    sampled_ips = {}
    for line in leaves:
        if (header := HEADER.match(line)) and (frame := FRAME.match(header[5])):
            sampled_ips[header.groups()[:4]] = frame
    for line in script:
        header = HEADER.match(line)
        if header:
            if current is not None:
                yield current, folded(frames or [leaf])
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
                        leaf = frame_name(sampled_ips.get(header.groups()[:4]), maps[pid])
                        break
        elif current is not None and (frame := FRAME.match(line)):
            frames.append(frame_name(frame, maps[pid]))
    if current is not None:
        yield current, folded(frames or [leaf])


def frame_name(frame, maps):
    if frame is None:
        return "[unknown]"
    address, symbol, library = frame.groups()
    ip = int(address, 16)
    if library in ("[unknown]", "//anon", "[anon]") or re.fullmatch(r"/tmp/perf-\d+\.map", library):
        anonymous = next((anon for begin, end, anon in reversed(maps) if begin <= ip < end), False)
        return "[anon-exec]" if anonymous else symbol.replace(";", ",")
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


def summarize(script, leaves, windows, output):
    stacks = Counter()
    runs = [Counter() for _ in windows]
    for window, stack in fold(script, leaves, windows):
        stacks[stack] += 1
        counts = runs[window]
        counts["samples"] += 1
        counts[classify(stack)] += 1
        if stack[0] == "[truncated]":
            counts["truncated"] += 1
    if any(not counts for counts in runs):
        raise ValueError("at least one timed sweep has no recorded samples")
    with output.open("w") as stream:
        for stack, count in sorted(stacks.items()):
            stream.write(f"{';'.join(stack)} {count}\n")
    overall = sum(runs, Counter())
    print(json.dumps({
        "samples": overall["samples"],
        "shares": {bucket: overall[bucket] / overall["samples"] for bucket in BUCKETS},
        "runs": [dict(counts) for counts in runs],
    }))


def record(args):
    output = args.output.resolve()
    output.mkdir()
    library = args.library.resolve(strict=True)
    executable = args.command[0]
    links = subprocess.check_output(["readelf", "-d", executable], text=True)
    (output / "readelf.txt").write_text(links)
    if not re.search(r"\(NEEDED\).*\[" + re.escape(library.name) + r"\]", links):
        raise ValueError(f"{executable} does not need {library.name}")
    with library.open("rb") as stream:
        digest = hashlib.file_digest(stream, "sha256").hexdigest()
    control, ack = (output / name for name in ("control", "ack"))
    for fifo in (control, ack):
        os.mkfifo(fifo)
    # Open both ends so startup and child exit work in either order.
    ctl_fd = os.open(control, os.O_RDWR)
    ack_fd = os.open(ack, os.O_RDWR)
    env = os.environ | {
        "WBB_PROFILE_CONTROL": str(control),
        "WBB_PROFILE_ACK": str(ack),
        "LD_LIBRARY_PATH": os.pathsep.join(filter(None, (str(library.parent), os.environ.get("LD_LIBRARY_PATH")))),
    }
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
    (output / "lib.sha256").write_text(f"{digest}  {library}\n")
    script = [args.perf, "script", "-i", str(perf_data), "--ns", "--show-mmap-events",
              "-F", "comm,pid,tid,time,ip,sym,dso"]
    for name, options in (("perf.script", ["--no-inline"]), ("leaves.script", ["-G"])):
        with (output / name).open("w") as stream:
            subprocess.run(script + options, env=env, stdout=stream, check=True)
    with (output / "perf.script").open() as stacks, (output / "leaves.script").open() as leaves, log.open() as windows:
        summarize(stacks, leaves, read_windows(windows, pilot=False), output / "sweep.folded.txt")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="action", required=True)
    collect = commands.add_parser("record", help="record a test with sweep control markers")
    collect.add_argument("--perf", default="perf")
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
        record(args)
    else:
        with args.script.open() as script, args.leaves.open() as leaves, args.windows.open() as windows:
            summarize(script, leaves, read_windows(windows, args.pilot), args.output)


if __name__ == "__main__":
    main()
