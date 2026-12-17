#!/usr/bin/env python3
"""Compare checked VM uploads and Perp keeper operations in fresh processes."""

import argparse
import json
import os
from pathlib import Path
import platform
import subprocess

from compiler_artifact import check_pair, file_identity


def run_probe(binary, library, identity, inputs, log, test, prefix):
    device, inode = identity[:2]
    expected_mapping = f"{device}:{inode} {library}"
    env = {name: os.environ[name] for name in ("HOME", "PATH", "TMPDIR", "GOMAXPROCS") if name in os.environ}
    env.update(inputs | {
        "LD_LIBRARY_PATH": str(library.parent),
        "WASM_COMPILE_COST_LIBRARY": str(library),
        "WASM_COMPILE_COST_LIBRARY_ID": f"{device}:{inode}",
    })
    with log.open("w") as file:
        result = subprocess.run([binary, "-test.run", f"^{test}$", "-test.v"], env=env,
                                stdout=file, stderr=subprocess.STDOUT, timeout=120)
    lines = log.read_text().splitlines()
    mappings = [line.removeprefix("LIBWASMVM_MAPPING ") for line in lines if line.startswith("LIBWASMVM_MAPPING ")]
    if result.returncode or mappings != [expected_mapping] or file_identity(library) != identity:
        raise ValueError(f"{log}: test failed or the mapped library did not match the verified file")
    return [
        json.loads(line.removeprefix(prefix)) | {
            "lib_mapped_path": str(library), "lib_mapped_device": device, "lib_mapped_inode": inode,
        }
        for line in lines if line.startswith(prefix)
    ]


def emit(file, manifest, measured, code_id, initial_load):
    row = measured | {
        "schema": "cl/v1", "lane": "c4", "machine": platform.node(), "arch": platform.machine(),
        "nibiru_commit": manifest["source_commit"], "lib_sha256": manifest["sha256"],
        "compiler": manifest["backend"], "code_id": code_id,
        "initial_load_1m": initial_load,
        "provisional": max(initial_load, measured["load_1m_before"], measured["load_1m_after"]) >= 2,
    }
    file.write(json.dumps(row, allow_nan=False) + "\n")


def survey(binary, corpus, libraries, output, logs, input_ids, keeper=None):
    initial_load = os.getloadavg()[0]
    identities = {compiler: file_identity(library) for compiler, library in libraries.items()}
    manifests = check_pair(libraries)
    if any(file_identity(library) != identities[compiler] for compiler, library in libraries.items()):
        raise ValueError("A library changed during provenance validation")
    inventory = {row["code_id"]: row for row in json.loads((corpus / "inventory.json").read_text())}
    if input_ids and not set(input_ids) <= inventory.keys():
        raise ValueError("Requested code ID missing from the corpus inventory")
    logs.mkdir(parents=True, exist_ok=True)
    with output.open("x", buffering=1) as file:
        for index, code_id in enumerate(input_ids or inventory):
            errors = {}
            for compiler in ordered_compilers(libraries, index):
                inputs = {"WASM_COMPILE_COST_INPUT": str(corpus / f"{code_id}.wasm")}
                log = logs / f"{code_id}-{compiler}.log"
                rows = run_probe(binary, libraries[compiler], identities[compiler], inputs, log,
                                 "TestWasmCompileCost", "COMPILE_COST ")
                if len(rows) != 1:
                    raise ValueError(f"{log}: expected one compile result")
                measured = rows[0]
                check_wasm(measured, inventory[code_id])
                emit(file, manifests[compiler], measured | {"case": "vm_store_code"}, code_id, initial_load)
                errors[compiler] = measured.get("error")
            if errors["singlepass"] != errors["cranelift"]:
                raise ValueError(f"Code {code_id} has different outcomes. Both records are in {output}")
        if keeper:
            measure_keeper(keeper, corpus, inventory, libraries, identities, manifests, logs, file, initial_load)


def ordered_compilers(libraries, index):
    compilers = list(libraries)
    return compilers[::-1] if index % 2 else compilers


def check_wasm(measured, expected):
    if any(measured[key] != expected[key] for key in ("wasm_bytes", "wasm_sha256")):
        raise ValueError(f"Code {expected['code_id']} disagrees with the inventory")


def measure_keeper(keeper, corpus, inventory, libraries, identities, manifests, logs, file, initial_load):
    binary, previous_id, target_id, oracle_id, samples = keeper
    inputs = {
        "WASM_COMPILE_COST_INPUT": str(corpus / f"{target_id}.wasm"),
        "WASM_COMPILE_COST_PREVIOUS": str(corpus / f"{previous_id}.wasm"),
        "WASM_COMPILE_COST_ORACLE": str(corpus / f"{oracle_id}.wasm"),
    }
    expected = {}
    for index in range(samples):
        for compiler in ordered_compilers(libraries, index):
            log = logs / f"keeper-{compiler}-{index + 1}.log"
            rows = run_probe(binary, libraries[compiler], identities[compiler], inputs, log,
                             "TestWasmKeeperCompileCost", "KEEPER_COMPILE_COST ")
            if [row["case"] for row in rows] != ["keeper_store_code", "keeper_cold_migrate"]:
                raise ValueError(f"{log}: expected one keeper store and one cold migration")
            for row in rows:
                check_wasm(row, inventory[target_id])
                emit(file, manifests[compiler], row | {"sample": index + 1}, target_id, initial_load)
                fingerprint = tuple(row[key] for key in ("sdk_gas", "events_sha256", "response_sha256"))
                if fingerprint != expected.setdefault(row["case"], fingerprint):
                    raise ValueError(f"{log}: keeper gas, events or response changed for {row['case']}")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("binary", type=Path)
    parser.add_argument("corpus", type=Path)
    parser.add_argument("output", type=Path)
    parser.add_argument("logs", type=Path)
    parser.add_argument("--singlepass", type=Path, required=True)
    parser.add_argument("--cranelift", type=Path, required=True)
    parser.add_argument("--code-id", type=int, action="append")
    parser.add_argument("--keeper-binary", type=Path)
    parser.add_argument("--keeper-code-ids", type=int, nargs=3, metavar=("PREVIOUS", "TARGET", "ORACLE"))
    parser.add_argument("--keeper-samples", type=int, default=5)
    args = parser.parse_args()
    if bool(args.keeper_binary) != bool(args.keeper_code_ids) or args.keeper_samples < 1:
        parser.error("Keeper runs require a binary, its three code IDs and a positive sample count")
    keeper = None
    if args.keeper_binary:
        keeper = (args.keeper_binary.resolve(strict=True), *args.keeper_code_ids, args.keeper_samples)
    libraries = {"singlepass": args.singlepass.resolve(strict=True), "cranelift": args.cranelift.resolve(strict=True)}
    survey(args.binary.resolve(strict=True), args.corpus.resolve(strict=True), libraries, args.output, args.logs,
           args.code_id, keeper)
