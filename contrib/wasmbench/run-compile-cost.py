#!/usr/bin/env python3
"""Compare checked VM uploads of existing Wasm using fresh processes and caches."""

import argparse
import json
import os
from pathlib import Path
import platform
import subprocess

from compiler_artifact import check_pair


def measure(binary, library, wasm, log):
    env = os.environ | {
        "LD_LIBRARY_PATH": str(library.parent),
        "WASM_COMPILE_COST_INPUT": str(wasm),
        "WASM_COMPILE_COST_LIBRARY": str(library),
    }
    with log.open("w") as file:
        result = subprocess.run([binary, "-test.run", "^TestWasmCompileCost$", "-test.v"],
                                env=env, stdout=file, stderr=subprocess.STDOUT, timeout=120)
    output = log.read_text()
    rows = [json.loads(line.removeprefix("COMPILE_COST ")) for line in output.splitlines()
            if line.startswith("COMPILE_COST ")]
    if result.returncode or len(rows) != 1:
        raise ValueError(f"Expected one compile result from {log}, exit status {result.returncode}")
    return rows[0]


def survey(binary, corpus, libraries, output, logs, input_ids):
    manifests = check_pair(libraries)
    rows = json.loads((corpus / "inventory.json").read_text())
    if input_ids:
        rows = [row for row in rows if row["code_id"] in input_ids]
        if {row["code_id"] for row in rows} != set(input_ids):
            raise ValueError("Requested code ID missing from the corpus inventory")
    logs.mkdir(parents=True, exist_ok=True)
    with output.open("x", buffering=1) as file:
        for index, expected in enumerate(rows):
            code_id = expected["code_id"]
            compilers = list(libraries)
            if index % 2:
                compilers.reverse()
            errors = {}
            for compiler in compilers:
                manifest = manifests[compiler]
                measured = measure(binary, libraries[compiler], corpus / f"{code_id}.wasm",
                                   logs / f"{code_id}-{compiler}.log")
                if any(measured[key] != expected[key] for key in ("wasm_bytes", "wasm_sha256")):
                    raise ValueError(f"Code {code_id} disagrees with the inventory")
                row = {
                    "schema": "cl/v1", "lane": "c4", "machine": platform.node(), "arch": platform.machine(),
                    "nibiru_commit": manifest["source_commit"], "lib_sha256": manifest["sha256"],
                    "compiler": compiler, "case": "vm_store_code", "code_id": code_id,
                    "load_1m": os.getloadavg()[0], **measured,
                }
                file.write(json.dumps(row) + "\n")
                errors[compiler] = row.get("error")
            if errors["singlepass"] != errors["cranelift"]:
                raise ValueError(f"Code {code_id} has different outcomes. Both records are in {output}")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("binary", type=Path)
    parser.add_argument("corpus", type=Path)
    parser.add_argument("output", type=Path)
    parser.add_argument("logs", type=Path)
    parser.add_argument("--singlepass", type=Path, required=True)
    parser.add_argument("--cranelift", type=Path, required=True)
    parser.add_argument("--code-id", type=int, action="append")
    args = parser.parse_args()
    libraries = {"singlepass": args.singlepass.resolve(strict=True), "cranelift": args.cranelift.resolve(strict=True)}
    survey(args.binary.resolve(strict=True), args.corpus.resolve(strict=True), libraries, args.output, args.logs,
           args.code_id)
