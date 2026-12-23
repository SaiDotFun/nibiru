#!/usr/bin/env python3
"""Breaks the search service and its node on purpose, then compares with Go.

Usage: faults.py --node-copy HOME --nibiru BINARY --service BINARY
                 --searchbench BINARY --work NEW_DIR

HOME is the home of a localnet node that is stopped. This command copies it and
runs the copy on its own ports, so a node that still runs is not touched.

1. kill the service four times while it fills its index for the first time
2. kill it while it follows the chain and the node takes load
3. stop the node, and start it again, under a running service
4. delete the index of Ethereum logs and receipts, which the service rebuilds

After each step the whole comparison of run.py must pass. In between, searches
with a known answer run all the time. The service may refuse one, but it must
not answer wrongly, and a kill must not lose a height that was indexed.
"""

import argparse
import base64
import collections
import json
import pathlib
import random
import re
import shutil
import signal
import socket
import subprocess
import sys
import threading
import time

import chain
import run

HERE = pathlib.Path(__file__).resolve().parent


class Node:
    """A copy of a stopped localnet node, on ports of its own."""

    def __init__(self, options):
        self.binary, self.home = options.nibiru, options.work / "node"
        self.log = options.work / "node.log"
        self.process = None
        base = options.ports
        self.rpc, self.evm = (f"http://127.0.0.1:{port}" for port in (base, base + 4))
        shutil.copytree(options.node_copy, self.home)
        # It has the identity of the original and must not find its peers.
        (self.home / "config/addrbook.json").unlink(missing_ok=True)
        self.edit("config.toml", r"^pex = .*", "pex = false")
        self.edit("app.toml", r"(^\[api\][^\[]*?^address = ).*$", rf'\1"tcp://127.0.0.1:{base + 6}"')
        self.edit("app.toml", r"^metrics-address = .*", f'metrics-address = "127.0.0.1:{base + 7}"')
        self.flags = [
            "--rpc.laddr", f"tcp://127.0.0.1:{base}", "--rpc.pprof_laddr", "",
            "--p2p.laddr", f"tcp://127.0.0.1:{base + 1}",
            "--grpc.address", f"127.0.0.1:{base + 2}", "--grpc-web.address", f"127.0.0.1:{base + 3}",
            "--json-rpc.enable-indexer", "--json-rpc.address", f"127.0.0.1:{base + 4}",
            "--json-rpc.ws-address", f"127.0.0.1:{base + 5}", "--pruning", "nothing",
        ]  # fmt: skip

    def edit(self, name: str, pattern: str, value: str) -> None:
        path = self.home / "config" / name
        text, count = re.subn(pattern, value, path.read_text(), flags=re.M)
        if count != 1:
            raise RuntimeError(f"{path} has {count} matches for {pattern}")
        path.write_text(text)

    def start(self) -> chain.Localnet:
        with self.log.open("a") as log:
            command = [self.binary, "start", "--home", self.home, *self.flags]
            self.process = subprocess.Popen([str(c) for c in command], stdout=log, stderr=log)

        def ready():
            if self.process.poll() is not None:
                raise SystemExit(f"the node ended with {self.process.returncode}, see {self.log}")
            return chain.Localnet(self.rpc, self.evm)

        return run.wait_for("the node", 120, ready)

    def stop(self) -> None:
        stop(self.process, "the node", self.log)


def stop(process: subprocess.Popen, name: str, log: pathlib.Path) -> None:
    process.send_signal(signal.SIGTERM)
    if code := process.wait(60):
        raise RuntimeError(f"{name} ended with {code}, see {log}")


def require_free(ports) -> None:
    """Another node on one of the ports would get the load and the searches."""
    for port in ports:
        with socket.socket() as probe:
            probe.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
            try:
                probe.bind(("127.0.0.1", port))
            except OSError as e:
                raise SystemExit(f"port {port} is taken, choose other --ports: {e}") from e


def heights(ranges) -> list[tuple[int, int]]:
    return [(int(r["min_height"]), int(r["max_height"])) for r in ranges]


def lost(before, after) -> list[tuple[int, int]]:
    """The ranges that no single later range contains."""
    return [(a, b) for a, b in before if not any(c <= a and b <= d for c, d in after)]


def halfway(ranges: list[tuple[int, int]]) -> bool:
    """Whether a batch of history is stored and the first blocks are missing.

    Before the first batch, only a few of the newest blocks are indexed.
    """
    if ranges and ranges[0][0] == 1:
        raise SystemExit(f"the fill is complete with {ranges}, lower --fill-rate")
    return sum(b - a + 1 for a, b in ranges) > 100


def admits_gaps(method: str, result, answer) -> bool:
    """Whether an event_search reply says that it did not search every height.

    This method lists the ranges it searched instead of refusing, as Go does. A
    client can tell such a page from a full one. No other method may do this.
    """
    return method == "event_search" and lost(heights(answer["coverage"]), heights(result["coverage"])) != []


def count(result) -> int:
    return len(result) if isinstance(result, list) else int(result["total_count"])


def judge(question, reply: dict) -> str:
    """Sorts a reply: right, refused, partial or wrong.

    Refused means that the service says which heights it lacks. Any other error,
    such as "not found" for a transaction that exists, is a wrong answer.
    """
    method, _, answer, growing = question
    if "result" not in reply:
        return "refused" if "not indexed" in json.dumps(reply.get("error")) else "wrong"
    result = reply["result"]
    if result == answer or (growing and result is not None and count(result) >= count(answer)):
        return "right"
    return "partial" if admits_gaps(method, result, answer) else "wrong"


class Asker(threading.Thread):
    """Repeats searches with a known answer and keeps every reply that is not right."""

    def __init__(self, url: str, questions, replies: pathlib.Path):
        super().__init__(daemon=True)
        self.url, self.questions, self.replies = url, questions, replies
        self.right = 0
        self.counts = collections.Counter()
        self.done = threading.Event()

    def run(self):
        with self.replies.open("w") as out:
            while not self.done.wait(0.02):
                for question in self.questions:
                    method, params, _, _ = question
                    try:
                        reply = chain.call(self.url, method, params, timeout=10)
                    except (OSError, ValueError):  # it is down, or was killed in mid-reply
                        self.counts[method, "no reply"] += 1
                        continue
                    kind = judge(question, reply)
                    self.counts[method, kind] += 1
                    if kind == "right":
                        self.right += 1
                    else:
                        out.write(json.dumps([time.time(), kind, method, params, reply]) + "\n")

    def wrong(self) -> int:
        return sum(n for (_, kind), n in self.counts.items() if kind == "wrong")

    def finish(self) -> str:
        self.done.set()
        self.join(60)
        if self.is_alive():
            raise RuntimeError("a search has not returned for 60 s")
        table = ", ".join(f"{method} {kind} {n}" for (method, kind), n in sorted(self.counts.items()))
        if self.wrong():
            raise RuntimeError(f"wrong answers, see {self.replies}: {table}")
        if not self.right:
            raise RuntimeError(f"the service answered no search: {table}")
        return table


class Faults(run.Run):
    def __init__(self, options):
        super().__init__(options)
        self.random = random.Random(options.seed)
        self.service = None
        self.home = None
        self.starts = 0

    def start_service(self, rate: int = 100_000) -> None:
        """Starts the service and waits until it answers."""
        self.starts += 1
        log = self.options.work / f"service-{self.starts}.log"
        command = [
            self.options.service, "--db", self.options.work / "index", "--node", self.options.node,
            "--chain-id", self.node.chain_id, "--listen", f"127.0.0.1:{self.options.listen}",
            "--blocks-per-second", rate,
        ]  # fmt: skip
        with log.open("w") as out:
            self.service = subprocess.Popen([str(c) for c in command], stdout=out, stderr=out)
        self.service_log = log
        run.wait_for("the service", 60, self.coverage)

    def alive(self) -> None:
        if self.service.poll() is not None:
            raise RuntimeError(f"the service ended with {self.service.returncode}, see {self.service_log}")

    def coverage(self) -> dict:
        if self.service.poll() is not None:
            # wait_for repeats RuntimeError, and an ended service never answers.
            raise SystemExit(f"the service ended with {self.service.returncode}, see {self.service_log}")
        return self.service_result("coverage")

    def kill(self, rate: int = 100_000) -> dict:
        """Kills the service without warning. What it had indexed must remain.

        Returns the coverage from just before.
        """
        before = self.coverage()
        self.service.kill()
        self.service.wait()
        self.start_service(rate)
        after = self.coverage()
        for name in ("coverage", "evm_coverage"):
            if gone := lost(heights(before[name]), heights(after[name])):
                raise RuntimeError(f"{name} lost {gone}: {after[name]}")
        return before

    def catch_up(self) -> int:
        height = self.node.height() - 1  # the service publishes a block after its successor
        run.wait_for(f"height {height}", self.options.wait, lambda: self.covered(height))
        self.alive()
        return height

    def questions(self):
        """Calls of every method, with the answers of the node.

        They name the oldest, middle and newest transactions, since a height that
        is still missing must not look empty. Most have a fixed upper height. The
        others may only find more later, and compare their counts.
        """
        last = self.node.height() - 1
        everything = f"tx.height <= {last}"
        total = int(self.node.rpc("tx_search", query=everything, per_page="1")["total_count"])
        fixed = [
            ("tx_search", {"query": everything, "order_by": "desc"}),
            ("tx_search", {"query": f"message.action EXISTS AND {everything}", "page": "2", "per_page": "20"}),
            ("tx_search", {"filter": {"max_height": str(last), "events": [{"type": "message", "attributes": [{"key": "action", "exists": True}]}]}}),
            ("block_search", {"query": f"block.height <= {last}", "per_page": "2", "order_by": "asc"}),
            ("event_search", {"filter": {"type": "message", "max_height": str(last)}, "limit": "20"}),
        ]
        for page in sorted({1, total // 4, total // 2, 3 * total // 4, total} - {0}):
            tx = self.node.rpc("tx_search", query=everything, page=str(page), per_page="1")["txs"][0]
            fixed += [
                ("tx", {"hash": base64.b64encode(bytes.fromhex(tx["hash"])).decode()}),
                ("tx_search", {"query": f"tx.hash = '{tx['hash']}'"}),
                ("tx_search", {"query": f"tx.hash = '{tx['hash']}' AND {everything}"}),
                ("tx_search", {"filter": {"hash": tx["hash"]}}),
                ("tx_search", {"query": f"tx.height = {tx['height']}"}),
            ]
        growing = [
            ("tx_search", {"query": "tx.height > 0", "per_page": "1"}),
            ("tx_search", {"query": "message.action EXISTS", "per_page": "1"}),
            ("block_search", {"query": "block.height > 0", "per_page": "1"}),
        ]
        known = [(m, p, self.node.rpc(m, **p), False) for m, p in fixed]
        known += [(m, p, self.node.rpc(m, **p), True) for m, p in growing]
        logs = self.node.evm("eth_getLogs", {"fromBlock": "0x1", "toBlock": hex(last)})
        known.append(("eth_getLogs", [{"fromBlock": "0x1", "toBlock": hex(last)}], logs, False))
        known.append(("eth_getLogs", [{"fromBlock": "0x1"}], logs, True))
        for log in (logs[0], logs[len(logs) // 2], logs[-1]) if logs else ():
            block = [{"blockHash": log["blockHash"]}]
            known.append(("eth_getLogs", block, self.node.evm("eth_getLogs", *block), False))
            # Go has no eth_getBlockReceipts, so its answer is made of single receipts.
            hashes = self.node.evm("eth_getBlockByHash", log["blockHash"], False)["transactions"]
            receipts = [self.node.evm("eth_getTransactionReceipt", h) for h in hashes]
            known.append(("eth_getTransactionReceipt", [hashes[0]], receipts[0], False))
            known.append(("eth_getBlockReceipts", [log["blockNumber"]], receipts, False))
            known.append(("eth_getBlockReceipts", [log["blockHash"]], receipts, False))
        for method, params, answer, _ in known:
            if not answer or (isinstance(answer, dict) and answer.get("total_count") == "0"):
                raise RuntimeError(f"{method} {params} has no match, so it would show nothing")
        return known

    def fault(self, name: str, action) -> None:
        """Runs one step under constant searches, then the whole comparison."""

        def checked():
            asker = Asker(self.service_url, self.questions(), self.options.work / f"replies-{name.replace(' ', '-')}.jsonl")
            asker.start()
            try:
                detail = action()
                height = self.catch_up()
                right = asker.right
                run.wait_for("a right answer after the fault", 60, lambda: asker.wrong() or asker.right > right)
            finally:
                asker.done.set()
            return f"{detail}, height {height} again, {asker.finish()}"

        self.step(name, checked)
        if self.options.only_first_fill:
            return
        self.step(f"comparison after: {name}", self.random_comparison)
        report = self.options.work / "compare.txt"
        if report.exists():
            report.rename(report.with_name(f"compare-{name.replace(' ', '-')}.txt"))

    def first_fill(self) -> str:
        """The service starts empty and slow enough to be caught halfway.

        The kills come in the first second, with only the newest blocks indexed, and
        twice with a batch of history stored. Batches hold up to 1,024 blocks, so
        the chain must be longer than that.
        """
        rate, seen = self.options.fill_rate, []
        self.start_service(rate)
        time.sleep(self.random.uniform(0, 1))
        seen.append(heights(self.kill(rate)["coverage"]))
        run.wait_for("the first block", self.options.wait, lambda: self.coverage()["coverage"])
        time.sleep(self.random.uniform(0, 1))
        seen.append(heights(self.kill(rate)["coverage"]))
        # Twice, so that a start from this state is interrupted as well.
        for _ in range(2):
            run.wait_for(
                "a batch of history", self.options.wait,
                lambda: halfway(heights(self.coverage()["coverage"])),
            )  # fmt: skip
            time.sleep(self.random.uniform(0, 1))
            found = heights(self.kill(rate)["coverage"])
            halfway(found)  # the fill may have ended while this slept
            seen.append(found)
        return f"killed with {seen} indexed"

    def following(self) -> str:
        work, kills = self.options.work, 0
        with (work / "load.txt").open("w") as out:
            load = subprocess.Popen([
                sys.executable, str(HERE / "load.py"), "--rpc", self.options.node, "--evm",
                self.options.node_evm, "--out", str(work / "load.json"), "--rounds", str(self.options.rounds),
            ], stdout=out, stderr=out)  # fmt: skip
        try:
            while load.poll() is None or kills < 3:
                time.sleep(self.random.uniform(0.5, 4))
                self.kill()
                kills += 1
        finally:
            load.terminate()
        if load.wait():
            raise RuntimeError(f"the load failed, see {work / 'load.txt'}")
        sent = json.loads((work / "load.json").read_text())
        self.catch_up()
        return f"{kills} kills, {self.same_transactions(sent)}"

    def node_restart(self) -> str:
        before = self.node.height()
        self.home.stop()
        time.sleep(5)
        self.alive()
        self.home.start()
        run.wait_for("new blocks", 120, lambda: self.node.height() > before + 3)
        self.alive()
        return f"node stopped at {before}, the same service process follows it"

    def without_evm_index(self) -> str:
        index, before = self.options.work / "index.evm", self.coverage()
        stop(self.service, "the service", self.service_log)
        if not index.is_dir():
            raise RuntimeError(f"{index} does not exist, so nothing was deleted")
        shutil.rmtree(index)
        self.start_service()
        after = self.coverage()
        if gone := lost(heights(before["coverage"]), heights(after["coverage"])):
            raise RuntimeError(f"the main index lost {gone}")
        self.catch_up()
        return f"deleted at {heights(before['evm_coverage'])}, first seen again at {heights(after['evm_coverage'])}"

    def all(self) -> None:
        options = self.options
        for program in (options.nibiru, options.service, options.searchbench):
            if not program.is_file():
                raise SystemExit(f"{program} does not exist")
        require_free(range(options.ports, options.ports + 9))
        options.work.mkdir(parents=True)
        print(f"seed {options.seed}", flush=True)
        self.home = Node(options)
        options.node, options.node_evm = self.home.rpc, self.home.evm
        try:
            self.node = self.home.start()
            before = self.node.height()
            run.wait_for("new blocks", 120, lambda: self.node.height() > before)
            self.fault("first fill", self.first_fill)
            if options.only_first_fill:
                return
            self.fault("following", self.following)
            self.fault("node restart", self.node_restart)
            self.fault("evm index deleted", self.without_evm_index)
            self.step("service stops", lambda: stop(self.service, "the service", self.service_log))
        finally:
            for process in (self.service, self.home.process):
                if process and process.poll() is None:
                    process.kill()


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--node-copy", type=pathlib.Path, required=True, help="home of a stopped node")
    parser.add_argument("--nibiru", type=pathlib.Path, required=True)
    parser.add_argument("--service", type=pathlib.Path, required=True)
    parser.add_argument("--searchbench", type=pathlib.Path, required=True)
    parser.add_argument("--work", type=pathlib.Path, required=True, help="a new directory")
    parser.add_argument("--ports", type=int, default=30657, help="uses this port and the next eight")
    parser.add_argument("--fill-rate", type=int, default=100, help="blocks per second in the first fill")
    parser.add_argument("--rounds", type=int, default=3)
    parser.add_argument("--seed", type=int, default=1, help="moments of the kills")
    parser.add_argument("--wait", type=float, default=120)
    parser.add_argument("--only-first-fill", action="store_true", help="skip the other faults and the comparison")
    options = parser.parse_args()
    options.listen = options.ports + 8
    faults = Faults(options)
    faults.all()
    if faults.failed:
        sys.exit(f"FAILED: {', '.join(faults.failed)}")
    print("everything agrees")


if __name__ == "__main__":
    main()
