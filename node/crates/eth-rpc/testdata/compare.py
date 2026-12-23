#!/usr/bin/env python3
"""Compares nibiru-eth-rpc with the Ethereum RPC of a Go node.

Sends the same read-only requests to both and prints every difference. The Rust
service runs in front of the BFT RPC of the same network, through a proxy here
that remembers the traffic. With --write, the requests, Go's replies and that
traffic go to a file, which the test `answers_like_go` replays offline.

  compare.py target/debug/nibiru-eth-rpc [--write recorded.json]
"""

import argparse
import json
import subprocess
import threading
import urllib.error
import urllib.request
from concurrent.futures import ThreadPoolExecutor
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

Json = dict | list | str | int | float | bool | None

ZERO = "0x" + "00" * 20
MISSING = "0x" + "11" * 32
ABOVE_TIP = "0x7fffffffffff"
# Fails with a reason: transferFrom without an allowance, on WNIBI.
REVERTS = {
    "to": "0x0CaCF669f8446BeCA826913a3c6B96aCD4b02a97",
    "data": "0x23b872dd" + "11".rjust(64, "0") + "22".rjust(64, "0") + "f" * 64,
}
TRANSFER = "0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef"


# Differences on purpose, by method and the start of the parameters.
KNOWN = {
    ("eth_call", f'[{{"to": "{ZERO}"}}, "0x32'): "Go ignores state overrides",
    ("eth_getBlockByNumber", '["12x"'): "Go reads a bad number as block 0",
    ("eth_feeHistory", '[1, "earliest"'): "Go names block 0, which is not one",
    ("eth_feeHistory", '[1, "0x0"'): "Go names block 0, which is not one",
    (
        "eth_getTransactionCount",
        f'["{ZERO}", "earliest"',
    ): "Go answers 0 where the state is pruned",
    (
        "eth_getTransactionCount",
        f'["{ZERO}", "0x0"',
    ): "Go answers 0 where the state is pruned",
}
TEXT = "same error code, other text"


def reason(case: dict) -> str | None:
    """Why the answers may differ, or None if they must be equal."""
    params = json.dumps(case["params"])
    for (method, start), why in KNOWN.items():
        if case["method"].startswith(method) and params.startswith(start):
            return why
    go, rust = case["go"].get("error"), case["rust"].get("error")
    if go and rust and go["code"] == rust["code"]:
        # Texts with the newest height differ between two moments.
        if go != rust or "(current: " in go["message"]:
            return TEXT
    return None


def post(url: str, body: Json) -> Json:
    request = urllib.request.Request(
        url,
        json.dumps(body).encode(),
        {"Content-Type": "application/json", "User-Agent": "curl/8"},
    )
    try:
        with urllib.request.urlopen(request, timeout=40) as reply:
            return json.load(reply)
    except urllib.error.HTTPError as e:
        return json.loads(e.read())


def call(url: str, method: str, params: list) -> dict:
    body = {"jsonrpc": "2.0", "id": 1, "method": method, "params": params}
    reply = post(url, body)
    assert isinstance(reply, dict)
    return {k: reply[k] for k in ("result", "error") if k in reply}


class Proxy(ThreadingHTTPServer):
    """Forwards to the BFT RPC and remembers what passed."""

    def __init__(self, target: str) -> None:
        super().__init__(("127.0.0.1", 0), Forward)
        self.target = target
        self.seen: dict[str, Json] = {}


class Forward(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def do_POST(self) -> None:
        assert isinstance(self.server, Proxy)
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        reply = post(self.server.target, body)
        key = json.dumps([body["method"], body["params"]], sort_keys=True)
        self.server.seen[key] = reply
        out = json.dumps(reply).encode()
        self.send_response(200)
        self.send_header("Content-Length", str(len(out)))
        self.end_headers()
        self.wfile.write(out)

    def log_message(self, *_: object) -> None:
        pass


def requests(
    go: str, first: int, last: int, also: list[int]
) -> list[tuple[str, list]]:
    """Calls whose answers never change, for the blocks first..=last."""
    out: list[tuple[str, list]] = []
    for height in [*range(first, last + 1), *also]:
        at = hex(height)
        out.append(("eth_getBlockByNumber", [at, False]))
        block = call(go, "eth_getBlockByNumber", [at, True])["result"]
        by_hash = block["hash"]
        out += [
            ("eth_getBlockByNumber", [at, True]),
            ("eth_getBlockByHash", [by_hash, True]),
            ("eth_getBlockTransactionCountByNumber", [at]),
            ("eth_getBlockTransactionCountByHash", [by_hash]),
            ("eth_getTransactionByBlockNumberAndIndex", [at, "0x0"]),
            ("eth_getTransactionByBlockHashAndIndex", [by_hash, "0x999"]),
            ("eth_getLogs", [{"blockHash": by_hash}]),
            ("debug_getHeaderRlp", [height]),
            ("debug_getBlockRlp", [height]),
        ]
        for tx in block["transactions"][:3]:
            tx_hash, sender, to = tx["hash"], tx["from"], tx["to"]
            args = {"from": sender, "to": to, "data": tx["input"]}
            out += [
                ("eth_getTransactionByHash", [tx_hash]),
                ("eth_getTransactionReceipt", [tx_hash]),
                ("eth_getTransactionLogs", [tx_hash]),
                ("eth_getBalance", [sender, at]),
                ("eth_getTransactionCount", [sender, at]),
                ("eth_getTransactionCount", [sender, {"blockHash": by_hash}]),
                ("eth_getCode", [to or sender, at]),
                ("eth_getStorageAt", [to or sender, "0x0", at]),
                ("eth_call", [args, at]),
                ("eth_estimateGas", [args, at]),
                ("debug_traceTransaction", [tx_hash, {"tracer": "callTracer"}]),
                (
                    "debug_traceTransaction",
                    [
                        tx_hash,
                        {
                            "tracer": "callTracer",
                            "tracerConfig": {"onlyTopCall": True},
                        },
                    ],
                ),
                ("debug_traceCall", [args, at, {"tracer": "callTracer"}]),
            ]
        out.append(
            ("debug_traceBlockByNumber", [at, {"tracer": "callTracer"}])
        )
    span = {"fromBlock": hex(first), "toBlock": hex(last)}
    at = hex(last)
    out += [
        ("eth_getLogs", [span]),
        ("eth_getLogs", [{**span, "topics": [TRANSFER]}]),
        ("eth_getLogs", [{**span, "topics": [[TRANSFER, MISSING], None]}]),
        ("eth_getLogs", [{**span, "address": ZERO}]),
        ("eth_getLogs", [{"fromBlock": hex(first), "toBlock": hex(first + 20000)}]),
        ("eth_getLogs", [{**span, "blockHash": MISSING}]),
        ("eth_feeHistory", [4, at, [10, 50.5]]),
        ("eth_feeHistory", ["0x2", at, []]),
        ("eth_feeHistory", [1, at, [50, 10]]),
        ("eth_feeHistory", [1, at, [101]]),
        ("eth_feeHistory", [101, at, []]),
        ("eth_chainId", []),
        ("net_version", []),
        ("eth_gasPrice", []),
        ("eth_maxPriorityFeePerGas", []),
        ("eth_accounts", []),
        ("eth_protocolVersion", []),
        ("web3_sha3", ["0x68656c6c6f"]),
        ("txpool_content", []),
        ("txpool_inspect", []),
        ("txpool_status", []),
        ("eth_getUncleCountByBlockNumber", [at]),
        ("eth_getUncleByBlockNumberAndIndex", [at, "0x0"]),
        ("eth_getBlockByNumber", ["0x0", False]),
        ("eth_getBlockByNumber", ["earliest", False]),
        ("eth_getTransactionByHash", [MISSING]),
        ("eth_getTransactionReceipt", [MISSING]),
        ("eth_getTransactionLogs", [MISSING]),
        ("debug_traceTransaction", [MISSING]),
        ("debug_traceBlockByNumber", ["0x0"]),
        ("debug_getRawBlock", [at]),
        ("eth_getBalance", [ZERO]),
        ("eth_getBalance", ["0x12", at]),
        ("eth_getBalance", [ZERO, at, at]),
        ("eth_getBlockByNumber", ["12x", False]),
        ("eth_sendRawTransaction", ["0x1234"]),
        ("eth_sendRawTransaction", ["0x"]),
        ("eth_noSuchMethod", []),
        ("eth_getBlockByHash", [MISSING, False]),
        ("eth_getBalance", [ZERO, {"blockHash": MISSING}]),
        ("eth_getLogs", [{"blockHash": MISSING}]),
        ("eth_call", [REVERTS, at]),
        ("eth_call", [{"to": ZERO}, at, {ZERO: {"balance": "0x1"}}]),
        (
            "eth_call",
            [
                {
                    "to": ZERO,
                    "gas": None,
                    "accessList": [{"address": ZERO, "storageKeys": None}],
                },
                at,
            ],
        ),
        ("debug_traceBlockByNumber", [at, {"tracer": None}]),
        ("eth_estimateGas", [REVERTS, at]),
    ]
    for tag in ("earliest", "0x0", ABOVE_TIP, "0x8000000000000000"):
        out += [
            ("eth_getBlockByNumber", [tag, False]),
            ("eth_getBlockTransactionCountByNumber", [tag]),
            ("eth_getBalance", [ZERO, tag]),
            ("eth_getTransactionCount", [ZERO, tag]),
            ("eth_getCode", [ZERO, tag]),
            ("eth_getStorageAt", [ZERO, "0x0", tag]),
            ("eth_call", [{"to": ZERO}, tag]),
            ("eth_estimateGas", [{"to": ZERO}, tag]),
            ("eth_feeHistory", [1, tag, []]),
            ("eth_getLogs", [{"fromBlock": tag, "toBlock": tag}]),
            ("debug_traceBlockByNumber", [tag, {"tracer": "callTracer"}]),
        ]
    return out


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("binary")
    parser.add_argument("--go", default="https://evm-rpc.archive.nibiru.fi")
    parser.add_argument("--bft", default="https://rpc.archive.nibiru.fi")
    parser.add_argument("--first", type=int, default=53_055_078)
    parser.add_argument("--count", type=int, default=3)
    parser.add_argument("--also", type=int, nargs="*", default=[53_055_231])
    parser.add_argument("--write")
    args = parser.parse_args()

    proxy = Proxy(args.bft)
    threading.Thread(target=proxy.serve_forever, daemon=True).start()
    service = subprocess.Popen(
        [
            args.binary,
            f"http://127.0.0.1:{proxy.server_address[1]}",
            "127.0.0.1:0",
            "eth,net,web3,debug",
        ],
        stdout=subprocess.PIPE,
        text=True,
    )
    try:
        assert service.stdout
        line = service.stdout.readline()
        if not line:
            raise SystemExit("the service did not start")
        rust = "http://" + line.split()[-1]

        def both(request: tuple[str, list]) -> dict:
            method, params = request
            return {
                "method": method,
                "params": params,
                "go": call(args.go, method, params),
                "rust": call(rust, method, params),
            }

        todo = requests(
            args.go, args.first, args.first + args.count - 1, args.also
        )
        with ThreadPoolExecutor(8) as pool:
            cases = list(pool.map(both, todo))
    finally:
        service.terminate()
        service.wait()

    for c in cases:
        c["differs"] = reason(c)
    # As text, because Python takes 0, 0.0 and False for equal.
    different = [
        c
        for c in cases
        if json.dumps(c["go"], sort_keys=True)
        != json.dumps(c["rust"], sort_keys=True)
    ]
    unexplained = [c for c in different if not c["differs"]]
    for c in different:
        print(c["method"], json.dumps(c["params"])[:150])
        print("  why:", c["differs"] or "UNEXPLAINED")
        go, rust_reply = c["go"], c["rust"]
        a, b = go.get("result"), rust_reply.get("result")
        if isinstance(a, dict) and isinstance(b, dict):
            for key in sorted(a.keys() | b.keys()):
                if a.get(key, "(none)") != b.get(key, "(none)"):
                    print(f"  {key}:")
                    print("    go  ", json.dumps(a.get(key, "(none)"))[:300])
                    print("    rust", json.dumps(b.get(key, "(none)"))[:300])
        else:
            print("  go  ", json.dumps(go)[:400])
            print("  rust", json.dumps(rust_reply)[:400])
    print(
        f"{len(cases)} requests, {len(different)} different, "
        f"{len(unexplained)} unexplained"
    )
    if args.write:
        # The service also reads new blocks, which no request asked for.
        newest = max([args.first + args.count - 1, *args.also])
        for key in list(proxy.seen):
            method, params = json.loads(key)
            height = int(params.get("height", 0))
            if method in ("block", "block_results") and (
                newest < height < 2**40
            ):
                del proxy.seen[key]
        for c in cases:
            del c["rust"]
        with open(args.write, "w") as f:
            recorded = {
                "first": args.first,
                "count": args.count,
                "tip": newest,
                "cases": cases,
                "bft": proxy.seen,
            }
            json.dump(recorded, f, separators=(",", ":"))
    if unexplained:
        raise SystemExit(1)


if __name__ == "__main__":
    main()
