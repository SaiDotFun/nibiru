#!/usr/bin/env python3
"""Sends transactions through nibiru-eth-rpc to a new one-node network.

  localnet.py NIBID NIBIRU_ETH_RPC HOME

Needs `cast`. Replaces HOME, which holds the throwaway network. Both the Go node
and the Rust service get each request, and all their answers must be equal. The
network stops at the end.
"""

import json
import re
import shutil
import subprocess
import sys
import time
from pathlib import Path

sys.path.insert(0, str(Path(__file__).parent))
from compare import call, post  # noqa: E402

NIBID, SERVICE, HOME = sys.argv[1], sys.argv[2], Path(sys.argv[3]).resolve()
CHAIN = "nibiru-localnet-0"
BFT, GO, RUST = (f"http://127.0.0.1:{p}" for p in (48657, 48545, 48600))
KEY = "0x" + "07" * 32  # throwaway
POOR = "0x" + "08" * 32
# A contract that returns nothing, and reverts if the call has data. The first
# twelve bytes deploy the other eleven.
CODE = "0x600b600c600039600b6000f3" + "36600557005b60006000fd"


def run(*args: str) -> str:
    done = subprocess.run(args, capture_output=True, text=True)
    if done.returncode:
        raise SystemExit(f"{' '.join(args)[:200]}\n{done.stderr[:2000]}")
    return done.stdout or done.stderr


def cli(*args: str) -> str:
    return run(NIBID, *args, "--home", str(HOME))


def raw(key: str, nonce: int, *args: str) -> str:
    return run(
        *("cast", "mktx", "--private-key", key, "--chain", "6930"),
        *("--nonce", str(nonce), "--rpc-url", GO, *args),
    ).strip()


def wait(what: str, check, seconds: int = 40):
    for _ in range(seconds * 5):
        try:
            if found := check():
                return found
        except (OSError, KeyError):
            pass
        time.sleep(0.2)
    raise SystemExit(f"timed out waiting for {what}")


def same(method: str, params: list) -> dict:
    go, rust = call(GO, method, params), call(RUST, method, params)
    print("same" if go == rust else "DIFFERENT", method, str(params)[:70])
    if go != rust:
        print("  go  ", json.dumps(go)[:600])
        print("  rust", json.dumps(rust)[:600])
        failures.append(method)
    return rust


def refused(tx: str) -> None:
    """Go adds source lines to its texts, so look for our reason in Go's."""
    params = [tx]
    go = call(GO, "eth_sendRawTransaction", params)["error"]
    rust = call(RUST, "eth_sendRawTransaction", params)["error"]
    reason = rust["message"].split(": ", 2)[2]
    fine = go["code"] == rust["code"] and reason in go["message"]
    print("same" if fine else "DIFFERENT", "refusal:", reason)
    if not fine:
        print("  go  ", go)
        failures.append(reason)


failures: list[str] = []
shutil.rmtree(HOME, ignore_errors=True)
HOME.mkdir(parents=True)
keyring = ("--keyring-backend", "test")
cli("init", "a4", "--chain-id", CHAIN)
cli("keys", "add", "validator", *keyring)
sender = run("cast", "wallet", "address", KEY).strip()
found = re.search(r"nibi1\w+", cli("debug", "addr", sender[2:]))
assert found
coins = "10000000000000unibi"
cli("genesis", "add-genesis-account", "validator", coins, *keyring)
cli("genesis", "add-genesis-account", found[0], coins)
genesis = HOME / "config/genesis.json"
state = json.loads(genesis.read_text())
state["app_state"]["sudo"]["sudoers"]["root"] = found[0]
genesis.write_text(json.dumps(state))
stake = "900000000unibi"
cli("genesis", "gentx", "validator", stake, "--chain-id", CHAIN, *keyring)
cli("genesis", "collect-gentxs")
config = HOME / "config/config.toml"
config.write_text(
    re.sub(r'timeout_commit = "\w+"', 'timeout_commit = "1s"', config.read_text())
)
log = open(HOME / "log", "w")
node = subprocess.Popen(
    [
        *(NIBID, "start", "--home", str(HOME), "--log_level", "error"),
        *("--rpc.laddr", "tcp://127.0.0.1:48657"),
        *("--p2p.laddr", "tcp://127.0.0.1:48656"),
        *("--grpc.address", "127.0.0.1:48090", "--api.enable=false"),
        *("--grpc-web.enable=false", "--json-rpc.enable"),
        *("--json-rpc.address", "127.0.0.1:48545"),
        *("--json-rpc.ws-address", "127.0.0.1:48546"),
        *("--json-rpc.api", "eth,net,web3,debug,txpool"),
    ],
    stdout=log,
    stderr=subprocess.STDOUT,
)
service = None
try:
    wait("the Go node", lambda: int(call(GO, "eth_blockNumber", [])["result"], 16) > 1)
    service = subprocess.Popen(
        [SERVICE, BFT, "127.0.0.1:48600", "eth,net,web3,debug,txpool"]
    )
    wait("the service", lambda: call(RUST, "eth_chainId", []))
    print("chain", same("eth_chainId", [])["result"], "sender", sender)

    price = ("--gas-price", "2000000000000", "--gas-limit", "300000")
    to = "0x" + "09" * 20
    sends = {
        "legacy": raw(KEY, 0, "--legacy", *price, "--value", "5", to),
        "dynamic": raw(
            KEY, 1, *price, "--priority-gas-price", "1", "--value", "6", to
        ),
        "access list": raw(
            KEY, 2, "--legacy", *price, "--access-list", "[]", to
        ),
        "create": raw(KEY, 3, *price, "--priority-gas-price", "0", "--create", CODE),
    }
    hashes = {}
    for name, tx in sends.items():
        # Together they wait in the mempool, so the nonces must be in order.
        sent = call(RUST, "eth_sendRawTransaction", [tx])
        print("sent", name, sent)
        hashes[name] = sent["result"]
        assert sent["result"] == run("cast", "keccak", tx).strip()
    pending = call(RUST, "eth_getTransactionCount", [sender, "pending"])
    print("pending nonce", pending)
    waiting = call(RUST, "eth_getTransactionByHash", [hashes["create"]])
    print("waiting transaction", str(waiting)[:120])

    for name, tx_hash in hashes.items():
        receipt = wait(
            name,
            lambda: call(GO, "eth_getTransactionReceipt", [tx_hash])["result"],
        )
        print(name, "status", receipt["status"])
        same("eth_getTransactionReceipt", [tx_hash])
        same("eth_getTransactionByHash", [tx_hash])
        same("eth_getBlockByNumber", [receipt["blockNumber"], True])
        same("debug_traceTransaction", [tx_hash])
        same("debug_getBlockRlp", [int(receipt["blockNumber"], 16)])
        contract = receipt["contractAddress"]

    same("eth_getCode", [contract, "latest"])
    same("eth_call", [{"to": contract}, "latest"])
    same("eth_call", [{"to": contract, "data": "0x01"}, "latest"])
    tx = raw(KEY, 4, *price, "--priority-gas-price", "0", contract, "0x01")
    failed = call(RUST, "eth_sendRawTransaction", [tx])["result"]
    wait(
        "the failed call",
        lambda: call(GO, "eth_getTransactionReceipt", [failed])["result"],
    )
    receipt = same("eth_getTransactionReceipt", [failed])
    print("failed call: status", receipt["result"]["status"])
    same("eth_getTransactionLogs", [failed])
    same("eth_getTransactionCount", [sender, "latest"])
    same("eth_getBalance", [sender, "latest"])

    # Refusals, whose texts come from the application.
    refused(sends["legacy"])
    refused(raw(POOR, 0, *price, "--value", "1", to))
    refused(raw(KEY, 5, "--gas-price", "1", "--gas-limit", "20000", to))
    batch = [
        {"jsonrpc": "2.0", "id": i, "method": "eth_chainId", "params": []}
        for i in range(1001)
    ]
    print("long batch go  ", str(post(GO, batch))[:200])
    print("long batch rust", str(post(RUST, batch))[:200])
finally:
    for process in (service, node):
        if process:
            process.terminate()
            process.wait()
print("different:", failures or "nothing")
sys.exit(bool(failures))
