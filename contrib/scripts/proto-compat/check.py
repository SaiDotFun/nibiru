#!/usr/bin/env python3
"""Run Buf's protobuf gate and allow only the reviewed ABCI v1 to v2 breaks."""

import json
import re
from pathlib import Path
import subprocess
import sys
from tempfile import TemporaryDirectory

def is_legacy_baseline(root: str, args: list[str]) -> bool:
    if "--against" not in args:
        return False
    against = args[args.index("--against") + 1]
    with TemporaryDirectory(prefix="nibiru-abci-baseline-") as directory:
        result = subprocess.run(
            ["buf", "export", against, "--output", directory],
            check=False,
        )
        if result.returncode:
            return False
        if root == "bft/proto":
            source = Path(directory) / "tendermint/abci/types.proto"
            if not source.is_file():
                return False
            schema = source.read_text()
            return "service ABCIApplication {" in schema and "message ResponseFinalizeBlock {" not in schema
        source = Path(directory) / "cosmos/base/store/v1beta1/listening.proto"
        return source.is_file() and bool(
            re.search(r"tendermint\.abci\.RequestBeginBlock\s+request_begin_block\s*=", source.read_text())
        )


def main() -> int:
    root, *args = sys.argv[1:]
    catalogs = {"bft/proto": "abci-v2.tsv", "lib/cosmos-sdk/proto": "streaming-v1.tsv"}
    if root not in catalogs:
        return subprocess.call(["buf", "breaking", root, *args, "--error-format", "github-actions"])

    result = subprocess.run(
        ["buf", "breaking", root, *args, "--error-format", "json"],
        capture_output=True,
        text=True,
        check=False,
    )
    if result.stderr:
        print(result.stderr, file=sys.stderr, end="")
    if not result.returncode:
        return 0

    allowlist = Path(__file__).with_name(catalogs[root]).read_text().splitlines()
    try:
        failures = []
        exceptions = 0
        for line in result.stdout.splitlines():
            item = json.loads(line)
            path = item["path"].removeprefix(root + "/")
            if "\t".join((path, item["type"], item["message"])) in allowlist:
                exceptions += 1
            else:
                failures.append(item)
    except (KeyError, TypeError, ValueError):
        print(result.stdout, file=sys.stderr, end="")
        return result.returncode
    for problem in failures:
        print(f'{problem["path"]}: {problem["message"]}', file=sys.stderr)
    if failures or not exceptions:
        return result.returncode
    if not is_legacy_baseline(root, args):
        print("ABCI v2 exceptions require an ABCI v1 baseline.", file=sys.stderr)
        return result.returncode
    print(f"Verified {exceptions} known ABCI v1 to v2 schema changes.")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
