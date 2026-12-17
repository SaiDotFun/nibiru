#!/usr/bin/env python3
"""Download every Wasm code stored on a chain, read-only, for example `cldiff`.

    cl_fetch_codes.py https://lcd.nibiru.fi OUT_DIR

Writes `code-<id>.wasm` for each distinct code hash and `codes.json`, which
maps every code ID to its hash.
"""

import base64
import gzip
import hashlib
import json
from pathlib import Path
import sys
from urllib.parse import quote
from urllib.request import urlopen


def get(url):
    with urlopen(url, timeout=60) as response:
        return json.load(response)


def code_infos(lcd, fetch=get):
    key = ""
    while True:
        page = fetch(f"{lcd}/cosmwasm/wasm/v1/code?pagination.limit=100&pagination.key={quote(key)}")
        yield from page["code_infos"]
        key = page["pagination"].get("next_key")
        if not key:
            return


def main(lcd, out):
    out = Path(out)
    out.mkdir(parents=True, exist_ok=True)
    codes, seen = {}, set()
    for info in code_infos(lcd):
        code_id, digest = info["code_id"], info["data_hash"].lower()
        codes[code_id] = digest
        if digest in seen:
            continue
        seen.add(digest)
        wasm = base64.b64decode(get(f"{lcd}/cosmwasm/wasm/v1/code/{code_id}")["data"])
        if wasm[:2] == b"\x1f\x8b":
            wasm = gzip.decompress(wasm)
        if hashlib.sha256(wasm).hexdigest() != digest:
            raise ValueError(f"code {code_id}: downloaded bytes do not match the chain's hash")
        (out / f"code-{int(code_id):04d}.wasm").write_bytes(wasm)
    (out / "codes.json").write_text(json.dumps(codes, indent=1) + "\n")
    print(f"{len(codes)} code IDs, {len(seen)} distinct Wasm files in {out}")


if __name__ == "__main__":
    main(*sys.argv[1:])
