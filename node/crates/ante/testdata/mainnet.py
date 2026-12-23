#!/usr/bin/env python3
"""Replay the transactions of live blocks through both ante handlers.

Go runs each transaction on the records of the block before it. It lists the
records it read and does not have, this program fetches them, and Go runs
again until nothing is missing. The output is a vector file for the Rust test:

    go build -o gen ./node/crates/ante/testdata/gen
    python3 mainnet.py --txs txs.json --cache DIR --state DIR --gen ./gen \\
        --first 45870167 --out replay.json
    ANTE_VECTORS=replay.json cargo test -p nibiru-node-ante matches_the_go

The state folder's items.json then holds each transaction with all records its
ante handler reads, so this repeats the Go run without a network:

    ./gen -mainnet items.json > replay.json

The transactions come from crates/tx/testdata/mainnet.py, which also fetches
and caches here, one request at a time. Then each result is compared with what
the chain recorded. Other rules applied to blocks before the last upgrade, and
a transaction does not see what its own block did before it, so a later one
can differ from the chain when it depends on an earlier one.
"""

import argparse
import base64
import http.client
import importlib.util
import json
import shlex
import subprocess
import time
import urllib.parse
from collections import Counter
from pathlib import Path

spec = importlib.util.spec_from_file_location(
    "sampler", Path(__file__).parents[2] / "tx/testdata/mainnet.py"
)
assert spec and spec.loader
sampler = importlib.util.module_from_spec(spec)
spec.loader.exec_module(sampler)


ETH_TX = b"/eth.evm.v1.MsgEthereumTx"


def connect(rpc: str) -> http.client.HTTPConnection:
    """One connection for all records: setting it up is most of a request."""
    url = urllib.parse.urlsplit(rpc)
    https = url.scheme == "https"
    kind = http.client.HTTPSConnection if https else http.client.HTTPConnection
    return kind(url.netloc, timeout=15)


def record(
    node: http.client.HTTPConnection, state: Path, height: int, key: str, pause: float
) -> str | None:
    """Return one record in hex as of the end of the block, or None."""
    store, _, name = key.partition("/")
    path = state / str(height) / f"{store}-{name}"
    if path.exists():
        return json.loads(path.read_text())
    query = urllib.parse.urlencode(
        {"path": f'"/store/{store}/key"', "data": f"0x{name}", "height": height, "prove": "false"}
    )
    for attempt in range(5):
        time.sleep(pause * 2**attempt)
        try:
            node.request("GET", f"/abci_query?{query}")
            answer = json.load(node.getresponse())["result"]["response"]
        except (OSError, http.client.HTTPException, KeyError, ValueError) as e:
            node.close()  # the next request connects again
            print(f"{key} at {height}: {e}", flush=True)
            continue
        if answer["code"] or answer["log"] or int(answer["height"]) != height:
            raise SystemExit(f"{key} at {height}: {answer}")
        value = base64.b64decode(answer["value"] or "").hex() or None
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(json.dumps(value))
        return value
    raise SystemExit(f"giving up on {key} at {height}")


def differences(vector: dict, result: dict) -> list[str]:
    """Compare Go's ante result here with the chain's result of the whole tx."""
    if vector["code"]:
        got = f"{vector['codespace']}/{vector['code']}"
        want = f"{result.get('codespace', '')}/{result['code']}"
        return [] if got == want else [f"code {got}, chain {want}"]
    out = []
    # The chain writes the 64 bits as a signed number.
    if int(result["gas_wanted"]) % 2**64 != vector["gas_wanted"]:
        out.append(f"gas wanted {vector['gas_wanted']}, chain {result['gas_wanted']}")
    if int(result["gas_used"]) < vector["gas_used"]:
        out.append(f"gas used {vector['gas_used']} is over the chain's {result['gas_used']}")
    chain = [
        (e["type"], [[a["key"], a.get("value") or ""] for a in e["attributes"]])
        for e in result["events"] or []
    ]
    for i, e in enumerate(vector["events"]):
        if i >= len(chain) or (e["kind"], e["attributes"]) != chain[i]:
            out.append(f"event {i}: {e}, chain {chain[i] if i < len(chain) else None}")
            break
    return out


def main() -> None:
    p = argparse.ArgumentParser(description=__doc__.split("\n")[0])
    p.add_argument("--rpc", default="https://rpc.archive.nibiru.fi")
    p.add_argument("--txs", type=Path, required=True)
    p.add_argument("--cache", type=Path, required=True, help="the sampler's cache")
    p.add_argument("--state", type=Path, required=True, help="cache of records")
    p.add_argument("--gen", required=True, help="command that runs the Go generator")
    p.add_argument("--first", type=int, default=2, help="skip blocks before this one")
    p.add_argument("--limit", type=int, default=0, help="replay about this many")
    p.add_argument("--out", type=Path, required=True)
    p.add_argument("--pause", type=float, default=0.2, help="seconds between requests")
    a = p.parse_args()
    a.state.mkdir(parents=True, exist_ok=True)

    items = []
    eth_seen: Counter[int] = Counter()  # Ethereum transactions so far, by block
    for t in json.loads(a.txs.read_text()):
        if t["height"] >= a.first:
            params = sampler.fetch(
                a.rpc, a.cache, "consensus_params", f"height={t['height']}", a.pause
            )
            block = sampler.fetch(a.rpc, a.cache, "block", f"height={t['height']}", a.pause)
            proposer = bytes.fromhex(block["block"]["header"]["proposer_address"])
            items.append({
                **t,
                "eth_index": eth_seen[t["height"]],
                "max_gas": int(params["consensus_params"]["block"]["max_gas"]),
                "proposer": base64.b64encode(proposer).decode(),
                "state": {},
            })
            eth_seen[t["height"]] += ETH_TX in base64.b64decode(t["tx"])
    if a.limit:
        items = items[:: max(1, len(items) // a.limit)][: a.limit]

    node = connect(a.rpc)
    asked = a.state / "items.json"
    while True:
        # Records of an earlier run are known already.
        for item in items:
            folder = a.state / str(item["height"] - 1)
            for path in folder.iterdir() if folder.exists() else []:
                item["state"][path.name.replace("-", "/", 1)] = json.loads(path.read_text())
        asked.write_text(json.dumps(items))
        command = [*shlex.split(a.gen), "-mainnet", str(asked)]
        with a.out.open("w") as f:
            subprocess.run(command, stdout=f, stderr=subprocess.DEVNULL, check=True)
        missing = json.loads(a.out.read_text())["missing"]
        print(f"{sum(map(len, missing))} records to fetch", flush=True)
        if not any(missing):
            break
        for item, keys in zip(items, missing):
            for key in keys:
                record(node, a.state, item["height"] - 1, key, a.pause)

    vectors = json.loads(a.out.read_text())["vectors"]
    wrong = 0
    for item, v in zip(items, vectors):
        results = sampler.fetch(a.rpc, a.cache, "block_results", f"height={v['height']}", a.pause)
        found = differences(v, results["txs_results"][item["index"]])
        wrong += bool(found)
        for line in found:
            print(f"{v['name']}: {line}"[:600])
    accepted = sum(v["code"] == 0 for v in vectors)
    print(f"{len(vectors)} transactions, {accepted} accepted by Go, {wrong} differ from the chain")


if __name__ == "__main__":
    main()
