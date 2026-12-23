#!/usr/bin/env python3
"""Breaks the search service and its node on purpose, then compares with Go.

Usage: faults.py --node-copy HOME --nibiru BINARY --service BINARY
                 --searchbench BINARY --work NEW_DIR

HOME is the home of a localnet node that is stopped. This command copies it and
runs the copy on its own ports, so a node that still runs is not touched.

1. kill the service twice while it fills its index for the first time
2. kill it while it follows the chain and the node takes load
3. stop the node, and start it again, under a running service
4. delete the index of Ethereum logs and receipts, which the service rebuilds

After each step the whole comparison of run.py must pass. In between, searches
with a known answer run all the time. The service may refuse one, but it must
not answer wrongly, and a kill must not lose a height that was indexed.
"""

import argparse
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


def admits_gaps(method: str, result, answer) -> bool:
    """Whether an event_search reply says that it did not search every height.

    This method lists the ranges it searched instead of refusing, as Go does. A
    client can tell such a page from a full one. No other method may do this.
    """
    return method == "event_search" and lost(heights(answer["coverage"]), heights(result["coverage"])) != []


class Asker(threading.Thread):
    """Repeats searches with a known answer and keeps every wrong reply."""

    def __init__(self, url: str, questions):
        super().__init__(daemon=True)
        self.url, self.questions = url, questions
        self.right, self.refused, self.partial, self.wrong = 0, 0, 0, []
        self.done = threading.Event()

    def run(self):
        while not self.done.wait(0.05):
            for method, params, answer in self.questions:
                try:
                    reply = chain.call(self.url, method, params, timeout=10)
                except (OSError, ValueError):  # it is down, or was killed in mid-reply
                    self.refused += 1
                    continue
                if "result" not in reply:
                    self.refused += 1
                elif reply["result"] == answer:
                    self.right += 1
                elif admits_gaps(method, reply["result"], answer):
                    self.partial += 1
                else:
                    self.wrong.append((method, params, str(reply["result"])[:300]))

    def finish(self) -> str:
        self.done.set()
        self.join(60)
        if self.is_alive():
            raise RuntimeError("a search has not returned for 60 s")
        if self.wrong:
            counts = collections.Counter(method for method, _, _ in self.wrong)
            raise RuntimeError(f"wrong answers {dict(counts)}, first: {self.wrong[0]}")
        if not self.right:
            raise RuntimeError("the service answered no search")
        return f"{self.right} searches right, {self.refused} refused, {self.partial} event pages that name a gap"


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
        """Searches with a fixed upper height, and the answers of the node.

        Later blocks do not change them. They cover the oldest, middle and newest
        transactions, since a height that is still missing must not look empty.
        """
        last = self.node.height() - 1
        everything = f"tx.height <= {last}"
        total = int(self.node.rpc("tx_search", query=everything, per_page="1")["total_count"])
        searches = [
            ("tx_search", {"query": everything, "order_by": "desc"}),
            ("tx_search", {"query": f"message.action EXISTS AND {everything}", "page": "2", "per_page": "20"}),
            ("event_search", {"filter": {"type": "message", "max_height": str(last)}, "limit": "20"}),
        ]
        for page in (1, total // 4, total // 2, 3 * total // 4, total):
            found = self.node.rpc("tx_search", query=everything, page=str(max(1, page)), per_page="1")
            height = found["txs"][0]["height"]
            searches.append(("tx_search", {"query": f"tx.height = {height}"}))
        known = [(method, params, self.node.rpc(method, **params)) for method, params in searches]
        logs = [{"fromBlock": "0x1", "toBlock": hex(last)}]
        known.append(("eth_getLogs", logs, self.node.evm("eth_getLogs", *logs)))
        for method, params, answer in known:
            if not (answer if isinstance(answer, list) else answer.get("txs") or answer.get("events")):
                raise RuntimeError(f"{method} {params} has no match, so it would show nothing")
        return known

    def fault(self, name: str, action) -> None:
        """Runs one step under constant searches, then the whole comparison."""

        def checked():
            asker = Asker(self.service_url, self.questions())
            asker.start()
            try:
                detail = action()
                height = self.catch_up()
                right = asker.right
                run.wait_for("a right answer after the fault", 60, lambda: asker.wrong or asker.right > right)
            finally:
                asker.done.set()
            return f"{detail}, height {height} again, {asker.finish()}"

        self.step(name, checked)
        self.step(f"comparison after: {name}", self.random_comparison)
        report = self.options.work / "compare.txt"
        if report.exists():
            report.rename(report.with_name(f"compare-{name.replace(' ', '-')}.txt"))

    def first_fill(self) -> str:
        """The service starts empty and slow enough to be caught halfway.

        It commits history in batches of up to 1,024 blocks, so a short chain has
        few states in between. The first kill can come before any block is stored.
        """
        rate, seen = self.options.fill_rate, []
        self.start_service(rate)
        time.sleep(self.random.uniform(0, 1))
        seen.append(heights(self.kill(rate)["coverage"]))
        for _ in range(2):
            run.wait_for("part of the first fill", self.options.wait, lambda: self.coverage()["coverage"])
            time.sleep(self.random.uniform(0, 1))
            found = heights(self.kill(rate)["coverage"])
            if found[0][0] == 1 and len(found) == 1:
                raise RuntimeError(f"{found} is complete, so nothing was interrupted: lower --fill-rate")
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
    options = parser.parse_args()
    options.listen = options.ports + 8
    faults = Faults(options)
    faults.all()
    if faults.failed:
        sys.exit(f"FAILED: {', '.join(faults.failed)}")
    print("everything agrees")


if __name__ == "__main__":
    main()
