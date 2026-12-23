#!/usr/bin/env python3
"""What our apps and indexers receive from nibirud, next to a Go node.

  feeds.py NIBID NIBIRUD CLIENTS SEED CONTRACT.wasm CHAIN HOME SDK

The arguments are those of clients.py, whose start and transactions it uses. SDK
is a folder where `bun add @nibiruchain/nibijs` ran. `feeds.ts` listens to both
nodes. In between, the connections close, a transfer follows, the connections
open again, and at last both nodes stop and start.

Two kinds of checks follow. In each node, an event must say what `block` and
`block_results` answer for its height, no height may be missing on a connection,
and `tx_search` must have the transactions of the gap. Between the nodes, the
same transactions must give the same events, results and search, field by field.
Hashes and times differ, because the nodes make their own blocks.
"""

import json
import shutil
import subprocess
import sys
import time
import urllib.request
from collections import Counter
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
from typing import Any

import clients
from clients import CHAIN, HOME, NIBID, NODES, RECIPIENT, RPC, SEED, TIME, differences

SDK = Path(sys.argv[8]).resolve()
RICH = "9" * 24 + "unibi"  # more than anybody has


# A chain without Sai has none of sai-keeper's types, so its filter takes these too.
FILTERED = ("transfer", "wasm")


class Listener:
    def __init__(self, node: str, types: tuple[str, ...] = FILTERED) -> None:
        self.node = node
        self.file = HOME / f"{node}.jsonl"
        host = f"127.0.0.1:{NODES[node] + RPC}"
        command = ["bun", "feeds.ts", host, RECIPIENT, str(self.file), *types]
        pipe = subprocess.PIPE
        self.process = subprocess.Popen(
            command, cwd=SDK, stdin=pipe, stdout=pipe, text=True
        )

    def tell(self, command: str) -> None:
        print(command, file=self.process.stdin, flush=True)
        if not command.startswith("end"):
            assert self.process.stdout.readline().strip() == command

    def last_height(self) -> int:
        return max(height_of(result) for *_, result in Received(self.node).events)


# These differ between two runs of the same node.
OWN = {"height", "hash", "time", "timestamp", "txhash"} | {
    f"{name}_hash"
    for name in ("last_commit", "app", "last_results", "tx", "data", "evidence")
}


class Received:
    """What one node sent. Dictionaries keep the order of the fields."""

    def __init__(self, node: str) -> None:
        self.events: list[tuple[int, str, Any]] = []
        self.replies: list[Any] = []
        self.cosmjs: dict[str, list[Any]] = {}
        self.blocks: dict[int, Any] = {}
        self.results: dict[int, Any] = {}
        self.search: dict[str, Any] = {}
        self.wrong: list[str] = []
        self.filtered: set[str] = set()  # the types that the filter takes
        for line in (HOME / f"{node}.jsonl").read_text().splitlines():
            line = json.loads(line)
            source, value = line["from"], line["value"]
            if source.startswith("CosmJS"):
                self.cosmjs.setdefault(source, []).append(value)
            elif source != "closed":
                self.add(source, line["connection"], json.loads(value))

    def add(self, source: str, connection: int, answer: Any) -> None:
        result = answer.get("result", {})
        if source == "socket" and result.keys() & {"data", "height"}:
            self.events.append((connection, answer["id"], result))
        elif source == "socket":
            self.replies.append(answer)
            if result.get("query", "").startswith("filter:"):
                query = json.loads(result["query"].removeprefix("filter:"))
                self.filtered = {entry["type"] for entry in query["any"]}
        elif source == "block":
            self.blocks[int(result["block"]["header"]["height"])] = result
        elif source == "block_results":
            self.results[int(result["height"])] = result
        else:
            self.search[source] = result

    def same(self, what: str, found: Any, wanted: Any) -> None:
        self.wrong += [f"{what}{place}" for place in different(wanted, found)[:1]]

    def transactions(self) -> dict[str, Any]:
        """Of the events, by hash."""
        frames = [r for _, name, r in self.events if name == "tx"]
        return {r["events"]["tx.hash"][0]: r for r in frames}


def different(go: Any, rust: Any) -> list[str]:
    if json.dumps(go) == json.dumps(rust):
        return []
    return differences(go, rust) or [": the order of the fields"]


def height_of(result: dict[str, Any]) -> int:
    value = result.get("data", {}).get("value", result)
    value = value.get("TxResult") or value.get("block") or value
    return int(value.get("header", value)["height"])


def rows(types: set[str], events: list[Any], index: int | None = None) -> list[Any]:
    """What sai-keeper's filter takes from the events of a block or of one
    transaction."""
    found, places = [], {"begin_block": 0, "end_block": 0, "tx": 0}
    for event in events:
        values: dict[str, str] = {}
        for attribute in event["attributes"]:
            values.setdefault(attribute["key"], attribute["value"])
        phase = "tx"
        if index is None:
            begin = values.pop("mode") == "BeginBlock"
            phase = "begin_block" if begin else "end_block"
        row = {"phase": phase} | ({} if index is None else {"tx_index": index})
        row |= {"event_index": places[phase], "event": {event["type"]: values}}
        places[phase] += 1
        if event["type"] in types:
            found.append(row)
    return sorted(found, key=lambda row: row["phase"] == "end_block")


def without_defaults(result: dict[str, Any]) -> dict[str, Any]:
    """An event leaves out what is empty, `block_results` does not."""
    return {k: v for k, v in result.items() if v}


def check(node: Received) -> None:
    """An event says what the node answers later for that height."""
    seen: dict[tuple[int, str], list[int]] = {}
    for connection, name, result in node.events:
        height = height_of(result)
        seen.setdefault((connection, name), []).append(height)
        if height not in node.blocks:
            continue  # newer than what the listener read
        block, results = node.blocks[height], node.results[height]
        at = f"{name} at {height}"
        value = result.get("data", {}).get("value", {})
        if name == "live-state":
            node.same(at, value["header"], block["block"]["header"])
        elif name == "block":
            node.same(at, value["block"], block["block"])
            node.same(at, value["block_id"], block["block_id"])
            events = value["result_finalize_block"]["events"]
            node.same(at, events, results["finalize_block_events"])
        elif name.startswith("tx"):
            tx = value["TxResult"]
            index = tx.get("index", 0)
            node.same(at, tx["tx"], block["block"]["data"]["txs"][index])
            wanted = without_defaults(results["txs_results"][index])
            node.same(at, without_defaults(tx["result"]), wanted)
        elif "tx_hash" in result:
            index = result["events"][0]["tx_index"]
            events = results["txs_results"][index]["events"]
            node.same(at, result["events"], rows(node.filtered, events, index))
        else:
            events = rows(node.filtered, results["finalize_block_events"])
            node.same(at, result.get("events", []), events)
    for (connection, name), heights in seen.items():
        whole = list(range(heights[0], heights[-1] + 1))
        if name in ("live-state", "block") and heights != whole:
            node.wrong.append(f"{name}, connection {connection}: {heights}")

    # The search has every transaction.
    found = node.search["tx_search asc"]["txs"]
    node.same("tx_search desc", node.search["tx_search desc"]["txs"], found[::-1])
    hashes = [tx["hash"] for tx in found]
    count = sum(len(b["block"]["data"]["txs"]) for b in node.blocks.values())
    node.same("transactions in the blocks", len(hashes), count)
    for tx in found:
        results = node.results[int(tx["height"])]["txs_results"]
        node.same("tx_search", tx["tx_result"], results[tx["index"]])


def check_steps(node: Received) -> None:
    """What `use` did: a gap with one transaction, and a block with five."""
    found = node.search["tx_search asc"]["txs"]
    missed = [tx for tx in found if tx["hash"] not in node.transactions()]
    node.same("transactions while the connection was closed", len(missed), 1)
    most = max(Counter(tx["height"] for tx in found).values())
    node.same("transactions in one block", most, 5)


def shown(value: Any) -> Any:
    """Without what differs between two runs of the same node."""
    if isinstance(value, dict):
        hidden = {k: type(value[k]).__name__ for k in OWN & value.keys()}
        # Go's map of events has no order.
        if "tm.event" in value:
            value = dict(sorted(value.items())) | {"tx.height": [], "tx.hash": []}
        return {k: hidden.get(k) or shown(v) for k, v in value.items()}
    if isinstance(value, list):
        return [shown(v) for v in value]
    return TIME.sub("TIME", value) if isinstance(value, str) else value


def comparisons(node: Received) -> dict[str, Any]:
    """For both nodes. Without the undelegation, whose answer and gas depend on
    the time of the block: clients.py compares it."""
    found = node.search["tx_search asc"]["txs"]
    found = [tx for tx in found if "MsgUndelegate" not in tx["tx_result"]["log"]]
    heights = [int(tx["height"]) for tx in found]
    decoded = [tx for tx in node.cosmjs["CosmJS tx"] if tx["height"] in heights]
    searched = node.cosmjs["CosmJS tx_search"][0]["txs"]
    events = [(name, r) for _, name, r in node.events if height_of(r) in heights]
    named = {
        "transactions in each block": list(Counter(heights).values()),
        "replies and errors of the subscriptions": sorted(map(json.dumps, node.replies)),
        "CosmJS, transactions": decoded,
        "CosmJS, transactions to one address": node.cosmjs["CosmJS tx to recipient"],
        "CosmJS, tx_search": [tx for tx in searched if tx["height"] in heights],
        "CosmJS, tx_search to one address": node.cosmjs["CosmJS tx_search to recipient"],
        "CosmJS, errors": sorted((k, v) for k, v in node.cosmjs.items() if "error" in k),
        "CosmJS, ends": sorted(k for k in node.cosmjs if "complete" in k),
        "block_results of the transactions": [node.results[h] for h in heights],
        "block_results of the next blocks": [node.results[h + 1] for h in heights],
        "tx_search": found,
        "codes": [tx["tx_result"]["code"] for tx in found],
    }
    for name in ("tx", "tx to recipient"):
        named[f"events, {name}"] = [r for n, r in events if n == name]
    intents = [r for n, r in events if n == "intents"]
    named["events, intents of transactions"] = [r for r in intents if "tx_hash" in r]
    return shown(named)


def send(node: str, coins: str) -> None:
    """A transfer to the recipient. Without a simulation, so it may fail."""
    clients.run(
        *(NIBID, "tx", "bank", "send", "node0", RECIPIENT, coins, "-y"),
        *("--node", f"tcp://127.0.0.1:{NODES[node] + RPC}"),
        *("--chain-id", "nibiru-localnet-0", "--keyring-backend", "test"),
        *("--home", HOME / "go", "--fees", "30000unibi", "--gas", "200000"),
    )
    clients.wait_for_blocks(node, clients.height(node) + 3)


def signed(node: str, sequence: int, account: str, *message: str) -> str:
    """The bytes of a transaction from node0, in base64."""
    where = [
        *("--chain-id", "nibiru-localnet-0", "--keyring-backend", "test"),
        *("--home", HOME / "go", "--from", "node0", "--output", "json"),
    ]
    fee = ("--fees", "60000unibi", "--gas", "600000")
    file = HOME / f"{node}-tx.json"
    file.write_text(clients.run(NIBID, "tx", *message, *where, *fee, "--generate-only"))
    number = ("--offline", "--account-number", account, "--sequence", sequence)
    file.write_text(clients.run(NIBID, "tx", "sign", file, *where, *number))
    return clients.run(NIBID, "tx", "encode", file).strip()


def fill_a_block(node: str) -> None:
    """Five transactions in one block. The second fails, the third is a call."""
    owner = clients.key()
    account = clients.rest(node, f"/cosmos/auth/v1beta1/accounts/{owner}")["account"]
    account = account.get("base_account", account)
    made = (r["events"].get("instantiate._contract_address") for *_, r in
            Received(node).events if "events" in r and "data" in r)
    contract = next(address[0] for address in made if address)

    def transfer(coins: str) -> list[str]:
        return ["bank", "send", owner, RECIPIENT, coins]

    messages = [
        *(transfer("1unibi"), transfer(RICH)),
        ["wasm", "execute", contract, '{"increment": {}}'],
        *(transfer("2unibi"), transfer("3unibi")),
    ]
    first = int(account["sequence"])
    calls = [
        {
            **{"jsonrpc": "2.0", "id": i, "method": "broadcast_tx_sync"},
            "params": {"tx": signed(node, first + i, account["account_number"], *m)},
        }
        for i, m in enumerate(messages)
    ]
    # Right after a block, so that the next one takes them all.
    clients.wait_for_blocks(node, clients.height(node) + 1)
    url = f"http://127.0.0.1:{NODES[node] + RPC}"
    headers = {"Content-Type": "application/json"}
    request = urllib.request.Request(url, json.dumps(calls).encode(), headers)
    with urllib.request.urlopen(request, timeout=10) as response:
        answers = json.load(response)
    assert [a["result"]["code"] for a in answers] == [0] * len(calls), answers
    clients.wait_for_blocks(node, clients.height(node) + 3)


def use(node: str, listener: Listener, validator: str, owner: str) -> None:
    clients.wait_for_blocks(node, clients.height(node) + 3)
    clients.use(node, validator, owner)
    send(node, RICH)
    fill_a_block(node)
    listener.tell("drop")
    send(node, "7unibi")
    listener.tell("back")
    clients.wait_for_blocks(node, clients.height(node) + 2)
    send(node, "8unibi")


def main() -> None:
    clients.make_homes()
    shutil.copy(Path(__file__).with_name("feeds.ts"), SDK)
    owner, validator = clients.key(), clients.key("--bech", "val")
    nodes = {"go": clients.start("go")}
    listeners = {}
    try:
        clients.wait_for_blocks("go", clients.FIRST)
        go_rpc = f"http://127.0.0.1:{NODES['go'] + RPC}"
        clients.run(SEED, CHAIN / "trace", go_rpc, HOME / "rust")
        nodes["rust"] = clients.start("rust")
        clients.wait_for_blocks("rust", clients.FIRST)
        listeners = {node: Listener(node) for node in NODES}

        def all_steps(node: str) -> None:
            listener = listeners[node]
            use(node, listener, validator, owner)
            before = clients.height(node)
            nodes[node].terminate()
            nodes[node].wait(timeout=30)
            nodes[node] = clients.start(node)
            clients.wait_for_blocks(node, before + 3)
            time.sleep(1)  # the listener tries every 0.3 s
            send(node, "9unibi")
            listener.tell(f"end {clients.FIRST + 1} {listener.last_height()}")
            assert listener.process.wait(timeout=60) == 0

        with ThreadPoolExecutor() as pool:
            list(pool.map(all_steps, NODES))
    finally:
        for process in [*nodes.values(), *(l.process for l in listeners.values())]:
            process.terminate()
        for process in nodes.values():
            process.wait(timeout=30)
    sys.exit(compare() > 0)


def compare(steps: bool = True) -> int:
    received = {node: Received(node) for node in NODES}
    for node in received.values():
        check(node)
        if steps:
            check_steps(node)
    return report(received, {n: comparisons(r) for n, r in received.items()})


def report(received: dict[str, Received], compared: dict[str, Any]) -> int:
    failures = 0
    for name, node in received.items():
        failures += len(node.wrong)
        print(f"{name}: {len(node.events)} events, {len(node.wrong)} wrong")
        for line in node.wrong[:6]:
            print(f"    {line}")
    go, rust = compared.values()
    for name in go:
        places = different(go[name], rust[name])
        failures += bool(places)
        print(f"{'DIFFERENT' if places else 'same'}  {name}")
        for place in places[:6]:
            print(f"    {place}")
    print(f"{failures} differences")
    return failures


if __name__ == "__main__":
    main()
