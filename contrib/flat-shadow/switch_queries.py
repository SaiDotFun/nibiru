"""Ask a node for the heights around its switch from IAVL to the flat store.

U is the first block on the flat store. The node stops by itself after U-1, so ask
a copy of its stopped home, started on IAVL without the switch flags. Stop the copy
before the node starts again: both have the same validator key.

    ASK="switch_queries.py --known answers.json --bank ADDR --wasm COUNTER
         --evm ERC20 --slot SLOT --holder 0xADDR --host 127.0.0.10"
    $ASK same U-2 U-1             # the IAVL copy; writes answers.json
    $ASK traces BLOCK...          # the copy; blocks below U with EVM transactions
    $ASK same U-2 U-1 U U+1       # the node on flat, with --flat-old-heights
    $ASK traces BLOCK...
    $ASK pruned HEIGHT...         # heights that neither store has
    $ASK same ...                 # again after new blocks and each kill

Heights are numbers. From Python, use SwitchQueries with the same methods. SLOT is
the holder's balance: `cast index address HOLDER 3` for WNIBI.

Send transactions until the node stops and right after it starts, or neighboring
heights give the same answers and a wrong height goes unnoticed. U and U+1 have no
answer from before the switch: there gRPC and ABCI must agree, and later rounds must
repeat the first one. To get pruned heights, run `nibid prune custom
--pruning-keep-recent N` on the home while the node is stopped at U-1. Start nodes
with `--json-rpc.api eth,net,web3,debug`. Needs curl with HTTP/2.
"""
import argparse
import base64
import json
import os
import subprocess
import tempfile
import urllib.parse
import urllib.request

from localnet import Localnet, check, finish, grpc_port

BALANCE = "/cosmos.bank.v1beta1.Query/Balance"
CONTRACT = "/cosmwasm.wasm.v1.Query/SmartContractState"


class Refused(Exception):
    """The node answered with an error."""


def message(*fields):
    """Encode a protobuf message whose fields 1, 2, ... are strings or bytes."""
    out = b""
    for number, value in enumerate(fields, 1):
        value = value.encode() if isinstance(value, str) else value
        size, n = b"", len(value)
        while n > 127:
            size, n = size + bytes([n & 127 | 128]), n >> 7
        out += bytes([number << 3 | 2]) + size + bytes([n]) + value
    return out


def grpc(address, method, request, height):
    """One gRPC call with the height header. `nibid q --grpc-addr` drops --height."""
    frame = b"\0" + len(request).to_bytes(4, "big") + request
    with tempfile.TemporaryDirectory() as tmp:
        head, body = os.path.join(tmp, "head"), os.path.join(tmp, "body")
        subprocess.run(
            ["curl", "-sS", "--http2-prior-knowledge", "--max-time", "20",
             "-H", "content-type: application/grpc", "-H", "te: trailers",
             "-H", f"x-cosmos-block-height: {height}", "--data-binary", "@-",
             "-D", head, "-o", body, f"http://{address}{method}"],
            input=frame, check=True, capture_output=True)
        with open(head) as f:  # headers, then trailers
            lines = [line.partition(":") for line in f]
        fields = {name.lower(): value.strip() for name, _, value in lines}
        reply = b""
        if os.path.exists(body):
            with open(body, "rb") as f:
                reply = f.read()
    if fields.get("grpc-status") != "0":
        raise Refused(urllib.parse.unquote(fields.get("grpc-message", str(fields))))
    if fields.get("x-cosmos-block-height") != str(height):
        raise ValueError(f"asked for height {height}, got {fields}")
    if len(reply) < 5 or len(reply) != 5 + int.from_bytes(reply[1:5], "big"):
        raise ValueError(f"not one gRPC message: {reply[:80]}")
    return reply[5:].hex()


class SwitchQueries:
    """check is localnet.py's check. bank is an account; wasm the counter contract;
    evm an ERC-20, slot one of its storage slots, and holder an EVM account. known
    holds the first answers."""

    def __init__(self, check, bank, wasm, evm, slot, holder, known=None):
        self.check, self.known = check, {} if known is None else known
        balance_of = {"to": evm, "data": "0x70a08231" + holder[2:].lower().zfill(64)}
        self.requests = {
            "balance": (BALANCE, message(bank, "unibi")),
            "contract": (CONTRACT, message(wasm, b'{"count":{}}')),
        }
        self.calls = {
            "eth_getBalance": (holder,),
            "eth_getStorageAt": (evm, slot),
            "eth_call": (balance_of,),
        }
        # The raw record that the bank query reads, for the store path.
        self.store_key = "0x00" + b"unibi".hex()

    def json_rpc(self, net, method, *params):
        body = {"jsonrpc": "2.0", "id": 1, "method": method, "params": params}
        req = urllib.request.Request(f"http://{net.host}:8545", json.dumps(body).encode(),
                                     {"Content-Type": "application/json"})
        with urllib.request.urlopen(req, timeout=30) as r:
            reply = json.load(r)
        if reply.get("error"):
            raise Refused(str(reply["error"]))
        return reply["result"]

    @staticmethod
    def abci(net, path, data, height):
        path = urllib.parse.quote(f'"{path}"')
        reply = net.rpc(f"abci_query?path={path}&data={data}&height={height}")["response"]
        if reply.get("code"):
            raise Refused(reply["log"])
        return base64.b64decode(reply["value"] or "").hex()

    def paths(self, net, height):
        """Every way to ask at height: name -> function."""
        def ask(function, *args):
            return lambda: function(net, *args)

        found = {"store key": ask(self.abci, "/store/bank/key", self.store_key, height)}
        for name, (method, request) in self.requests.items():
            found[f"gRPC {name}"] = lambda method=method, request=request: grpc(
                f"127.0.0.1:{grpc_port(net.host)}", method, request, height)
            found[f"ABCI {name}"] = ask(self.abci, method, "0x" + request.hex(), height)
        for method, params in self.calls.items():
            found[method] = ask(self.json_rpc, method, *params, hex(height))
        return found

    def compare(self, key, what, now):
        """An answer must be there, and be the one that was given first."""
        first = self.known.setdefault(key, now)
        bad = [f"{name}: {str(now[name])[:80]}, first {str(first[name])[:80]}"
               for name in now if now[name] != first[name]]
        bad += [f"{name} is empty" for name in now if now[name] in ("", "0x", None, [], {})]
        self.check(not bad, f"{what}: {len(now)} answers" + "".join(f"; {b}" for b in bad))

    def same(self, net, heights):
        for height in heights:
            what, now = f"{net.host} at height {height}", {}
            try:
                for name, ask in self.paths(net, height).items():
                    now[name] = ask()
            except Exception as e:
                self.check(False, f"{what}: {name}: {type(e).__name__}: {str(e)[:300]}")
                continue
            self.compare(f"height {height}", what, now)
            for name in self.requests:
                self.check(now[f"gRPC {name}"] == now[f"ABCI {name}"],
                           f"{what}: gRPC and ABCI give the same {name}")

    def traces(self, net, blocks):
        """Trace every EVM transaction in blocks. A trace reads the height before."""
        for block in blocks:
            what = f"{net.host} traces block {block}"
            try:
                hashes = self.json_rpc(net, "eth_getBlockByNumber", hex(block), False)["transactions"]
                now = {tx: self.json_rpc(net, "debug_traceTransaction", tx) for tx in hashes}
            except Exception as e:
                self.check(False, f"{what}: {type(e).__name__}: {str(e)[:300]}")
                continue
            if self.check(now, f"{what}: it has EVM transactions"):
                self.compare(f"trace {block}", what, now)

    def pruned(self, net, heights):
        """Every path gives an error, not a missing or an old value."""
        for height in heights:
            wrong = {}
            for name, ask in self.paths(net, height).items():
                try:
                    wrong[name] = f"answered {str(ask())[:80]!r}"
                except Refused as e:
                    if "prune" not in str(e) and "outside retained history" not in str(e):
                        wrong[name] = str(e)[:200]
                except Exception as e:
                    wrong[name] = f"{type(e).__name__}: {e}"
            self.check(not wrong, f"{net.host} refuses pruned height {height}"
                       + "".join(f"; {name}: {why}" for name, why in wrong.items()))


def main():
    ap = argparse.ArgumentParser(description=__doc__,
                                 formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--known", required=True, help="file with the first answers")
    for name in ("host", "bank", "wasm", "evm", "slot", "holder"):
        ap.add_argument(f"--{name}", required=True)
    ap.add_argument("step", choices=("same", "traces", "pruned"))
    ap.add_argument("heights", type=int, nargs="+")
    a = ap.parse_args()
    known = {}
    if os.path.exists(a.known):
        with open(a.known) as f:
            known = json.load(f)
    ask = SwitchQueries(check, a.bank, a.wasm, a.evm, a.slot, a.holder, known)
    getattr(ask, a.step)(Localnet("", "", a.host), a.heights)
    with open(a.known, "w") as f:
        json.dump(known, f, indent=1)
    finish()


if __name__ == "__main__":
    main()
