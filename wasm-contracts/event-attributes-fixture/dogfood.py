#!/usr/bin/env python3
"""Run the event attribute fixture against an isolated Nibiru validator."""

import argparse
import base64
import json
import socket
import subprocess
import tempfile
import time
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path
from typing import Any

JsonObject = dict[str, Any]
CHAIN_ID = "nibiru-event-attributes-fixture-0"
EVENT_TYPE = "wasm-event-attributes-fixture"
REFLECT_WASM = Path(__file__).resolve().parents[2] / "x/wasm/testdata/reflect.wasm"


def configure_localnet(cli: list[str], node_home: Path) -> str:
    config = node_home / "config"
    subprocess.run(
        [*cli, "init", "validator", "--chain-id", CHAIN_ID],
        check=True,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
    )
    subprocess.run(
        [*cli, "keys", "add", "validator", "--keyring-backend", "test"],
        check=True,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
    )
    validator = subprocess.check_output(
        [*cli, "keys", "show", "validator", "-a", "--keyring-backend", "test"],
        text=True,
    ).strip()
    subprocess.run(
        [*cli, "genesis", "add-genesis-account", validator, "10000000000000unibi"],
        check=True,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
    )
    genesis_path = config / "genesis.json"
    genesis = json.loads(genesis_path.read_text())
    genesis["app_state"]["sudo"]["sudoers"]["root"] = validator
    genesis_path.write_text(json.dumps(genesis))
    for args in (
        [
            "gentx",
            "validator",
            "900000000unibi",
            "--chain-id",
            CHAIN_ID,
            "--keyring-backend",
            "test",
        ],
        ["collect-gentxs"],
    ):
        subprocess.run(
            [*cli, "genesis", *args],
            check=True,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
        )
    with socket.socket() as rpc_socket, socket.socket() as peer_socket:
        rpc_socket.bind(("127.0.0.1", 0))
        peer_socket.bind(("127.0.0.1", 0))
        rpc_port = rpc_socket.getsockname()[1]
        peer_port = peer_socket.getsockname()[1]
    bft_config = config / "config.toml"
    bft_config.write_text(
        bft_config.read_text()
        .replace("tcp://127.0.0.1:26657", f"tcp://127.0.0.1:{rpc_port}")
        .replace("tcp://0.0.0.0:26657", f"tcp://127.0.0.1:{rpc_port}")
        .replace("tcp://0.0.0.0:26656", f"tcp://127.0.0.1:{peer_port}")
        .replace("tcp://127.0.0.1:26656", f"tcp://127.0.0.1:{peer_port}")
    )
    app_config = config / "app.toml"
    app_config.write_text(
        app_config.read_text().replace("enable = true", "enable = false")
    )
    return f"http://127.0.0.1:{rpc_port}"


def rpc(node: str, method: str, **params: Any) -> JsonObject:
    body = json.dumps(
        {"jsonrpc": "2.0", "id": 1, "method": method, "params": params}
    ).encode()
    request = urllib.request.Request(
        node, data=body, headers={"Content-Type": "application/json"}
    )
    with urllib.request.urlopen(request, timeout=8) as response:
        payload = json.load(response)
    if "error" in payload:
        raise RuntimeError(f"{method}: {payload['error']}")
    return payload["result"]


def wait_for_receipt(node: str, tx_hash: str) -> JsonObject:
    hash_argument = base64.b64encode(bytes.fromhex(tx_hash)).decode()
    for _ in range(40):
        try:
            return rpc(node, "tx", hash=hash_argument)
        except RuntimeError as error:
            if "not found" not in str(error):
                raise
        time.sleep(0.5)
    raise RuntimeError(f"transaction {tx_hash} did not commit")


def broadcast(
    cli: list[str], node: str, *args: str, expected_failure: str = ""
) -> JsonObject:
    result = json.loads(
        subprocess.check_output(
            [
                *cli,
                "tx",
                "wasm",
                *args,
                "--node",
                node,
                "--chain-id",
                CHAIN_ID,
                "--keyring-backend",
                "test",
                "--from",
                "validator",
                "--broadcast-mode",
                "sync",
                "--gas",
                "4000000",
                "--fees",
                "100000unibi",
                "--yes",
                "--output",
                "json",
            ],
            text=True,
        )
    )
    if result.get("code", 0):
        raise RuntimeError(f"CheckTx failed: {result.get('raw_log', result)}")
    receipt = wait_for_receipt(node, result["txhash"])
    execution = receipt["tx_result"]
    if expected_failure:
        if not execution.get("code") or expected_failure not in execution.get(
            "log", ""
        ):
            raise RuntimeError(
                f"expected failure {expected_failure!r}, got {execution}"
            )
    elif execution.get("code", 0):
        raise RuntimeError(f"DeliverTx failed: {execution.get('log', execution)}")
    return receipt


def event_value(receipt: JsonObject, event_type: str, key: str) -> str:
    return next(
        attr["value"]
        for event in receipt["tx_result"]["events"]
        if event["type"] == event_type
        for attr in event["attributes"]
        if attr["key"] == key
    )


def upload(cli: list[str], node: str, path: Path) -> str:
    code_id = event_value(
        broadcast(cli, node, "store", str(path)), "store_code", "code_id"
    )
    receipt = broadcast(
        cli, node, "instantiate", code_id, "{}", "--label", path.stem, "--no-admin"
    )
    return event_value(receipt, "instantiate", "_contract_address")


def attribute_pairs(
    events: list[JsonObject], event_type: str, contract: str
) -> list[tuple[str, str]]:
    matches = [
        pairs
        for event in events
        if event["type"] == event_type
        for pairs in [[(attr["key"], attr["value"]) for attr in event["attributes"]]]
        if ("_contract_address", contract) in pairs
    ]
    if len(matches) != 1:
        raise RuntimeError(
            f"expected one {event_type} event for {contract}, found {matches}"
        )
    return matches[0]


def check_events(events: list[JsonObject], child: str, *, reply_order: bool) -> None:
    fields = [("label", "second"), ("alpha", "middle")]
    if reply_order:
        fields.sort()
    expected = [("_contract_address", child), *fields]
    for event_type in ("wasm", EVENT_TYPE):
        actual = attribute_pairs(events, event_type, child)
        if actual != expected:
            raise RuntimeError(
                f"{event_type} expected attributes {expected}, got {actual}"
            )


def wait_for_index(node: str, height: str) -> list[JsonObject]:
    event_range = {"min_height": height, "max_height": height, "type": EVENT_TYPE}
    for _ in range(20):
        result = rpc(node, "event_search", filter=event_range)
        if result.get("events"):
            return result["events"]
        time.sleep(0.25)
    raise RuntimeError(f"fixture event at height {height} did not reach the index")


def run_checks(
    cli: list[str], node: str, reflect_wasm: Path, child_wasm: Path
) -> JsonObject:
    parent = upload(cli, node, reflect_wasm)
    child = upload(cli, node, child_wasm)
    evidence = {}
    for reply_id, mode in enumerate(
        ("raw_duplicate", "raw_trimmed", "builder"), start=1
    ):
        msg = json.dumps({mode: {}})
        direct = broadcast(cli, node, "execute", child, msg)
        check_events(direct["tx_result"]["events"], child, reply_order=False)
        submsg = {
            "id": reply_id,
            "reply_on": "success",
            "msg": {
                "wasm": {
                    "execute": {
                        "contract_addr": child,
                        "msg": base64.b64encode(msg.encode()).decode(),
                        "funds": [],
                    }
                }
            },
        }
        nested = broadcast(
            cli,
            node,
            "execute",
            parent,
            json.dumps({"reflect_sub_msg": {"msgs": [submsg]}}),
        )
        check_events(nested["tx_result"]["events"], child, reply_order=True)
        query = json.dumps({"sub_msg_result": {"id": reply_id}})
        response = json.loads(
            subprocess.check_output(
                [
                    *cli,
                    "query",
                    "wasm",
                    "contract-state",
                    "smart",
                    parent,
                    query,
                    "--node",
                    node,
                    "--output",
                    "json",
                ],
                text=True,
            )
        )
        reply = response["data"]
        check_events(reply["result"]["ok"]["events"], child, reply_order=True)
        indexed = wait_for_index(node, nested["height"])
        if len(indexed) != 1 or list(
            indexed[0]["event"][EVENT_TYPE].items()
        ) != attribute_pairs(nested["tx_result"]["events"], EVENT_TYPE, child):
            raise RuntimeError(
                f"{mode}: event index differs from committed receipt: {indexed}"
            )
        evidence[mode] = {
            "direct": direct,
            "nested": nested,
            "reply": reply,
            "indexed": indexed,
        }
        print(f"PASS {mode}: direct event, committed child event, reply, and index")
    invalid = broadcast(
        cli,
        node,
        "execute",
        child,
        '{"raw_invalid":{}}',
        expected_failure="Empty attribute value",
    )
    if any(
        event["type"] == EVENT_TYPE for event in invalid["tx_result"].get("events", [])
    ):
        raise RuntimeError("invalid response emitted a fixture event")
    evidence["raw_invalid"] = invalid
    print("PASS raw_invalid: keeper rejects an empty value even when overwritten")
    return evidence


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--node-bin", type=Path, required=True)
    parser.add_argument(
        "--child", type=Path, required=True, help="optimized child contract Wasm"
    )
    parser.add_argument(
        "--reflect",
        type=Path,
        default=REFLECT_WASM,
        help="parent Reflect contract Wasm",
    )
    parser.add_argument(
        "--out", type=Path, required=True, help="write verified JSON evidence here"
    )
    args = parser.parse_args()
    with tempfile.TemporaryDirectory(prefix="nibiru-event-attributes-") as temp:
        node_home = Path(temp)
        cli = [str(args.node_bin.resolve(strict=True)), "--home", str(node_home)]
        node = configure_localnet(cli, node_home)
        with (node_home / "node.log").open("w+") as log:
            process = subprocess.Popen(
                [*cli, "start", "--pruning", "nothing"],
                stdout=log,
                stderr=subprocess.STDOUT,
            )
            try:
                for _ in range(40):
                    if process.poll() is not None:
                        log.seek(0)
                        raise RuntimeError(
                            f"node exited during startup:\n{log.read()[-3000:]}"
                        )
                    try:
                        status = rpc(node, "status")
                        if (
                            status["node_info"]["network"] == CHAIN_ID
                            and int(status["sync_info"]["latest_block_height"]) > 0
                        ):
                            break
                    except urllib.error.URLError:
                        pass
                    time.sleep(0.5)
                else:
                    raise RuntimeError("isolated node did not produce a block")
                evidence = run_checks(
                    cli,
                    node,
                    args.reflect.resolve(strict=True),
                    args.child.resolve(strict=True),
                )
                args.out.write_text(json.dumps(evidence, indent=2) + "\n")
            except Exception as error:
                log.seek(0)
                raise RuntimeError(
                    f"{error}\n\nNode log tail:\n{log.read()[-4000:]}"
                ) from error
            finally:
                process.terminate()
                try:
                    process.wait(timeout=10)
                except subprocess.TimeoutExpired:
                    process.kill()
                    process.wait()


if __name__ == "__main__":
    main()
