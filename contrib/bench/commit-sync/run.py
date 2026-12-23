"""Measure what a commit costs, how much of it is the disk, and what background
sync saves.

    python3 run.py sample --changes 55 --rust commit_worker --go goflat --disk DIR --out FILE
    python3 run.py report FILE
    python3 run.py restart --rust commit_worker --go goflat --disk DIR --out FILE
    python3 run.py report-restart FILE

One `sample` commits 50 blocks to every row with a pause between blocks, then 50
without one. Run it ten times for each size, 55 and 1,000 changed keys. The first
call creates the stores with 200,000 records, and later calls continue them.

With the pause, a round gives each row the same block in turn, and the next row
starts once the last one is on disk. So no two rows use the disk at once, other
load on the machine reaches all of them, and each row rests for at least
PAUSE seconds between its blocks. Without the pause, each row commits TURN blocks
in a row before the next one's turn. Every row must return the same app hash.

`restart` measures the first 20 blocks after a node starts with nothing of its
database in memory: started plainly, and after reading the database files once.
It works on copies of the stores that `sample` made.

A block on a worker's stdin is: one byte, 1 to wait for the disk; two big-endian
uint32, the number of changes and the size of what follows; then for each change
the store's index and key length (one byte each), value length (uint16), key and
value. The worker answers "COMMIT_NS DURABLE_NS HASH".
"""

import argparse
import json
import os
import random
import shutil
import statistics
import struct
import subprocess
import tempfile
import time
from pathlib import Path

# Name, records on mainnet, key length and value length, from the store bench of
# nibiru-node-store.
STORES = (
    ("acc", 1_521_757, 21, 81), ("bank", 1_637_256, 28, 12), ("other", 412_827, 24, 109),
    ("slashing", 1_239_622, 22, 8), ("staking", 148_761, 40, 741), ("wasm", 3_167_377, 60, 125),
)
RECORDS, PAUSE, TURN = 200_000, 1.0, 10
SIZES = (55, 1_000)
ROWS = ("rust", "rust-background", "go", "fsync", "rust-tmpfs", "go-tmpfs")


def record_keys() -> list[tuple[int, bytes]]:
    """The keys of the state: (store index, key), in mainnet's proportions."""
    rng, total = random.Random(1), sum(s[1] for s in STORES)
    counts = [RECORDS * s[1] // total for s in STORES]
    counts[-1] += RECORDS - sum(counts)
    return [(i, rng.randbytes(STORES[i][2])) for i, n in enumerate(counts) for _ in range(n)]


def encode(keys: list[tuple[int, bytes]], rng: random.Random, wait: bool) -> bytes:
    """A block that gives each key a new random value."""
    body = b"".join(
        struct.pack(">BBH", store, len(key), STORES[store][3]) + key + rng.randbytes(STORES[store][3])
        for store, key in keys
    )
    return struct.pack(">BII", wait, len(keys), len(body)) + body


class Worker:
    """A store process."""

    def __init__(self, command: list) -> None:
        self.process = subprocess.Popen(command, stdin=subprocess.PIPE, stdout=subprocess.PIPE)

    def commit(self, block: bytes) -> tuple[int, int, str]:
        self.process.stdin.write(block)
        self.process.stdin.flush()
        commit, durable, app_hash = self.process.stdout.readline().split()
        return int(commit), int(durable), app_hash.decode()

    def disk_bytes(self) -> tuple[int, int]:
        """Bytes read from a disk and sent to one so far."""
        text = Path(f"/proc/{self.process.pid}/io").read_text()
        values = dict(line.split(": ") for line in text.splitlines())
        return int(values["read_bytes"]), int(values["write_bytes"])

    def close(self) -> None:
        self.process.stdin.close()
        if self.process.wait():
            raise SystemExit(f"{self.process.args[0]} failed")


class Fsync:
    """The disk alone: overwrite 4 KiB of an allocated file and sync it."""

    SIZE = 4096

    def __init__(self, path: Path) -> None:
        if not path.exists():
            path.write_bytes(bytes(16 << 20))
        self.fd, self.at = os.open(path, os.O_RDWR), 0
        os.fsync(self.fd)

    def commit(self, _: bytes) -> tuple[int, int, None]:
        page = os.urandom(self.SIZE)
        start = time.perf_counter_ns()
        os.pwrite(self.fd, page, self.at)
        os.fdatasync(self.fd)
        took = time.perf_counter_ns() - start
        self.at = (self.at + self.SIZE) % (16 << 20)
        return took, took, None

    def disk_bytes(self) -> tuple[int, int]:
        return 0, 0

    def close(self) -> None:
        os.close(self.fd)


def warm(folder: Path) -> None:
    """Load every file into the page cache, as on a node that has been running.

    Without this the first commits of a sample wait for reads, not for the sync.
    """
    for path in folder.rglob("*"):
        if path.is_file():
            with path.open("rb") as file:
                while file.read(1 << 20):
                    pass


def evict(folder: Path) -> None:
    """Drop a folder's files, and nothing else, from the page cache."""
    for path in folder.rglob("*"):
        if path.is_file():
            with path.open("rb") as file:
                os.fsync(file.fileno())  # only clean pages can be dropped
                os.posix_fadvise(file.fileno(), 0, 0, os.POSIX_FADV_DONTNEED)


def pressure() -> float:
    """Share of the last minute in which every task waited for a disk."""
    line = Path("/proc/pressure/io").read_text().splitlines()[1]
    return float(line.split("avg60=")[1].split()[0])


def sample(args: argparse.Namespace) -> None:
    disk, memory = args.disk.resolve(), Path("/dev/shm/commit-sync")
    fresh = not (disk / "rust.redb").exists()
    for folder in (disk, memory):
        folder.mkdir(parents=True, exist_ok=True)
    names = [s[0] for s in STORES]
    rows = {
        "rust": Worker([args.rust, disk / "rust.redb", "sync", *names]),
        "rust-background": Worker([args.rust, disk / "background.redb", "background", *names]),
        "go": Worker([args.go, disk / "go", *names]),
        "fsync": Fsync(disk / "fsync"),
        "rust-tmpfs": Worker([args.rust, memory / "rust.redb", "sync", *names]),
        "go-tmpfs": Worker([args.go, memory / "go", *names]),
    }
    keys, seed = record_keys(), time.time_ns()
    rng = random.Random(seed)
    if fresh:
        load = encode(keys, rng, True)
        assert len({w.commit(load)[2] for r, w in rows.items() if r != "fsync"}) == 1

    warm(disk)

    results, size = [], args.changes
    for paused in (True, False):
        # Without a pause, only the last block of a turn waits for the disk. So a
        # turn ends with every block on disk, and none of it reaches the next row.
        blocks = [encode(rng.sample(keys, size), rng, paused or i % TURN == TURN - 1 or i == args.blocks - 1)
                  for i in range(args.blocks)]
        times = {row: [] for row in rows}
        hashes = {row: [] for row in rows}
        order = random.sample(ROWS, len(ROWS))
        before, load = {r: w.disk_bytes() for r, w in rows.items()}, [os.getloadavg()[0], pressure()]

        def commit(row: str, block: bytes) -> None:
            took, durable, app_hash = rows[row].commit(block)
            times[row].append((took, durable))
            hashes[row].append(app_hash)

        if paused:
            for block in blocks:
                start = time.monotonic()
                for i, row in enumerate(order):
                    time.sleep(max(0, start + i * PAUSE / len(order) - time.monotonic()))
                    commit(row, block)
                time.sleep(max(0, start + PAUSE - time.monotonic()))
        else:
            total = dict.fromkeys(rows, 0)
            for at in range(0, args.blocks, TURN):
                for row in order:
                    start = time.perf_counter_ns()
                    for block in blocks[at:at + TURN]:
                        commit(row, block)
                    total[row] += time.perf_counter_ns() - start
                order.append(order.pop(0))
        stores = [tuple(h) for row, h in hashes.items() if row != "fsync"]
        assert len(set(stores)) == 1, "the stores disagree on an app hash"
        for row, worker in rows.items():
            read, wrote = (b - a for a, b in zip(before[row], worker.disk_bytes()))
            results.append({
                "row": row, "changes": size, "paused": paused, "seed": seed, "warm": True,
                "commit_ns": [t[0] for t in times[row]],
                "durable_ns": [t[1] for t in times[row]],
                "total_ns": None if paused else total[row],
                "bytes": wrote // args.blocks, "read_bytes": read // args.blocks,
                "load1": [load[0], os.getloadavg()[0]], "io_full60": [load[1], pressure()],
            })
    for worker in rows.values():
        worker.close()
    with args.out.open("a") as out:
        out.writelines(json.dumps(r) + "\n" for r in results)


def restart(args: argparse.Namespace) -> None:
    results = []
    for size in SIZES:
        # On the same disk as the stores, and removed even after an error.
        with tempfile.TemporaryDirectory(dir=args.disk.resolve().parent, prefix="restart-") as copies:
            results += restart_blocks(args, size, Path(copies))
    with args.out.open("a") as out:
        out.writelines(json.dumps(r) + "\n" for r in results)


def restart_blocks(args: argparse.Namespace, size: int, copies: Path) -> list[dict]:
    """Commit 20 blocks to copies of the stores that start with nothing in memory."""
    disk, names, results = args.disk.resolve(), [s[0] for s in STORES], []
    keys, rng = record_keys(), random.Random(time.time_ns())
    rows, first_read = {}, {}
    for row, name in (("rust", "rust.redb"), ("go", "go")):
        for start in ("plain", "read first"):
            folder = copies / f"{row} {start}"
            folder.mkdir(parents=True)
            source = disk / name
            (shutil.copytree if source.is_dir() else shutil.copy)(source, folder / name)
            evict(folder)
    for folder in random.sample(sorted(copies.iterdir()), 4):
        row, start = folder.name.split(" ", 1)
        begin = time.perf_counter_ns()
        if start == "read first":
            warm(folder)
        first_read[folder.name] = time.perf_counter_ns() - begin
        command = [args.rust, folder / "rust.redb", "sync"] if row == "rust" else [args.go, folder / "go"]
        rows[folder.name] = Worker([*command, *names])
    times, order = {row: [] for row in rows}, list(rows)
    for _ in range(20):
        block, start = encode(rng.sample(keys, size), rng, True), time.monotonic()
        answers = {}
        for row in order:
            took, _, answers[row] = rows[row].commit(block)
            times[row].append(took)
        assert len(set(answers.values())) == 1, "the stores disagree on an app hash"
        order.append(order.pop(0))
        time.sleep(max(0, start + PAUSE - time.monotonic()))
    for row, worker in rows.items():
        results.append({"row": row, "changes": size, "commit_ns": times[row], "first_read_ns": first_read[row],
                        "read_bytes": worker.disk_bytes()[0], "load1": os.getloadavg()[0], "io_full60": pressure()})
        worker.close()
    return results


def report_restart(path: Path) -> str:
    """Tables in milliseconds: the median of the samples with their range."""
    rows, lines = [json.loads(line) for line in path.read_text().splitlines()], []
    for size in SIZES:
        chosen = [r for r in rows if r["changes"] == size]
        names = sorted({r["row"] for r in chosen})
        lines += [
            f"\n### {size:,} changed keys, the first 20 blocks after a restart\n",
            f"{len(chosen) // len(names)} samples, load {min(r['load1'] for r in chosen):.0f} to "
            f"{max(r['load1'] for r in chosen):.0f}.\n",
            "| Start | Reading first | Block 1 | Blocks 2 to 10 | Blocks 11 to 20 | All 20 and the reading |",
            "| --- | ---: | ---: | ---: | ---: | ---: |",
        ]
        for name in names:
            samples = [r for r in chosen if r["row"] == name]
            ms = [[t / 1e6 for t in r["commit_ns"]] for r in samples]
            read = [r["first_read_ns"] / 1e6 for r in samples]
            cells = [read, [m[0] for m in ms], [statistics.median(m[1:10]) for m in ms],
                     [statistics.median(m[10:]) for m in ms], [a + sum(m) for a, m in zip(read, ms)]]
            lines.append(f"| {name} | " + " | ".join(spread(c) for c in cells) + " |")
    return "\n".join(lines)


def spread(values: list[float]) -> str:
    """Median of the samples with their range."""
    return f"{statistics.median(values):.1f} ({min(values):.1f} to {max(values):.1f})"


def per_block(row: dict) -> float:
    """What one block costs the caller, in milliseconds.

    With a pause that is the time until commit returns. Without one, a block also
    waits for the sync before it, so it is the whole run divided by its blocks.
    """
    if row["paused"]:
        return statistics.median(row["commit_ns"]) / 1e6
    return row["total_ns"] / len(row["commit_ns"]) / 1e6


DIFFERENCES = (
    ("Background sync saves", "rust", "rust-background"),
    ("The disk's share, Rust", "rust", "rust-tmpfs"),
    ("The disk's share, Go", "go", "go-tmpfs"),
    ("Rust costs more than Go", "rust", "go"),
)


def report(path: Path, cold: bool) -> str:
    """Tables in milliseconds: the median of the samples with their range."""
    rows = [json.loads(line) for line in path.read_text().splitlines()]
    rows = [r for r in rows if r.get("warm", False) != cold]
    lines = []
    for size in SIZES:
        for paused in (True, False):
            chosen = [r for r in rows if r["changes"] == size and r["paused"] == paused]
            if not chosen:
                continue
            by_row = {row: [r for r in chosen if r["row"] == row] for row in ROWS}
            load = [x for r in by_row["fsync"] for x in r["load1"]]
            io = [x for r in by_row["fsync"] for x in r["io_full60"]]
            lines += [
                f"\n### {size:,} changed keys, {'a pause between blocks' if paused else 'no pause'}\n",
                f"{len(by_row['fsync'])} samples of {len(chosen[0]['commit_ns'])} blocks, load {min(load):.0f} to "
                f"{max(load):.0f}, disk stalls {min(io):.0f} to {max(io):.0f}%.\n",
                f"| Row | {'Commit returns' if paused else 'Per block'} | p99 | On disk | Read | Written |",
                "| --- | ---: | ---: | ---: | ---: | ---: |",
            ]
            for row, samples in by_row.items():
                every = sorted(t for s in samples for t in s["commit_ns"])
                durable = spread([statistics.median(s["durable_ns"]) / 1e6 for s in samples]) if paused else ""
                read, wrote = (statistics.median(s.get(k, 0) for s in samples) / 1024 for k in ("read_bytes", "bytes"))
                lines.append(f"| {row} | {spread([per_block(s) for s in samples])} | "
                             f"{every[len(every) * 99 // 100] / 1e6:.0f} | {durable} | {read:.0f} KiB | {wrote:.0f} KiB |")
            lines += ["\n| Within a sample | Difference |", "| --- | ---: |"]
            for name, slow, fast in DIFFERENCES:
                pairs = zip(by_row[slow], by_row[fast], strict=True)
                lines.append(f"| {name} | {spread([per_block(a) - per_block(b) for a, b in pairs])} |")
    return "\n".join(lines)


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    commands = parser.add_subparsers(required=True)
    run = commands.add_parser("sample")
    again = commands.add_parser("restart")
    again.set_defaults(call=restart)
    for name in ("rust", "go", "disk", "out"):
        for command in (run, again):
            command.add_argument(f"--{name}", type=Path, required=True)
    run.add_argument("--changes", type=int, choices=SIZES, required=True)
    run.add_argument("--blocks", type=int, default=50)
    run.set_defaults(call=sample)
    show = commands.add_parser("report")
    show.add_argument("file", type=Path)
    show.add_argument("--cold", action="store_true", help="samples taken without loading the files first")
    show.set_defaults(call=lambda args: print(report(args.file, args.cold)))
    show = commands.add_parser("report-restart")
    show.add_argument("file", type=Path)
    show.set_defaults(call=lambda args: print(report_restart(args.file)))
    args = parser.parse_args()
    args.call(args)


if __name__ == "__main__":
    main()
