#!/usr/bin/env python3
"""Sends every kind of transaction that search must handle to a localnet.

Usage: load.py --rpc URL --evm URL --out load.json [--rounds 20] [--seed 1]

It checks that each transaction ended as intended, and writes where it is:

    {"chain_id", "first_height", "last_height", "accounts", "contracts",
     "txs": [{"kind", "hash", "height", "code", "evm_hash"}]}

`hash` is the transaction hash of `tx_search`. Only Ethereum transactions have
an `evm_hash`.
"""

import argparse
import base64
import hashlib
import json
import pathlib
import random
import socket
import time

import chain
from chain import coin, message, proto

ERC20 = "evm/embeds/artifacts/contracts/TestERC20.sol/TestERC20.json"
REPO = pathlib.Path(__file__).resolve().parents[2]
FUNDS = 10**10  # unibi for each account
WAIT = 90  # seconds without a new result

# Whether each kind succeeds: the result code of the transaction, then the
# status of the Ethereum receipt.
KINDS = {
    "bank.send": (True, None),
    "bank.multi_send": (True, None),
    "bank.three_messages": (True, None),
    "bank.fails": (False, None),
    "bank.rolls_back": (False, None),
    "wasm.store": (True, None),
    "wasm.instantiate": (True, None),
    "wasm.events": (True, None),
    "wasm.nested": (True, None),
    "wasm.two_messages": (True, None),
    "wasm.fails": (False, None),
    "evm.send": (True, True),
    "evm.create": (True, True),
    "evm.logs": (True, True),
    "evm.reverts_after_logs": (True, False),
    "erc20.create": (True, True),
    "erc20.transfer": (True, True),
    "erc20.approve": (True, True),
    "erc20.transfer_from": (True, True),
    "erc20.reverts": (True, False),
    "erc20.out_of_gas": (True, False),
}


def echo_contract() -> bytes:
    """A Wasm contract that returns the message it gets as its own result.

    The caller therefore chooses events, messages and errors. In text form:

        (func (export "allocate") (param $size i32) (result i32)
          ;; a region {offset, capacity, length} followed by its bytes
        (func (export "instantiate") (export "execute")
          (param $env i32) (param $info i32) (param $msg i32) (result i32)
          (local.get $msg))
    """

    def vector(items):
        return bytes([len(items)]) + b"".join(items)

    def section(number, content):
        return bytes([number]) + chain.varint(len(content)) + content

    def function(code):
        return chain.varint(len(code)) + code

    def export(name, kind, index):
        return bytes([len(name)]) + name.encode() + bytes([kind, index])

    types = ["600000", "60017f017f", "60017f00", "60037f7f7f017f", "60027f7f017f"]
    allocate = bytes.fromhex(
        "01017f"  # one local, $at
        "23002201"  # $at = $next
        "2001410c6a360200"  # offset = $at + 12
        "20012000360204"  # capacity = $size
        "20014100360208"  # length = 0
        "200120006a41136a4178712400"  # $next = ($at + $size + 19) & -8
        "20010b"
    )
    bodies = [b"\0\x0b", allocate, b"\0\x0b", b"\0\x20\x02\x0b", b"\0\x20\x01\x0b"]
    exports = [
        export("memory", 2, 0),
        export("interface_version_8", 0, 0),
        export("allocate", 0, 1),
        export("deallocate", 0, 2),
        export("instantiate", 0, 3),
        export("execute", 0, 3),
        export("query", 0, 4),
    ]
    return (
        b"\0asm\1\0\0\0"
        + section(1, vector([bytes.fromhex(t) for t in types]))
        + section(3, bytes([5, 0, 1, 2, 3, 4]))
        + section(5, bytes([1, 0, 17]))
        + section(6, bytes.fromhex("017f014180080b"))  # $next = 1024
        + section(7, vector(exports))
        + section(10, vector([function(body) for body in bodies]))
    )


def result(events=(), messages=(), attributes=()) -> dict:
    """What a contract returns, for the echo contract to repeat."""

    def pairs(items):
        return [{"key": key, "value": value} for key, value in items]

    return {
        "ok": {
            "messages": [
                {"id": 0, "msg": m, "gas_limit": None, "reply_on": "never"} for m in messages
            ],
            "attributes": pairs(attributes),
            "events": [{"type": kind, "attributes": pairs(a)} for kind, a in events],
            "data": None,
        }
    }


def log_contract() -> bytes:
    """Creation code of a contract that logs with zero to four topics.

    Topic n has the value n. With any call data it reverts after the logs.
    """
    code = "602a600052"  # the data of every log is the number 42
    for topics in range(5):
        for topic in range(topics, 0, -1):
            code += f"60{topic:02x}"
        code += f"60206000{0xA0 + topics:02x}"
    end = len(code) // 2 + 10
    code += f"361560{end:02x}5760006000fd5b00"
    return bytes.fromhex(f"60{len(code) // 2:02x}80600b6000396000f3" + code)


def word(value) -> str:
    if isinstance(value, str):
        value = int(value, 16)
    return f"{value:064x}"


def erc20(selector: str, *arguments) -> bytes:
    return bytes.fromhex(selector + "".join(map(word, arguments)))


def attributes_of(events, kind) -> dict:
    return {
        a["key"]: a["value"] for e in events if e["type"] == kind for a in e["attributes"]
    }


class Load:
    def __init__(self, node: chain.Localnet, seed: int):
        self.node, self.random = node, random.Random(seed)
        self.price = int(node.evm("eth_gasPrice"), 16)
        self.validator = chain.Account("44'/118'/0'/0/0", ethereum=False)
        names = ("bank", "wasm", "token", "spender", "logs", "plain", "receiver")
        paths = {name: f"44'/60'/0'/0/{i}" for i, name in enumerate(names)}
        self.accounts = {name: chain.Account(path) for name, path in paths.items()}
        self.sent: list[dict] = []
        self.contracts: dict[str, str] = {}

    def cosmos(self, kind, account, *messages, gas=400_000) -> str:
        found = self.node.send(account, list(messages), gas)
        self.sent.append({"kind": kind, "hash": found})
        return found

    def ethereum(self, kind, account, to="", data=b"", gas=200_000, value=0) -> str:
        dynamic = self.random.random() < 0.5
        found = self.node.send_evm(
            account, to, data, gas=gas, price=self.price, value=value, dynamic=dynamic
        )
        self.sent.append({"kind": kind, "evm_hash": found})
        return found

    def wait(self, found: str) -> dict:
        """The result of a Cosmos transaction."""
        key = base64.b64encode(bytes.fromhex(found)).decode()
        return self.poll(lambda: self.node.rpc("tx", hash=key), f"transaction {found}")

    def receipt(self, found: str) -> dict:
        def read():
            return self.node.evm("eth_getTransactionReceipt", found)

        return self.poll(read, f"receipt {found}")

    @staticmethod
    def poll(read, what):
        end = time.monotonic() + WAIT
        while True:
            try:
                if found := read():
                    return found
                error = "not found"
            except RuntimeError as e:
                error = e
            if time.monotonic() > end:
                raise TimeoutError(f"{what} did not appear: {error}")
            time.sleep(0.3)

    # Messages

    def send_message(self, sender, to: str, amount: int) -> bytes:
        return message(
            "/cosmos.bank.v1beta1.MsgSend", (1, sender.address), (2, to), (3, coin(amount))
        )

    def multi_send(self, sender, outputs: list[tuple[str, int]]) -> bytes:
        total = sum(amount for _, amount in outputs)
        rows = [(2, proto((1, to), (2, coin(amount)))) for to, amount in outputs]
        first = (1, proto((1, sender.address), (2, coin(total))))
        return message("/cosmos.bank.v1beta1.MsgMultiSend", first, *rows)

    def execute(self, body: dict) -> bytes:
        return message(
            "/cosmwasm.wasm.v1.MsgExecuteContract",
            (1, self.accounts["wasm"].address),
            (2, self.contracts["echo"]),
            (3, json.dumps(body)),
        )

    # Steps

    def prepare(self) -> None:
        """Funds the accounts and creates the contracts."""
        self.node.load_sequence(self.validator)
        outputs = [(a.address, FUNDS) for a in self.accounts.values()]
        funded = self.cosmos(
            "bank.multi_send", self.validator, self.multi_send(self.validator, outputs)
        )
        self.require(self.wait(funded))
        for account in self.accounts.values():
            self.node.load_sequence(account)

        wasm = self.accounts["wasm"]
        # Only the sudo root and its deployers may store code.
        store = message(
            "/cosmwasm.wasm.v1.MsgStoreCode", (1, self.validator.address), (2, echo_contract())
        )
        stored = self.cosmos("wasm.store", self.validator, store, gas=3_000_000)
        events = self.require(self.wait(stored))
        code_id = int(attributes_of(events, "store_code")["code_id"])
        create = message(
            "/cosmwasm.wasm.v1.MsgInstantiateContract",
            (1, wasm.address),
            (3, code_id),
            (4, "echo"),
            (5, json.dumps(result())),
        )
        created = self.cosmos("wasm.instantiate", wasm, create)
        events = self.require(self.wait(created))
        self.contracts["echo"] = attributes_of(events, "instantiate")["_contract_address"]

        token, logs = self.accounts["token"], self.accounts["logs"]
        self.contracts["erc20"] = chain.contract_address(token.hex, token.sequence)
        code = json.loads((REPO / ERC20).read_text())["bytecode"]
        self.ethereum("erc20.create", token, data=bytes.fromhex(code[2:]), gas=3_000_000)
        self.contracts["logs"] = chain.contract_address(logs.hex, logs.sequence)
        self.ethereum("evm.create", logs, data=log_contract())
        self.receipt(self.sent[-1]["evm_hash"])
        self.receipt(self.sent[-2]["evm_hash"])

    @staticmethod
    def require(found: dict) -> list:
        if found["tx_result"]["code"]:
            raise RuntimeError(f"{found['hash']} failed: {found['tx_result']['log']}")
        return found["tx_result"]["events"]

    def trade(self, number: int):
        """An event whose type has slashes, with values of every sort."""
        leverage = self.random.randint(1, 50)
        price = f"{self.random.randint(1, 9000)}.{self.random.randint(0, 99):02d}"
        day = f"2026-{self.random.randint(1, 12):02d}-{self.random.randint(1, 28):02d}"
        return (
            "sai/perp/trade",
            [
                ("trade_id", str(number)),
                ("leverage", str(leverage)),
                ("price", price),
                ("opened", f"{day}T08:30:00Z"),
                ("day", day),
                ("market", '"BTC"'),
                ("note", self.random.choice(["a<b & c>d", "it's é 漢 \u2028", "x", "a/b"])),
                # A key may repeat with another value.
                ("tag", "first"),
                ("tag", self.random.choice(["second", "first"])),
            ],
        )

    def round(self, number: int) -> None:
        bank, wasm, token, spender, logs, plain, receiver = self.accounts.values()
        amount = self.random.randint(1, 5000)
        to = receiver.address
        too_much = 10**15

        self.cosmos("bank.send", bank, self.send_message(bank, to, amount))
        rows = [(to, amount), (wasm.address, 7), (self.validator.address, 1)]
        self.cosmos("bank.multi_send", bank, self.multi_send(bank, rows))
        three = [self.send_message(bank, to, amount + i) for i in range(3)]
        self.cosmos("bank.three_messages", bank, *three)
        self.cosmos("bank.fails", bank, self.send_message(bank, to, too_much))
        both = [self.send_message(bank, to, 1), self.send_message(bank, to, too_much)]
        self.cosmos("bank.rolls_back", bank, *both)

        trades = [self.trade(number), self.trade(number), ("sai/oracle", [("id", "1")])]
        self.cosmos("wasm.events", wasm, self.execute(result(trades, (), [("action", "open")])))
        inner = result([self.trade(number)])
        encoded = base64.b64encode(json.dumps(inner).encode()).decode()
        again = {"contract_addr": self.contracts["echo"], "msg": encoded, "funds": []}
        nested = result([("outer", [("n", str(number))])], [{"wasm": {"execute": again}}])
        self.cosmos("wasm.nested", wasm, self.execute(nested))
        pair = [self.execute(result([self.trade(number + i)])) for i in range(2)]
        self.cosmos("wasm.two_messages", wasm, *pair)
        self.cosmos("wasm.fails", wasm, self.execute({"error": f"refused {number}"}))

        self.ethereum("evm.send", plain, receiver.hex, value=amount * 10**12)
        contract = self.contracts["erc20"]
        units = amount * 10**15
        transfer = erc20("a9059cbb", receiver.hex, units)
        self.ethereum("erc20.transfer", token, contract, transfer)
        approve = erc20("095ea7b3", spender.hex, units)
        self.ethereum("erc20.approve", token, contract, approve)
        # The account of the spender may be ordered before the approval.
        self.receipt(self.sent[-1]["evm_hash"])
        spend = erc20("23b872dd", token.hex, receiver.hex, units)
        self.ethereum("erc20.transfer_from", spender, contract, spend)
        beyond = erc20("a9059cbb", receiver.hex, 10**30)
        self.ethereum("erc20.reverts", token, contract, beyond)
        self.ethereum("erc20.out_of_gas", token, contract, transfer, gas=30_000)
        self.ethereum("evm.logs", logs, self.contracts["logs"])
        self.ethereum("evm.reverts_after_logs", logs, self.contracts["logs"], b"\1")
        # A new address with logs in every round.
        created = chain.contract_address(plain.hex, plain.sequence)
        self.ethereum("evm.create", plain, data=log_contract())
        self.ethereum("evm.logs", plain, created)

    def finish(self, first: int) -> dict:
        """Finds every transaction in the blocks and checks how it ended."""
        hashes, receipts = {}, {}
        for tx in self.sent:
            if "evm_hash" in tx:
                receipts[tx["evm_hash"]] = self.receipt(tx["evm_hash"])
            else:
                self.wait(tx["hash"])
        last = self.node.height()
        # Go indexes a block shortly after the node reports it.
        for height in range(first, last + 1):
            block = self.node.rpc("block", height=str(height))["block"]
            results = self.node.rpc("block_results", height=str(height))["txs_results"]
            for raw, outcome in zip(block["data"]["txs"] or [], results or [], strict=True):
                found = hashlib.sha256(base64.b64decode(raw)).hexdigest().upper()
                place = {"hash": found, "height": height, "code": outcome["code"]}
                hashes[found] = place
                for event in outcome["events"]:
                    for attribute in event["attributes"]:
                        if attribute["key"] == "eth_hash":
                            hashes[attribute["value"].strip('"').lower()] = place
        wrong = []
        for tx in self.sent:
            evm_hash = tx.get("evm_hash")
            place = hashes.get((evm_hash or tx["hash"]).lower() if evm_hash else tx["hash"])
            if place is None:
                wrong.append(f"{tx} is in no block from {first} to {last}")
                continue
            tx.update(place)
            succeeds, receipt_ok = KINDS[tx["kind"]]
            if (tx["code"] == 0) != succeeds:
                wrong.append(f"{tx} ended with code {tx['code']}")
            if evm_hash and (receipts[evm_hash]["status"] == "0x1") != receipt_ok:
                wrong.append(f"{tx} has receipt status {receipts[evm_hash]['status']}")
        missing = KINDS.keys() - {tx["kind"] for tx in self.sent}
        if missing:
            wrong.append(f"kinds not sent: {sorted(missing)}")
        if wrong:
            raise RuntimeError("\n".join(["the load did not go as planned:", *wrong[:20]]))
        accounts = {"validator": {"address": self.validator.address}}
        for name, account in self.accounts.items():
            accounts[name] = {"address": account.address, "hex": account.hex}
        return {
            "chain_id": self.node.chain_id,
            "first_height": first,
            "last_height": max(tx["height"] for tx in self.sent),
            "accounts": accounts,
            "contracts": self.contracts,
            "txs": self.sent,
        }


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--rpc", default="http://127.0.0.1:28657")
    parser.add_argument("--evm", default="http://127.0.0.1:28545")
    parser.add_argument("--out", type=pathlib.Path, required=True)
    parser.add_argument("--rounds", type=int, default=20)
    parser.add_argument("--seed", type=int, default=1)
    options = parser.parse_args()

    node = chain.Localnet(options.rpc, options.evm)
    # Two loads would use the same sequence numbers. The kernel frees this name
    # when the process ends.
    lock = socket.socket(socket.AF_UNIX)
    try:
        lock.bind(f"\0load of {node.chain_id} at {options.rpc}")
    except OSError:
        raise SystemExit("another load is running on this localnet") from None
    load = Load(node, options.seed)
    first = node.height() + 1
    start = time.monotonic()
    load.prepare()
    for number in range(options.rounds):
        load.round(number)
    report = load.finish(first)
    options.out.write_text(json.dumps(report, indent=1) + "\n")
    print(
        f"{len(report['txs'])} transactions of {len(KINDS)} kinds at heights "
        f"{report['first_height']} to {report['last_height']} in "
        f"{time.monotonic() - start:.0f} s"
    )


if __name__ == "__main__":
    main()
