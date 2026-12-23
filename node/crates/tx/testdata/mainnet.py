#!/usr/bin/env python3
"""Sample raw transactions from a public Nibiru RPC node.

Reads headers in windows spread evenly over the chain's history, then the
blocks that hold transactions. It sends one request at a time with a pause and
caches every answer, so a second run continues where the first stopped.

    python3 mainnet.py --cache DIR --out txs.json [--heights 123,456]

Pass the output to the generator, which records what Go does with each one:

    go run ./node/crates/tx/testdata/gen -in txs.json -out vectors.json
"""

import argparse
import json
import sys
import time
import urllib.error
import urllib.request
from pathlib import Path


def fetch(rpc: str, cache: Path, method: str, query: str, pause: float) -> dict:
    """Return one RPC result, from the cache when it is there."""
    path = cache / f"{method}-{query.replace('&', '-').replace('=', '')}.json"
    if path.exists():
        return json.loads(path.read_text())
    for attempt in range(5):
        time.sleep(pause * 2**attempt)
        try:
            with urllib.request.urlopen(f"{rpc}/{method}?{query}", timeout=60) as r:
                result = json.load(r)["result"]
        except (urllib.error.URLError, TimeoutError, KeyError, ValueError) as e:
            print(f"{method} {query}: {e}", file=sys.stderr)
            continue
        tmp = path.with_suffix(".tmp")
        tmp.write_text(json.dumps(result))
        tmp.rename(path)
        return result
    raise SystemExit(f"giving up on {method} {query}")


def sample_heights(first: int, last: int, windows: int) -> list[int]:
    """Start heights of windows spread evenly over [first, last]."""
    step = max(1, (last - first - 19) // max(1, windows - 1))
    return [first + i * step for i in range(windows) if first + i * step <= last]


def main() -> None:
    p = argparse.ArgumentParser(description=__doc__.split("\n")[0])
    p.add_argument("--rpc", default="https://rpc.archive.nibiru.fi")
    p.add_argument("--cache", type=Path, required=True)
    p.add_argument("--out", type=Path, required=True)
    p.add_argument("--first", type=int, default=2)
    p.add_argument("--last", type=int, required=True)
    p.add_argument("--windows", type=int, default=400)
    p.add_argument("--blocks", type=int, default=4, help="blocks per window")
    p.add_argument("--heights", default="", help="more heights, comma separated")
    p.add_argument("--pause", type=float, default=0.2, help="seconds between requests")
    a = p.parse_args()
    a.cache.mkdir(parents=True, exist_ok=True)

    heights = {int(h) for h in a.heights.split(",") if h}
    for start in sample_heights(a.first, a.last, a.windows):
        query = f"minHeight={start}&maxHeight={start + 19}"
        metas = fetch(a.rpc, a.cache, "blockchain", query, a.pause)["block_metas"]
        full = [int(m["header"]["height"]) for m in metas if int(m["num_txs"]) > 0]
        heights.update(sorted(full)[: a.blocks])

    out = []
    for height in sorted(heights):
        block = fetch(a.rpc, a.cache, "block", f"height={height}", a.pause)["block"]
        for i, tx in enumerate(block["data"]["txs"] or []):
            out.append({"height": height, "index": i, "tx": tx})
    lines = ",\n".join(json.dumps(tx) for tx in out)
    a.out.write_text(f"[\n{lines}\n]\n")
    print(f"{len(out)} transactions from {len(heights)} blocks")


if __name__ == "__main__":
    main()
