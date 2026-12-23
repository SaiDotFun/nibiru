#!/usr/bin/env python3
"""Runs the whole comparison of the search service with a Go node on a localnet.

Usage: run.py --service BINARY --searchbench BINARY --memory DIR --work NEW_DIR

The node must already run on this machine, with its indexers on. This command
waits for it, starts the service, sends the load while the service follows, and
compares the two:

1. every loaded transaction, byte for byte
2. ranges on event names with a slash, which Go cannot answer, by counting
3. random searches, receipts and logs, with `searchbench live`
4. memory of the service and of the node, with the scripts in the memory DIR

It exits 1 if a step fails. `searchbench` decides which differences are known.
Logs and results stay in the work directory.
"""

import argparse
import base64
import json
import pathlib
import re
import subprocess
import sys
import time

import chain

HERE = pathlib.Path(__file__).resolve().parent
LISTEN = 28659
METHODS = [
    "tx", "tx_search", "block_search", "event_search",
    "eth_getLogs", "eth_getTransactionReceipt", "eth_getBlockReceipts",
    "eth_getTransactionByHash", "eth_getTransactionLogs",
]  # fmt: skip
SLASH = "wasm-sai/perp/trade.leverage"


def wait_for(what: str, seconds: float, ready):
    """Repeats `ready` until it returns something. A refused chain is final."""
    end = time.monotonic() + seconds
    error = "no answer"
    while time.monotonic() < end:
        try:
            if found := ready():
                return found
        except (OSError, RuntimeError, KeyError) as e:
            error = e
        time.sleep(0.5)
    raise TimeoutError(f"{what} is not ready after {seconds:.0f} s: {error}")


def find_pid(url: str) -> int:
    """The process that listens on the port of a local URL."""
    port = url.rsplit(":", 1)[1]
    command = ["ss", "-ltnpH", f"sport = :{port}"]
    found = re.search(r"pid=(\d+)", subprocess.run(command, capture_output=True, text=True).stdout)
    if not found:
        raise RuntimeError(f"no process of this user listens on port {port}")
    return int(found[1])


def read_counts(report: str) -> str:
    """Checks that `searchbench live` compared every method, and sums it up.

    Its exit code alone would let a program that compares nothing pass.
    """
    row = r"^method (\S+) +(\d+) calls +(\d+) with matches +\d+ errors +(\d+) different +(\d+) known$"
    rows = {name: [int(n) for n in found] for name, *found in re.findall(row, report, re.M)}
    if missing := [name for name in METHODS if name not in rows]:
        raise RuntimeError(f"no request counts for {', '.join(missing)}")
    for name, (_, matched, different, _) in rows.items():
        if different or (name in METHODS and not matched):
            raise RuntimeError(f"{name}: {matched} replies with matches, {different} differ")
    calls, _, _, known = map(sum, zip(*rows.values()))
    texts = re.search(r"^eth_ errors with the same code and another text: (\d+)$", report, re.M)
    reworded = texts[1] if texts else "no count of"
    return (
        f"{calls} calls of {len(rows)} methods, {known} with a known difference, "
        f"{reworded} eth_ errors with another text"
    )


def stream_use(log: pathlib.Path) -> str:
    """Whether the service took blocks from the stream until the end."""
    lines = [line for line in log.read_text().splitlines() if line.startswith("block stream:")]
    if not any("in use from height" in line for line in lines):
        raise RuntimeError(f"the service never used the stream: {lines[-1:]}")
    left = [line for line in lines if "Continuing over RPC" in line]
    if "in use from height" not in lines[-1]:
        raise RuntimeError(f"the stream was not in use at the end: {lines[-1]}")
    return f"in use at the end, left {len(left)} times"


class Run:
    def __init__(self, options):
        self.options = options
        self.node = None
        self.service_url = f"http://127.0.0.1:{options.listen}"
        self.failed: list[str] = []

    def step(self, name: str, action) -> None:
        """Runs a comparison. A failure is reported and later steps still run."""
        start = time.monotonic()
        try:
            detail, outcome = action(), "ok"
        except Exception as e:
            detail, outcome = e, "FAILED"
            self.failed.append(name)
        print(f"{outcome:6} {name} ({time.monotonic() - start:.0f} s): {detail}", flush=True)

    def tool(self, name: str, *command) -> str:
        """Runs a program with its output in the work directory."""
        log = self.options.work / f"{name}.txt"
        with log.open("w") as out:
            code = subprocess.run([str(c) for c in command], stdout=out, stderr=out).returncode
        lines = log.read_text().splitlines() or [""]
        if code:
            raise RuntimeError(f"exit {code}, see {log}: {' | '.join(lines[-3:])[:600]}")
        return f"{lines[-1][:200]} ({log})"

    def service_result(self, method: str, **params):
        return chain.Localnet._result(chain.call(self.service_url, method, params), method)

    def stream_flags(self) -> list:
        return ["--stream", self.options.stream] if self.options.stream else []

    def start_service(self) -> subprocess.Popen:
        log = (self.options.work / "service.log").open("w")
        command = [
            self.options.service,
            "--db", self.options.work / "index",
            "--node", self.options.node,
            "--chain-id", self.node.chain_id,
            "--listen", f"127.0.0.1:{self.options.listen}",
            "--blocks-per-second", "100000",
            *self.stream_flags(),
        ]  # fmt: skip
        process = subprocess.Popen([str(c) for c in command], stdout=log, stderr=log)

        def ready():
            if process.poll() is not None:
                raise SystemExit(f"the service ended with {process.returncode}, see {log.name}")
            return self.service_result("coverage")

        wait_for("the service", 60, ready)
        return process

    def covered(self, height: int):
        """Whether every index holds each height up to this one."""
        report = self.service_result("coverage")
        for name in ("coverage", "evm_coverage"):
            ranges = report.get(name)
            if ranges is None and name == "evm_coverage":
                continue
            if len(ranges) != 1 or int(ranges[0]["min_height"]) != 1:
                return None
            if int(ranges[0]["max_height"]) < height:
                return None
        return report

    def random_comparison(self) -> str:
        program = self.options.searchbench
        if not program.is_file():
            raise RuntimeError(f"nothing was compared: {program} does not exist")
        self.tool(
            "compare", program, "live", "--node", self.options.node,
            "--node-evm", self.options.node_evm, "--rust", self.service_url,
            # Its check of the newest blocks needs transactions that arrive
            # meanwhile, and the load has ended here.
            "--tip", "0",
        )  # fmt: skip
        return read_counts((self.options.work / "compare.txt").read_text())

    def same_transactions(self, load: dict) -> str:
        """Every loaded transaction has the same answer from both servers."""
        for tx in load["txs"]:
            key = base64.b64encode(bytes.fromhex(tx["hash"])).decode()
            go, rust = (
                chain.call(url, "tx", {"hash": key})
                for url in (self.options.node, self.service_url)
            )
            if "result" not in go or go != rust:
                raise RuntimeError(f"{tx}: node {str(go)[:300]}, service {str(rust)[:300]}")
        return f"{len(load['txs'])} transactions are equal"

    def slash_ranges(self, height: int) -> str:
        """Counts a range by hand from the matches of EXISTS, which Go can answer."""
        values, page = [], 1
        while True:
            query = f"{SLASH} EXISTS AND tx.height <= {height}"
            found = self.node.rpc("tx_search", query=query, page=str(page), per_page="100")
            for tx in found["txs"]:
                kind, key = SLASH.rsplit(".", 1)
                events = tx["tx_result"]["events"]
                values.append([
                    int(a["value"])
                    for e in events if e["type"] == kind
                    for a in e["attributes"] if a["key"] == key
                ])  # fmt: skip
            if len(values) >= int(found["total_count"]):
                break
            page += 1
        counts = []
        for limit in (0, 10, 25, 49):
            wanted = sum(any(v > limit for v in tx) for tx in values)
            query = f"{SLASH} > {limit} AND tx.height <= {height}"
            total = int(self.service_result("tx_search", query=query)["total_count"])
            if total != wanted:
                raise RuntimeError(f"{query}: {total} matches, {wanted} by hand")
            counts.append(total)
        if not counts[1] > counts[2] > 0:
            raise RuntimeError(f"the load has too few values to tell: {counts}")
        return f"totals {counts} are right"

    def memory(self) -> str:
        scripts, work = self.options.memory, self.options.work
        self.tool(
            "memory-service",
            sys.executable, scripts / "r4_service.py", "service", self.options.service,
            self.options.node, self.node.chain_id, work / "memory-index", self.options.listen + 1,
            *self.stream_flags(),
        )  # fmt: skip
        self.tool(
            "memory-node",
            sys.executable, scripts / "r4_memory.py", "load", "node",
            find_pid(self.options.node), self.options.node, self.options.node_evm,
        )  # fmt: skip
        peaks = []
        for name in ("service", "node"):
            rows = []
            for line in (work / f"memory-{name}.txt").read_text().splitlines():
                if line.startswith('{"label"'):
                    rows.append(json.loads(line))
            for row in rows:
                if row.get("errors"):
                    raise RuntimeError(f"{name} answered {row['step']} with {row['error']}")
            peaks.append(f"{name} peaks at {max(r.get('peak', r['rss']) for r in rows)} MiB")
        return ", ".join(peaks)

    def all(self) -> None:
        options = self.options
        self.node = wait_for(
            "the node", options.wait, lambda: chain.Localnet(options.node, options.node_evm)
        )
        wait_for("the first block", options.wait, lambda: self.node.height() > 1)
        if not options.service.is_file():
            raise SystemExit(f"{options.service} does not exist")
        options.work.mkdir(parents=True)
        service = self.start_service()
        try:
            loaded = options.work / "load.json"
            print(self.tool(
                "load", sys.executable, HERE / "load.py", "--rpc", options.node, "--evm",
                options.node_evm, "--out", loaded, "--rounds", options.rounds,
            ))  # fmt: skip
            load = json.loads(loaded.read_text())
            last = load["last_height"]
            self.step(
                "coverage",
                lambda: f"all heights to {last}"
                if wait_for("the index", options.wait, lambda: self.covered(last))
                else None,
            )
            self.step("loaded transactions", lambda: self.same_transactions(load))
            self.step("ranges with a slash", lambda: self.slash_ranges(last))
            self.step("random comparison", self.random_comparison)
            if options.stream:
                self.step("block stream", lambda: stream_use(options.work / "service.log"))
        finally:
            service.terminate()
            code = service.wait(30)
        if code:
            self.failed.append(f"service exit code {code}")
        if options.memory:
            self.step("memory", self.memory)


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--node", default="http://127.0.0.1:28657", type=chain.loopback)
    parser.add_argument("--node-evm", default="http://127.0.0.1:28545", type=chain.loopback)
    parser.add_argument("--service", type=pathlib.Path, required=True)
    parser.add_argument("--searchbench", type=pathlib.Path, required=True)
    parser.add_argument("--memory", type=pathlib.Path, help="without it, memory is not measured")
    parser.add_argument("--work", type=pathlib.Path, required=True, help="a new directory")
    parser.add_argument("--stream", type=pathlib.Path, help="socket of the node's block stream")
    parser.add_argument("--listen", type=int, default=LISTEN, help="uses the next port too")
    parser.add_argument("--rounds", type=int, default=20)
    parser.add_argument("--wait", type=float, default=120, help="seconds for the node and index")
    run = Run(parser.parse_args())
    run.all()
    if run.failed:
        sys.exit(f"FAILED: {', '.join(run.failed)}")
    print("everything agrees")


if __name__ == "__main__":
    main()
