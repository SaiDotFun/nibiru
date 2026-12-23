#!/usr/bin/env python3
"""Measures how far the search service is behind its node, with the block stream
and without it, while transactions arrive.

Usage: behind.py --node URL --node-evm URL --node-log FILE --service BINARY
           --stream SOCKET --work NEW_DIR [--blocks 30]

Two services follow the same node at the same time, so both see the same blocks
and the same load. A block starts when the node logs its commit, and ends when a
`tx_search` for its height gives an answer. The search is sent once /coverage
names the height. The load of the disk is noted too, since every block has to be
written to it before it can be found.

Then it restarts the service with the stream once.

It exits 1 if a service ends, misses a height, or does not use the stream, or if
too few blocks with transactions arrive. It does not judge the times.
"""

import argparse
import json
import math
import os
import pathlib
import statistics
import subprocess
import sys
import threading
import time

import chain
import run

HERE = pathlib.Path(__file__).resolve().parent
STEP = 0.01


class Searches(threading.Thread):
    """Notes when a search first finds each height on one service."""

    def __init__(self, url: str):
        super().__init__(daemon=True)
        self.url, self.times, self.top = url, {}, 0
        self.error, self.on = None, True

    def ask(self, method: str, **params) -> dict:
        return chain.Localnet._result(chain.call(self.url, method, params, timeout=10), method)

    def run(self) -> None:
        try:
            while self.on:
                ranges = self.ask("coverage")["coverage"]
                height = max((int(r["max_height"]) for r in ranges), default=0)
                # Nobody knows when the heights before the first answer arrived.
                for new in range(self.top + 1, height + 1) if self.top else ():
                    self.ask("tx_search", query=f"tx.height = {new}", per_page="1")
                    self.times[new] = time.time()
                self.top = max(self.top, height)
                time.sleep(STEP)
        except (OSError, RuntimeError, KeyError) as e:
            self.error = e


class Commits(threading.Thread):
    """Notes when the node logs the commit of each block. The time in the line
    itself has whole seconds only."""

    def __init__(self, log: pathlib.Path):
        super().__init__(daemon=True)
        self.log, self.times, self.error, self.on = log, {}, None, True

    def run(self) -> None:
        with self.log.open() as log:
            log.seek(0, 2)
            part = ""
            while self.on:
                part += log.readline()
                if not part.endswith("\n"):
                    time.sleep(0.002)
                    continue
                if height := committed(part):
                    self.times[height] = time.time()
                part = ""


def committed(line: str) -> int | None:
    if '"event":"block_committed"' not in line:
        return None
    return int(json.loads(line)["height"])


class Disk(threading.Thread):
    """Samples how busy the disk of a directory is, once a second."""

    def __init__(self, folder: pathlib.Path):
        super().__init__(daemon=True)
        device = os.stat(folder).st_dev
        self.device = [str(os.major(device)), str(os.minor(device))]
        self.samples, self.on = [], True

    def counters(self) -> tuple[int, int, int]:
        for line in pathlib.Path("/proc/diskstats").read_text().splitlines():
            fields = line.split()
            if fields[:2] == self.device:
                # Writes done, milliseconds they took together, milliseconds busy.
                return int(fields[7]), int(fields[10]), int(fields[12])
        raise RuntimeError(f"no disk {':'.join(self.device)}")

    def run(self) -> None:
        while self.on:
            before, start = self.counters(), time.monotonic()
            time.sleep(1)
            after, seconds = self.counters(), time.monotonic() - start
            writes, waited, busy = (b - a for a, b in zip(before, after))
            self.samples.append((busy / seconds / 10, waited / writes if writes else 0))

    def summary(self) -> dict:
        busy, write = zip(*self.samples)
        return {
            "busy_percent": {"median": round(statistics.median(busy)), "max": round(max(busy))},
            "ms_per_write": {
                "median": round(statistics.median(write), 1), "max": round(max(write), 1)
            },
        }  # fmt: skip


def rank(ordered: list[float], percent: int) -> float:
    """The nearest-rank percentile. With fewer than 100 values, p99 is the
    largest one."""
    return ordered[math.ceil(len(ordered) * percent / 100) - 1]


def compare(node: dict, service: dict, heights: list[int]) -> dict:
    """Sums up one service for consecutive heights that both sides have.

    `behind` is the share of the time that the service was that many blocks
    behind, from the first height until the last one is searchable.
    """
    late = sorted((service[h] - node[h]) * 1e3 for h in heights)
    start, end = node[heights[0]], max(service[heights[-1]], node[heights[-1]])
    changes = sorted(
        [(node[h], 1) for h in heights] + [(max(service[h], node[h]), -1) for h in heights],
        key=lambda change: (change[0], -change[1]),  # a block comes before it is searchable
    )
    shares: dict[int, float] = {}
    behind, last = 0, start
    for at, change in changes:
        shares[behind] = shares.get(behind, 0) + at - last
        behind, last = behind + change, at
    return {
        "median_ms": round(statistics.median(late)),
        "p90_ms": round(rank(late, 90)),
        "p99_ms": round(rank(late, 99)),
        "max_ms": round(late[-1]),
        "behind": {n: round(t / (end - start), 3) for n, t in sorted(shares.items()) if t > 0},
    }


def start(options, node: chain.Localnet, name: str, port: int, log: str) -> subprocess.Popen:
    """Starts one of the two services on its own index."""
    command = [
        options.service, "--db", options.work / f"index-{name}", "--node", options.node,
        "--chain-id", node.chain_id, "--listen", f"127.0.0.1:{port}",
        "--blocks-per-second", "100000",
        *(["--stream", options.stream] if name == "stream" else []),
    ]  # fmt: skip
    with (options.work / log).open("w") as out:
        return subprocess.Popen([str(c) for c in command], stdout=out, stderr=out)


def full(node: chain.Localnet, url: str) -> bool:
    """Whether the service has every height the node can serve."""
    ranges = chain.Localnet._result(chain.call(url, "coverage", {}), "coverage")["coverage"]
    return (
        len(ranges) == 1
        and int(ranges[0]["min_height"]) == 1
        and int(ranges[0]["max_height"]) >= node.height() - 1
    )


def with_transactions(node: chain.Localnet, heights: list[int]) -> set[int]:
    found = set()
    for low in range(heights[0], heights[-1] + 1, 20):
        high = min(low + 19, heights[-1])
        metas = node.rpc("blockchain", minHeight=str(low), maxHeight=str(high))["block_metas"]
        found |= {int(m["header"]["height"]) for m in metas if int(m["num_txs"])}
    return found


def measure(options) -> None:
    node = chain.Localnet(options.node, options.node_evm)
    if not options.stream.is_socket():
        raise SystemExit(f"{options.stream} is not a socket, is the node's stream on?")
    options.work.mkdir(parents=True)
    urls, processes = {}, []
    load = None
    try:
        for offset, name in enumerate(("stream", "rpc")):
            port = options.listen + offset
            urls[name] = f"http://127.0.0.1:{port}"
            processes.append(start(options, node, name, port, f"{name}.log"))
        for name, url in urls.items():
            run.wait_for(f"the {name} service", 120, lambda url=url: full(node, url))

        watches = {"node": Commits(options.node_log)}
        watches |= {name: Searches(url) for name, url in urls.items()}
        disk = Disk(options.work)
        for watch in (disk, *watches.values()):
            watch.start()
        with (options.work / "load.txt").open("w") as out:
            load = subprocess.Popen(
                [sys.executable, str(HERE / "load.py"), "--rpc", options.node, "--evm",
                 options.node_evm, "--out", str(options.work / "load.json"),
                 "--rounds", str(options.rounds)],
                stdout=out, stderr=out,
            )  # fmt: skip
            code = load.wait()
        if code:
            raise RuntimeError(f"the load failed, see {options.work / 'load.txt'}")
        time.sleep(3)  # the last blocks become searchable
        disk.on = False
        disk.join()
        for name, watch in watches.items():
            watch.on = False
            watch.join()
            if watch.error:
                raise RuntimeError(f"{name} did not answer: {watch.error}")
        times = {name: watch.times for name, watch in watches.items()}
        (options.work / "times.json").write_text(json.dumps(times))

        common = sorted(set.intersection(*map(set, times.values())))
        if common != list(range(common[0], common[-1] + 1)):
            raise RuntimeError("a height is missing between the first and the last one")
        busy = sorted(with_transactions(node, common))
        if len(busy) < options.blocks:
            raise RuntimeError(f"{len(busy)} blocks with transactions, not {options.blocks}")
        last = busy[options.blocks - 1]
        heights = [h for h in common if busy[0] <= h <= last]
        print(f"{options.blocks} blocks with transactions, heights {heights[0]} to {last}")
        for name in urls:
            print(f"{name:6} {json.dumps(compare(times['node'], times[name], heights))}")
        print(f"disk   {json.dumps(disk.summary())}")
        (options.work / "disk.json").write_text(json.dumps(disk.samples))
        print(f"stream: {run.stream_use(options.work / 'stream.log')}")

        # An ordinary restart. The index must go on without a gap, on the stream.
        processes[0].terminate()
        if code := processes[0].wait(60):
            raise RuntimeError(f"the service stopped with {code}")
        processes[0] = start(options, node, "stream", options.listen, "restart.log")
        run.wait_for("the restarted service", 60, lambda: full(node, urls["stream"]))
        again = options.work / "restart.log"
        run.wait_for("the stream after the restart", 60, lambda: "in use from" in again.read_text())
        time.sleep(5)
        if not full(node, urls["stream"]):
            raise RuntimeError("the restarted service fell behind or has a gap")
        print(f"restart: {run.stream_use(again)}")
        print("".join(f"  {line}\n" for line in again.read_text().splitlines()[1:]), end="")
    finally:
        if load and load.poll() is None:
            load.terminate()
        for process in processes:
            process.terminate()
        codes = [process.wait(30) for process in processes]
    if any(codes):
        raise SystemExit(f"a service ended with {codes}")


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--node", type=chain.loopback, required=True)
    parser.add_argument("--node-evm", type=chain.loopback, required=True)
    parser.add_argument("--service", type=pathlib.Path, required=True)
    parser.add_argument("--stream", type=pathlib.Path, required=True, help="the node's socket")
    parser.add_argument("--node-log", type=pathlib.Path, required=True)
    parser.add_argument("--work", type=pathlib.Path, required=True, help="a new directory")
    parser.add_argument("--listen", type=int, default=28663, help="uses the next port too")
    parser.add_argument("--blocks", type=int, default=30)
    parser.add_argument("--rounds", type=int, default=60, help="of the load")
    measure(parser.parse_args())


if __name__ == "__main__":
    main()
