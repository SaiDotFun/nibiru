#!/usr/bin/env python3
"""Measures how far the search service is behind its node, with the block stream
and without it, while transactions arrive.

Usage: behind.py --node URL --node-evm URL --service BINARY --stream SOCKET
           --work NEW_DIR [--blocks 30]

Two services follow the same node at the same time, so both see the same blocks
and the same load. A block counts once the node shows it in /status, which is
shortly before its commit ends. It is searchable once /coverage names it.

Then it restarts the service with the stream once.

It exits 1 if a service ends, misses a height, or does not use the stream, or if
too few blocks with transactions arrive. It does not judge the times.
"""

import argparse
import json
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


class Watch(threading.Thread):
    """Notes when a server first has each height."""

    def __init__(self, url: str, method: str, height):
        super().__init__(daemon=True)
        self.url, self.method, self.height = url, method, height
        self.times: dict[int, float] = {}
        self.top, self.error, self.on = 0, None, True

    def run(self) -> None:
        while self.on:
            try:
                answer = chain.call(self.url, self.method, {}, timeout=10)
                height = self.height(answer["result"])
            except (OSError, KeyError) as e:
                self.error = e
                return
            now = time.time()
            # Nobody knows when the heights before the first answer arrived.
            for new in range(self.top + 1, height + 1) if self.top else ():
                self.times[new] = now
            self.top = max(self.top, height)
            time.sleep(STEP)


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
        "p90_ms": round(late[int(len(late) * 0.9)]),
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

        def newest(report):
            return max((int(r["max_height"]) for r in report["coverage"]), default=0)

        watches = {
            "node": Watch(
                options.node, "status", lambda r: int(r["sync_info"]["latest_block_height"])
            ),
            **{name: Watch(url, "coverage", newest) for name, url in urls.items()},
        }
        for watch in watches.values():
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
    parser.add_argument("--work", type=pathlib.Path, required=True, help="a new directory")
    parser.add_argument("--listen", type=int, default=28663, help="uses the next port too")
    parser.add_argument("--blocks", type=int, default=30)
    parser.add_argument("--rounds", type=int, default=60, help="of the load")
    measure(parser.parse_args())


if __name__ == "__main__":
    main()
