#!/usr/bin/env python3
"""Compares the answers of the Go and Rust proxies in front of a localnet.

Starts a node with x/cli/localnet.sh in a new folder, both proxies with the
same config, and sends every request to both, twice, so that the second one can
come from the cache. Stops everything at the end.

    localnet.py --node nibiru --go cosmoguard --rust cosmoguard
"""

import argparse
import base64
import http.client
import json
import os
import re
import signal
import socket
import subprocess
import sys
import tempfile
import time
from pathlib import Path

REPO = Path(__file__).resolve().parents[4]
NODE = {"rpc": 27657, "lcd": 27317, "grpc": 27090, "evm": 27545, "ws": 27546}
FIRST = {"go": 27700, "rust": 27710}
ORDER = ["rpc", "lcd", "grpc", "evm", "ws", "metrics"]
# They differ from request to request, or from connection to connection.
IGNORED = {"date", "x-request-id", "connection", "transfer-encoding",
           "content-length", "keep-alive", "x-server-time"}

CONFIG = """
host: 127.0.0.1
enableEvm: true
rpcPort: {rpc}
lcdPort: {lcd}
grpcPort: {grpc}
evmRpcPort: {evm}
evmRpcWsPort: {ws}
metrics: {{enable: true, port: {metrics}}}
node: {{host: 127.0.0.1, rpcPort: 27657, lcdPort: 27317, grpcPort: 27090, \
evmRpcPort: 27545, evmRpcWsPort: 27546}}
cache: {{ttl: 1h}}
lcd:
  default: allow
  rules:
  - {{paths: ["/cosmos/tx/v1beta1/txs"], methods: [POST], action: deny}}
  - {{paths: ["/cosmos/**"], methods: [GET], action: allow, \
cache: {{enable: true}}}}
rpc:
  default: allow
  webSocketEnabled: true
  rules:
  - {{paths: ["/dial_*", "/unsafe_*"], action: deny}}
  - {{paths: ["/block"], methods: [GET], query: {{height: "*"}}, \
action: allow, cache: {{enable: true}}}}
  jsonrpc:
    default: allow
    rules:
    - {{methods: ["broadcast_*"], action: deny}}
    - {{methods: [block, commit, validators, genesis, tx], action: allow, \
cache: {{enable: true}}}}
grpc:
  default: allow
  rules:
  - {{methods: ["/cosmos.bank.v1beta1.Query/*"], action: allow, \
cache: {{enable: true}}}}
evm:
  rpc:
    default: allow
    rules:
    - {{methods: ["debug_*"], action: deny}}
    - {{methods: [eth_getBlockByNumber, eth_chainId], action: allow, \
cache: {{enable: true}}}}
  ws: {{default: allow}}
"""


def request(port, method, path, body=None, headers={}):
    connection = http.client.HTTPConnection("127.0.0.1", port, timeout=20)
    try:
        connection.request(method, path, body,
                           {"Host": "test", **headers})
        answer = connection.getresponse()
        kept = sorted((name.lower(), value)
                      for name, value in answer.getheaders()
                      if name.lower() not in IGNORED)
        return answer.status, kept, answer.read().decode()
    finally:
        connection.close()


def call(method, params, id=1):
    return json.dumps(
        {"jsonrpc": "2.0", "id": id, "method": method, "params": params})


class Socket:
    """The few parts of the WebSocket protocol that this needs."""

    def __init__(self, port, path):
        self.stream = socket.create_connection(("127.0.0.1", port), 20)
        self.file = self.stream.makefile("rb")
        key = base64.b64encode(os.urandom(16)).decode()
        self.stream.sendall(
            f"GET {path} HTTP/1.1\r\nHost: test\r\nUpgrade: websocket\r\n"
            f"Connection: Upgrade\r\nSec-WebSocket-Key: {key}\r\n"
            "Sec-WebSocket-Version: 13\r\n\r\n".encode())
        status = self.file.readline()
        assert b" 101 " in status, status
        while self.file.readline() != b"\r\n":
            pass

    def send(self, text):
        data = text.encode()
        size = len(data)
        head = bytes([0x81, 0x80 | size]) if size < 126 else (
            bytes([0x81, 0x80 | 126]) + size.to_bytes(2, "big"))
        # A mask of zeros leaves the data as it is.
        self.stream.sendall(head + bytes(4) + data)

    def next(self):
        while True:
            text = b""
            last = False
            while not last:
                first, size = self.file.read(2)
                last = bool(first & 0x80)
                if size in (126, 127):
                    size = int.from_bytes(self.file.read(
                        2 if size == 126 else 8), "big")
                part = self.file.read(size)
                if first & 0x0F in (0, 1):
                    text += part
            if text:
                return json.loads(text)


def cases(height):
    """Name, service, method, path, body. They ask about a fixed height."""
    json_type = {"Content-Type": "application/json"}
    at = {"x-cosmos-block-height": str(height)}
    old = str(height)
    for path in [
        f"/block?height={old}", f"/commit?height={old}",
        f"/block_results?height={old}", f"/validators?height={old}",
        "/genesis", "/health", "/", "/nothing", "/dial_seeds",
        "/block?height=x", "/block?height=99999999",
        "/abci_query?path=%22/x%22", f"/tx_search?query=%22tx.height={old}%22",
    ]:
        yield "rpc", "GET", path, None, {}
    for path in [
        "/cosmos/bank/v1beta1/params", "/cosmos/bank/v1beta1/supply",
        "/cosmos/staking/v1beta1/validators?pagination.limit=1",
        f"/cosmos/base/tendermint/v1beta1/blocks/{old}",
        "/cosmos/bank/v1beta1/balances/bad", "/nothing",
        "/cosmos/auth/v1beta1/params",
    ]:
        yield "lcd", "GET", path, None, at
    yield "lcd", "POST", "/cosmos/tx/v1beta1/txs", "{}", json_type
    yield "lcd", "OPTIONS", "/cosmos/bank/v1beta1/params", None, {}
    single = [
        call("block", {"height": old}), call("commit", [old], "text"),
        call("validators", {"height": old}), call("health", {}),
        call("block", {"height": "x"}), call("nothing", {}),
        call("broadcast_tx_sync", {"tx": "AA=="}), "{", "[]",
        '{"jsonrpc":"2.0","method":"health"}',
    ]
    batch = [call("block", {"height": old}, 1), call("health", {}, 2),
             call("broadcast_tx_sync", {}, 3), call("nothing", {}, 4)]
    for body in [*single, f"[{','.join(batch)}]"]:
        yield "rpc", "POST", "/", body, json_type
    number = hex(height)
    evm = [
        call("eth_chainId", []), call("eth_getBlockByNumber", [number, False]),
        call("eth_getBlockByNumber", [number, True]), call("net_version", []),
        call("eth_getBalance", ["0x" + "00" * 20, number]),
        call("eth_getLogs", [{"fromBlock": number, "toBlock": number}]),
        call("eth_call", [{}, number]), call("eth_nothing", []),
        call("debug_traceBlockByNumber", [number, {}]),
    ]
    block = call("eth_getBlockByNumber", [number, False], 2)
    for body in [*evm, f"[{evm[0]},{block}]"]:
        yield "evm", "POST", "/", body, json_type


def compare_sockets(ports, height):
    """The same calls and subscriptions over WebSockets."""
    results = {}
    for name in ports:
        comet = Socket(ports[name]["rpc"], "/websocket")
        got = []
        for text in [call("block", {"height": str(height)}, 5),
                     call("broadcast_tx_sync", {}, 6), call("nothing", {}, 7),
                     call("subscribe", {"query": "bad query"}, 8)]:
            comet.send(text)
            got.append(comet.next())
        comet.send(call("subscribe", {"query": "tm.event='NewBlock'"}, 9))
        got.append(comet.next())
        event = comet.next()
        got.append([event["id"], sorted(event["result"]),
                    event["result"]["query"], event["result"]["data"]["type"]])
        eth = Socket(ports[name]["ws"], "/")
        eth.send(call("eth_getBlockByNumber", [hex(height), False], 1))
        got.append(eth.next())
        results[name] = got
        eth.send(call("eth_subscribe", ["newHeads"], 2))
        answer = eth.next()
        if name == "go" and "error" in answer:
            # The node takes only numbers as this ID, and Go sends text.
            print(f"go: no eth_subscribe: {answer['error']['message']}")
            continue
        handle = answer["result"]
        event = eth.next()
        assert event["method"] == "eth_subscription", event
        assert event["params"]["subscription"] == handle, event
        assert "stateRoot" in event["params"]["result"], event
        eth.send(call("eth_unsubscribe", [handle], 3))
        answer = eth.next()
        while "id" not in answer:
            answer = eth.next()
        assert answer["result"] is True, answer
        print(f"{name}: eth_subscribe works")
    return results


def metrics(port):
    """The names of the proxy's own metrics, each with its labels."""
    found = set()
    for line in request(port, "GET", "/metrics")[2].splitlines():
        if not line.startswith(("#", "go_", "process_", "promhttp_")):
            name, _, labels = line.partition("{")
            labels = re.findall(r'(\w+)="', labels)
            found.add(f"{name.split(' ')[0]}{{{','.join(sorted(labels))}}}")
    return found


def main():
    parser = argparse.ArgumentParser(description=__doc__.split("\n")[0])
    for name in ("node", "go", "rust"):
        parser.add_argument(f"--{name}", required=True)
    args = parser.parse_args()
    node = Path(args.node).resolve()
    ports = {name: dict(zip(ORDER, range(first, first + 6)))
             for name, first in FIRST.items()}
    different = 0

    def check(what, go, rust):
        nonlocal different
        if go != rust:
            different += 1
            print(f"DIFFERENT {what}\n  Go:   {str(go)[:600]}"
                  f"\n  Rust: {str(rust)[:600]}")

    with tempfile.TemporaryDirectory(prefix="guard-localnet-") as folder:
        folder = Path(folder)
        home = folder / "home"
        # `localnet.sh` calls the binary for all steps. Only the last one,
        # `start`, needs other ports.
        wrapper = folder / "nibiru"
        wrapper.write_text(f"""#!/bin/bash
if [[ "$1" == start ]]; then
  sed -i -e '/^\\[api\\]/,/^\\[/ s|^address = .*|\
address = "tcp://127.0.0.1:{NODE["lcd"]}"|' \
-e 's|^metrics-address = .*|metrics-address = "127.0.0.1:27065"|' \
"{home}/config/app.toml"
  exec "{node}" "$@" --rpc.laddr tcp://127.0.0.1:{NODE["rpc"]} \
--rpc.pprof_laddr "" --p2p.laddr tcp://127.0.0.1:27656 \
--grpc.address 127.0.0.1:{NODE["grpc"]} --grpc-web.enable=false \
--json-rpc.address 127.0.0.1:{NODE["evm"]} \
--json-rpc.ws-address 127.0.0.1:{NODE["ws"]}
fi
exec "{node}" "$@"
""")
        wrapper.chmod(0o755)
        env = {**os.environ, "BINARY": str(wrapper),
               "NIBIRU_LOCALNET_HOME": str(home)}
        started = []

        def start(command, log):
            with open(folder / log, "wb") as out:
                started.append(subprocess.Popen(
                    command, stdout=out, stderr=out, env=env,
                    start_new_session=True))

        try:
            start(["bash", str(REPO / "x/cli/localnet.sh"), "--run",
                   "--log-level", "error"], "node.log")
            def is_open(port):
                with socket.socket() as probe:
                    return probe.connect_ex(("127.0.0.1", port)) == 0

            height = 0
            deadline = time.time() + 90
            while height < 5 or not all(map(is_open, NODE.values())):
                if time.time() > deadline or started[0].poll() is not None:
                    log = (folder / "node.log").read_text(errors="replace")
                    closed = [n for n in NODE if not is_open(NODE[n])]
                    sys.exit(f"no localnet, closed: {closed}\n{log[-3000:]}")
                time.sleep(0.5)
                try:
                    status = json.loads(request(NODE["rpc"], "GET",
                                                "/status")[2])
                    info = status["result"]["sync_info"]
                    height = int(info["latest_block_height"])
                except (OSError, ValueError, KeyError):
                    pass
            for name in ports:
                file = folder / f"{name}.yaml"
                file.write_text(CONFIG.format(**ports[name]))
                start([getattr(args, name), "-config", str(file)],
                      f"{name}.log")
                while True:
                    if started[-1].poll() is not None:
                        sys.exit((folder / f"{name}.log").read_text())
                    try:
                        port = ports[name]["metrics"]
                        if request(port, "GET", "/readyz")[0] == 200:
                            break
                    except OSError:
                        pass
                    time.sleep(0.1)

            count = 0
            for service, method, path, body, headers in cases(height - 2):
                for turn in ("first", "second"):
                    go, rust = (request(ports[name][service], method, path,
                                        body, headers) for name in ports)
                    count += 1
                    check(f"{turn}: {service} {method} {path} {body}", go, rust)

            sockets = compare_sockets(ports, height - 2)
            for go, rust in zip(sockets["go"], sockets["rust"]):
                count += 1
                check("WebSocket", go, rust)

            for query in (["bank", "total"], ["bank", "denom-metadata"],
                          ["staking", "params"], ["bank", "total"],
                          ["bank", "balances", "bad"]):
                go, rust = (subprocess.run(
                    [node, "query", *query, "--height", str(height - 2),
                     "--grpc-addr", f"127.0.0.1:{ports[name]['grpc']}",
                     "--grpc-insecure", "--home", home, "-o", "json"],
                    capture_output=True, text=True, timeout=60)
                    for name in ports)
                count += 1
                check(f"gRPC {query}", (go.returncode, go.stdout),
                      (rust.returncode, rust.stdout))
                # Both must have gone through the proxy.
                if query[-1] != "bad" and go.returncode:
                    sys.exit(f"query failed: {go.stderr[-800:]}")
            for name in ports:
                log = (folder / f"{name}.log").read_text()
                print(f"{name}: {log.count('/cosmos.bank.v1beta1.Query/')} "
                      "bank queries over gRPC")
            go, rust = (metrics(ports[name]["metrics"]) for name in ports)
            print(f"{len(go & rust)} metrics in both")
            print("only Go:", *sorted(go - rust))
            print("only Rust:", *sorted(rust - go))
            print(f"{count - different} of {count} answers are equal")
        finally:
            for process in started:
                try:
                    os.killpg(process.pid, signal.SIGKILL)
                except ProcessLookupError:
                    pass
                process.wait()
    return 1 if different else 0


if __name__ == "__main__":
    sys.exit(main())
