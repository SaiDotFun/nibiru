"""Save real blocks, one JSON object per line, as input for the examples here.

    python3 sample_blocks.py https://rpc.archive.nibiru.fi 52500000 52500512 > recent.jsonl

Take consecutive heights: many events happen only every few blocks.
"""
import concurrent.futures
import json
import sys
import urllib.request

url, first, last = sys.argv[1], *map(int, sys.argv[2:])


def get(path):
    with urllib.request.urlopen(url + path, timeout=30) as response:
        return json.load(response)["result"]


def fetch(height):
    txs = get(f"/block?height={height}")["block"]["data"]["txs"]
    return {"height": height, "txs": txs, "results": get(f"/block_results?height={height}")}


# Two at a time, so a public node does not notice.
with concurrent.futures.ThreadPoolExecutor(2) as pool:
    for block in pool.map(fetch, range(first, last)):
        print(json.dumps(block), flush=True)
