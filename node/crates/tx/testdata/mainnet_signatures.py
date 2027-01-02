#!/usr/bin/env python3
"""Pair mainnet transactions with what the chain recorded about their signers.

Takes the transactions that mainnet.py saved and the vectors the generator made
from them with -text. For Ethereum messages it adds the hash and sender from
the block's events. For a sample of Cosmos transactions per sign mode, key type
and message type it adds each signer's account number. The Rust tests then
check hashes and senders, and verify the real signatures.

    python3 mainnet_signatures.py --cache DIR --txs txs.json \\
        --vectors text.json --out signed.json
"""

import argparse
import json
import re
import time
import urllib.request
from collections import Counter, defaultdict
from pathlib import Path

from mainnet import fetch

CHARSET = "qpzry9x8gf2tvdw0s3jn54khce6mua7l"


def bech32(prefix: str, address: bytes) -> str:
    """Encode an address, as in BIP 173."""
    bits = "".join(f"{b:08b}" for b in address)
    bits += "0" * (-len(bits) % 5)
    data = [int(bits[i : i + 5], 2) for i in range(0, len(bits), 5)]
    expanded = [ord(c) >> 5 for c in prefix] + [0] + [ord(c) & 31 for c in prefix]
    check = 1
    for v in expanded + data + [0] * 6:
        top = check >> 25
        check = (check & 0x1FFFFFF) << 5 ^ v
        for i, g in enumerate((0x3B6A57B2, 0x26508E6D, 0x1EA119FA, 0x3D4233DD, 0x2A1462B3)):
            check ^= g if top >> i & 1 else 0
    data += [(check ^ 1) >> 5 * (5 - i) & 31 for i in range(6)]
    return prefix + "1" + "".join(CHARSET[v] for v in data)


def recorded_ethereum(result: dict) -> tuple[str, str]:
    """The Ethereum hash and sender in one transaction's events."""
    found, sender = "", ""
    for event in result["events"]:
        attrs = {a["key"]: a["value"] for a in event["attributes"]}
        if event["type"] == "pending_ethereum_tx":
            found = attrs["eth_hash"]
        if event["type"] == "message" and attrs.get("module") == "evm":
            sender = attrs["sender"]
    return found.lower(), sender.lower()


def signature_kinds(sigs: str) -> list[str]:
    """Key type and sign mode per signer, from the generator's text form."""
    kinds = []
    for line in sigs.split("\n"):
        key, data, _ = line.split(" ")
        kinds.append(re.split("[:(]", key)[0] + " " + data.split(":")[0])
    return kinds


def main() -> None:
    p = argparse.ArgumentParser(description=__doc__.split("\n")[0])
    p.add_argument("--rpc", default="https://rpc.archive.nibiru.fi")
    p.add_argument("--lcd", default="https://lcd.nibiru.fi")
    p.add_argument("--cache", type=Path, required=True)
    p.add_argument("--txs", type=Path, required=True)
    p.add_argument("--vectors", type=Path, required=True)
    p.add_argument("--out", type=Path, required=True)
    p.add_argument("--per-kind", type=int, default=12)
    p.add_argument("--pause", type=float, default=0.2)
    a = p.parse_args()

    raw = {f"{t['height']}/{t['index']}": t["tx"] for t in json.loads(a.txs.read_text())}
    vectors = json.loads(a.vectors.read_text())

    def result(name: str) -> dict:
        height, index = name.split("/")
        block = fetch(a.rpc, a.cache, "block_results", f"height={height}", a.pause)
        return block["txs_results"][int(index)]

    ethereum, missing = [], 0
    for v in vectors["eth"]:
        found, sender = recorded_ethereum(result(v["name"]))
        if found and sender:
            ethereum.append({"name": v["name"], "msg": v["msg"], "hash": found, "sender": sender})
        else:
            missing += 1

    cosmos, taken, kinds_seen = [], defaultdict(int), Counter()
    for v in vectors["txs"]:
        if "MsgEthereumTx" in v["types"] or not v.get("sigs"):
            continue
        kinds = signature_kinds(v["sigs"])
        group = (*kinds, v["types"].split()[0])
        if taken[group] >= a.per_kind or any(k.startswith("none") for k in kinds):
            continue
        if result(v["name"])["code"] != 0:
            continue  # the ante handler may have refused it
        numbers = []
        for signer in v["signers"].strip("[]").split(","):
            address = bech32("nibi", bytes.fromhex(signer))
            path = f"cosmos/auth/v1beta1/account_info/{address}"
            info = account(a.lcd, a.cache, path, a.pause)
            numbers.append(int(info["account_number"]))
        taken[group] += 1
        kinds_seen.update(kinds)
        cosmos.append({"name": v["name"], "tx": raw[v["name"]], "accounts": numbers})

    out = {"chain_id": "cataclysm-1", "eth_chain": vectors["eth_chain"]}
    lines = [f"{json.dumps(k)}: {json.dumps(x)}" for k, x in out.items()]
    for key, items in (("cosmos", cosmos), ("eth", ethereum)):
        rows = ",\n".join(json.dumps(x) for x in items)
        lines.append(f'"{key}": [\n{rows}\n]')
    a.out.write_text("{\n" + ",\n".join(lines) + "\n}\n")
    print(f"{len(ethereum)} Ethereum messages, {missing} rejected before execution, with no events")
    print(f"{len(cosmos)} Cosmos transactions: {dict(kinds_seen)}")


def account(lcd: str, cache: Path, path: str, pause: float) -> dict:
    """Read one account from the REST API."""
    saved = cache / (path.replace("/", "-") + ".json")
    if not saved.exists():
        time.sleep(pause)
        with urllib.request.urlopen(f"{lcd}/{path}", timeout=60) as r:
            saved.write_bytes(r.read())
    return json.loads(saved.read_text())["info"]


if __name__ == "__main__":
    main()
