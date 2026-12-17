#!/usr/bin/env python3
"""Fetch every Wasm code ID and verify each bytecode checksum against LCD."""

import argparse
import base64
from concurrent.futures import ThreadPoolExecutor
import hashlib
import json
from pathlib import Path
import time
from urllib.error import HTTPError, URLError
from urllib.parse import urlencode
from urllib.request import urlopen

from compiler_artifact import atomic_write, sha256

LCD = "https://lcd.nibiru.fi/cosmwasm/wasm/v1/code"


def read_json(url):
    for attempt in range(5):
        try:
            with urlopen(url, timeout=30) as response:
                return json.load(response)
        except (URLError, TimeoutError) as error:
            if attempt == 4 or isinstance(error, HTTPError) and error.code not in (429, 500, 502, 503, 504):
                raise
            time.sleep(2 ** attempt)


def list_codes(endpoint):
    codes = {}
    keys = set()
    query = {"pagination.limit": 50}
    while True:
        page = read_json(f"{endpoint}?{urlencode(query)}")
        for info in page["code_infos"]:
            code_id = int(info["code_id"])
            checksum = bytes.fromhex(info["data_hash"])
            if code_id <= 0 or code_id in codes or len(checksum) != 32:
                raise ValueError(f"Invalid or repeated code metadata for {code_id}")
            codes[code_id] = checksum.hex()
        key = page["pagination"]["next_key"]
        if not key:
            return codes
        if key in keys:
            raise ValueError("LCD repeated a pagination key")
        keys.add(key)
        query["pagination.key"] = key


def fetch_code(endpoint, directory, code_id, checksum):
    path = directory / f"{code_id}.wasm"
    if not path.is_file() or sha256(path) != checksum:
        response = read_json(f"{endpoint}/{code_id}")
        wasm = base64.b64decode(response["data"], validate=True)
        if int(response["code_info"]["code_id"]) != code_id or hashlib.sha256(wasm).hexdigest() != checksum:
            raise ValueError(f"Code {code_id} disagrees with the paginated checksum")
        atomic_write(path, lambda staging: staging.write_bytes(wasm))
    return {"code_id": code_id, "wasm_bytes": path.stat().st_size, "wasm_sha256": checksum}


def download(endpoint, directory):
    directory.mkdir(parents=True, exist_ok=True)
    codes = list_codes(endpoint)
    if not codes:
        raise ValueError("LCD returned an empty code inventory")
    with ThreadPoolExecutor(max_workers=3) as pool:
        futures = [
            pool.submit(fetch_code, endpoint, directory, code_id, checksum)
            for code_id, checksum in sorted(codes.items())
        ]
        rows = [future.result() for future in futures]
    if list_codes(endpoint) != codes:
        raise ValueError("Code inventory changed during download. Run again to fetch the difference.")
    atomic_write(directory / "inventory.json", lambda staging: staging.write_text(json.dumps(rows, indent=2) + "\n"))
    return rows


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("directory", type=Path)
    parser.add_argument("--endpoint", default=LCD)
    args = parser.parse_args()
    print(f"Verified {len(download(args.endpoint, args.directory))} code IDs")
