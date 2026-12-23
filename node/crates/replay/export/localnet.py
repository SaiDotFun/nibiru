#!/usr/bin/env python3
"""Records a one-validator Go localnet, for export to turn into a trace.

    localnet.py --nibid build/nibid --home /tmp/localnet

The home must not exist. The chain runs bank, staking, Wasm and EVM
transactions that succeed, and others that fail inside a block: out of gas, too
little money, an unpaid fee, a wrong sequence, a contract error and an EVM
revert. The program fails if one of them ends in another way. It needs `cast`
from Foundry. All keys are throwaway keys.
"""

import argparse
import hashlib
import base64
import json
import os
import signal
import subprocess
import sys
import time
import urllib.request
from pathlib import Path

ROOT = Path(__file__).resolve().parents[4]
CHAIN = "nibiru-localnet-0"
RPC, P2P, GRPC, EVM, EVM_WS = 36657, 36656, 39090, 38545, 38546
EVM_KEY = "0x" + "11" * 32


class Chain:
    def __init__(self, nibid: str, home: str):
        self.nibid, self.home = nibid, home
        self.count, self.failed = 0, []

    def run(self, *args: str, stdin: str | None = None) -> str:
        cmd = [self.nibid, *args, "--home", self.home]
        done = subprocess.run(cmd, input=stdin, capture_output=True, text=True)
        if done.returncode:
            raise RuntimeError(f"{' '.join(args)}\n{done.stderr[-3000:]}")
        return done.stdout or done.stderr

    def init(self, block_time: str) -> None:
        self.run("init", "a2", "--chain-id", CHAIN)
        for name in ("validator", "alice", "bob"):
            self.run("keys", "add", name, "--keyring-backend", "test")
        self.addr = {
            name: self.run("keys", "show", name, "-a", "--keyring-backend", "test").strip()
            for name in ("validator", "alice", "bob")
        }
        for name, coins in (("validator", "10000000000000unibi"), ("alice", "10000000000unibi"),
                            ("bob", "10000000000unibi")):
            self.run("genesis", "add-genesis-account", self.addr[name], coins)
        path = Path(self.home, "config", "genesis.json")
        genesis = json.loads(path.read_text())
        genesis["app_state"]["sudo"]["sudoers"]["root"] = self.addr["validator"]
        path.write_text(json.dumps(genesis))
        self.run("genesis", "gentx", "validator", "900000000unibi", "--ip", "127.0.0.1", "--chain-id", CHAIN,
                 "--keyring-backend", "test")
        self.run("genesis", "collect-gentxs")
        path = Path(self.home, "config", "config.toml")
        lines = path.read_text().splitlines()
        lines = [f'timeout_commit = "{block_time}"' if line.startswith("timeout_commit =") else line
                 for line in lines]
        path.write_text("\n".join(lines) + "\n")

    def start(self) -> None:
        self.log = open(Path(self.home, "node.log"), "w")
        self.node = subprocess.Popen(
            [self.nibid, "start", "--home", self.home, "--pruning", "nothing",
             "--rpc.laddr", f"tcp://127.0.0.1:{RPC}", "--p2p.laddr", f"tcp://127.0.0.1:{P2P}",
             "--rpc.pprof_laddr", "", "--grpc.address", f"127.0.0.1:{GRPC}",
             "--json-rpc.enable", "--json-rpc.address", f"127.0.0.1:{EVM}",
             "--json-rpc.ws-address", f"127.0.0.1:{EVM_WS}"],
            stdout=self.log, stderr=subprocess.STDOUT)
        self.wait_height(2)

    def stop(self) -> None:
        self.node.send_signal(signal.SIGINT)
        self.node.wait(60)

    def rpc(self, path: str) -> dict:
        with urllib.request.urlopen(f"http://127.0.0.1:{RPC}/{path}", timeout=10) as r:
            return json.load(r)["result"]

    def height(self) -> int:
        return int(self.rpc("status")["sync_info"]["latest_block_height"])

    def wait_height(self, height: int) -> None:
        for _ in range(300):
            if self.node.poll() is not None:
                raise RuntimeError(f"the node stopped; see {self.log.name}")
            try:
                if self.height() >= height:
                    return
            except OSError:
                pass
            time.sleep(0.2)
        raise RuntimeError(f"height {height} was not reached; see {self.log.name}")

    def sequence(self, name: str) -> tuple[int, int]:
        out = self.run("q", "auth", "account", self.addr[name], "--node", self.node_url(), "-o", "json")
        account = json.loads(out)
        account = account.get("base_account", account.get("account", account))
        account = account.get("base_account", account)
        return int(account["account_number"]), int(account.get("sequence", 0))

    @staticmethod
    def node_url() -> str:
        return f"tcp://127.0.0.1:{RPC}"

    def sign(self, name: str, sequence: int, number: int, *msg: str, gas: int = 400_000) -> bytes:
        """Signs without asking the node, so that several can share a block."""
        common = ["--from", name, "--chain-id", CHAIN, "--keyring-backend", "test"]
        unsigned = Path(self.home, "unsigned.json")
        unsigned.write_text(self.run(
            "tx", *msg, *common, "--generate-only", "--gas", str(gas),
            "--fees", f"{gas // 10}unibi", "--node", self.node_url()))
        signed = Path(self.home, "signed.json")
        signed.write_text(self.run(
            "tx", "sign", str(unsigned), *common, "--offline",
            "--account-number", str(number), "--sequence", str(sequence)))
        return base64.b64decode(self.run("tx", "encode", str(signed)).strip())

    def broadcast(self, tx: bytes) -> str:
        res = self.rpc(f"broadcast_tx_sync?tx=0x{tx.hex()}")
        if res["code"]:
            raise RuntimeError(f"CheckTx refused a transaction: {res}")
        return hashlib.sha256(tx).hexdigest().upper()

    def result(self, tx_hash: str) -> dict:
        for _ in range(100):
            try:
                return self.rpc(f"tx?hash=0x{tx_hash}")["tx_result"]
            except OSError:
                time.sleep(0.2)
        raise RuntimeError(f"transaction {tx_hash} is in no block")

    def expect(self, what: str, tx_hash: str, codespace: str = "", code: int = 0) -> dict:
        res = self.result(tx_hash)
        got = (res.get("codespace", ""), res["code"])
        if got != (codespace, code):
            self.failed.append(f"{what}: got {got}, want {(codespace, code)}: {res['log'][:500]}")
        self.count += 1
        print(f"{what}  code {res['code']}  gas {res['gas_used']}", flush=True)
        return res

    def send(self, what: str, name: str, *msg: str, gas: int = 400_000,
             codespace: str = "", code: int = 0) -> dict:
        number, sequence = self.sequence(name)
        return self.expect(what, self.broadcast(self.sign(name, sequence, number, *msg, gas=gas)),
                           codespace, code)


def cast(*args: str) -> str:
    done = subprocess.run(["cast", *args], capture_output=True, text=True)
    if done.returncode:
        raise RuntimeError(f"cast {args[0]}: {done.stderr[-2000:]}")
    return done.stdout.strip()


def cosmos(c: Chain) -> None:
    alice, bob = c.addr["alice"], c.addr["bob"]
    c.send("bank send", "alice", "bank", "send", alice, bob, "1000unibi")
    c.send("bank send of too much", "alice", "bank", "send", alice, bob, "99999999999999unibi",
           codespace="sdk", code=5)
    c.send("out of gas in a message", "alice", "bank", "send", alice, bob, "7unibi",
           gas=c.tight_gas, codespace="sdk", code=11)
    validator = json.loads(c.run("q", "staking", "validators", "--node", c.node_url(), "-o", "json"))
    operator = validator["validators"][0]["operator_address"]
    c.send("delegate", "bob", "staking", "delegate", operator, "5000000unibi")
    c.send("withdraw rewards", "bob", "distribution", "withdraw-rewards", operator)
    c.send("undelegate", "bob", "staking", "unbond", operator, "1000000unibi")


def stale_sequence(c: Chain) -> None:
    """CheckTx does not run messages, so all four pass it. In the block the
    first empties the account, the second cannot pay its fee and so does not
    raise the sequence, the third refunds, and the fourth is out of order."""
    alice, validator = c.addr["alice"], c.addr["validator"]
    number, sequence = c.sequence("alice")
    v_number, v_sequence = c.sequence("validator")
    balance = json.loads(c.run("q", "bank", "balances", alice, "--node", c.node_url(), "-o", "json"))
    left = int(balance["balances"][0]["amount"]) - 40_000
    txs = [
        c.sign("alice", sequence, number, "bank", "send", alice, validator, f"{left}unibi"),
        c.sign("alice", sequence + 1, number, "bank", "send", alice, validator, "1unibi"),
        c.sign("validator", v_sequence, v_number, "bank", "send", validator, alice, "1000000000unibi"),
        c.sign("alice", sequence + 2, number, "bank", "send", alice, validator, "1unibi"),
    ]
    c.wait_height(c.height() + 1)
    sent = [c.broadcast(tx) for tx in txs]
    c.expect("send everything", sent[0])
    c.expect("unpaid fee", sent[1], "sdk", 5)
    c.expect("refund", sent[2])
    c.expect("wrong sequence", sent[3], "sdk", 32)


def wasm(c: Chain) -> None:
    code = ROOT / "evm/precompile/test/hello_world_counter.wasm"
    stored = c.send("store code", "validator", "wasm", "store", str(code), gas=20_000_000)
    # Genesis stores the protocol contracts first, so the ID is not 1.
    code_id = next(a["value"] for e in stored["events"] for a in e["attributes"] if a["key"] == "code_id")
    c.send("instantiate", "validator", "wasm", "instantiate", code_id, '{"count":0}', "--label", "counter",
           "--no-admin")
    out = c.run("q", "wasm", "list-contract-by-code", code_id, "--node", c.node_url(), "-o", "json")
    contract = json.loads(out)["contracts"][0]
    c.send("execute", "bob", "wasm", "execute", contract, '{"increment":{}}')
    c.send("execute that the contract refuses", "bob", "wasm", "execute", contract,
           '{"reset":{"count":5}}', codespace="wasm", code=5)
    c.send("execute out of gas", "bob", "wasm", "execute", contract, '{"increment":{}}',
           gas=c.tight_wasm_gas, codespace="sdk", code=11)
    c.send("execute again", "bob", "wasm", "execute", contract, '{"increment":{}}')


def evm(c: Chain) -> None:
    account = cast("wallet", "address", EVM_KEY)
    out = c.run("debug", "addr", account.removeprefix("0x"))
    bech32 = next(word for word in out.split() if word.startswith("nibi1"))
    c.send("fund the EVM account", "validator", "bank", "send", c.addr["validator"], bech32,
           "1000000000unibi")
    base = ["--rpc-url", f"http://127.0.0.1:{EVM}", "--private-key", EVM_KEY, "--legacy", "--json"]

    def send(what: str, *args: str, ok: bool) -> dict:
        tx = cast("send", *base, "--async", *args).strip('"')
        for _ in range(100):
            receipt = json.loads(cast("rpc", "--rpc-url", base[1], "eth_getTransactionReceipt", tx))
            if receipt:
                break
            time.sleep(0.2)
        else:
            raise RuntimeError(f"{what}: {tx} is in no block")
        if (receipt["status"] == "0x1") != ok:
            c.failed.append(f"{what}: status {receipt['status']}")
        c.count += 1
        print(f"{what}  status {receipt['status']}  gas {int(receipt['gasUsed'], 16)}", flush=True)
        return receipt

    send("EVM transfer", "0x" + "22" * 20, "--value", "1ether", "--gas-limit", "100000", ok=True)
    artifact = json.loads((ROOT / "evm/embeds/artifacts/contracts/TestERC20.sol/TestERC20.json").read_text())
    token = send("EVM deploy", "--gas-limit", "3000000", "--create", artifact["bytecode"], ok=True)
    address, to = token["contractAddress"], "0x" + "33" * 20
    transfer = ["transfer(address,uint256)", to]
    send("ERC-20 transfer", address, *transfer, "5", "--gas-limit", "200000", ok=True)
    send("EVM revert", address, *transfer, str(2**255), "--gas-limit", "200000", ok=False)
    send("EVM out of gas", address, *transfer, "6", "--gas-limit", "30000", ok=False)


def main() -> None:
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("--nibid", required=True)
    p.add_argument("--home", required=True)
    p.add_argument("--block-time", default="500ms")
    p.add_argument("--tight-gas", type=int, default=56_000, help="enough for ante, not for a send")
    p.add_argument("--tight-wasm-gas", type=int, default=114_000, help="enough for ante, not for the contract")
    args = p.parse_args()
    if os.path.exists(args.home):
        sys.exit(f"{args.home} exists")
    c = Chain(os.path.abspath(args.nibid), os.path.abspath(args.home))
    c.tight_gas, c.tight_wasm_gas = args.tight_gas, args.tight_wasm_gas
    c.init(args.block_time)
    c.start()
    try:
        cosmos(c)
        stale_sequence(c)
        wasm(c)
        evm(c)
        c.wait_height(c.height() + 2)
        print(f"{c.count} transactions, height {c.height()}")
    finally:
        c.stop()
    if c.failed:
        sys.exit("\n".join(c.failed))


if __name__ == "__main__":
    main()
