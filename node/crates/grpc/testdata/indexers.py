#!/usr/bin/env python3
"""What Heart Monitor and sai-keeper write to their databases when they read a
nibirud, next to a Go node.

  indexers.py NIBID NIBIRUD CLIENTS SEED CONTRACT.wasm CHAIN HOME SDK SAI \\
      POSTGRES HEARTMONITOR HEARTMONITOR_SOURCE KEEPER KEEPER_SOURCE

The first arguments are those of sai_feeds.py, which must have run: its HOME has
both chains, with the Sai contracts and their trades. POSTGRES is a folder with
`bin/postgres` and `bin/initdb`. The other four are the two programs and their
sources, of which only the folder `models` is used. Each node gets a database
cluster of its own, empty at the start, and a network of its own.
"""

import json
import os
import re
import shutil
import subprocess
import sys
import time
import urllib.request
from collections import Counter
from pathlib import Path
from typing import Any

import clients
from clients import GRPC, HOME, NODES, RPC

POSTGRES, MONITOR, MONITOR_SOURCE, KEEPER, KEEPER_SOURCE = map(Path, sys.argv[10:15])
ETH = 545
USER = str(os.getuid())
# Each node makes its own blocks, so these differ between two runs of the same
# node: heights, times, hashes and the numbers of rows that depend on them.
OWN = re.compile(r"block|time|_ts$|_at$|hash|date|height|seq|^id$")


def database(node: str, *command: str) -> str:
    return clients.run(
        "psql", "-X", "-q", "-A", "-t", "-v", "ON_ERROR_STOP=1",
        "-h", HOME / f"{node}-db", "-U", "postgres", *command,
    )  # fmt: skip


def start(node: str, program: Path, source: Path, *args: str) -> subprocess.Popen:
    folder = HOME / f"{node}-{program.name}"
    folder.mkdir()
    shutil.copytree(source / "models", folder / "models")
    host = "127.0.0.1"
    rpc, eth = (f"http://{host}:{NODES[node] + port}" for port in (RPC, ETH))
    suite = (HOME / f"{node}-suite/scripts/e2e/.cache/localnet_contracts.env").read_text()
    contracts = dict(re.findall(r'(\w+)="(.*)"', suite))
    uri = f"postgresql://postgres@{host}:5432/%s?sslmode=disable"
    monitor = program == MONITOR
    environment = {
        "HOME": str(folder),
        "LD_LIBRARY_PATH": os.environ.get("LD_LIBRARY_PATH", ""),
        "NO_PARTITIONS": "true",
        "CHAIN_ID": "nibiru-localnet-0",
        "LOG_FORMAT": "TEXT",
        "DATABASE_URI": uri % ("monitor" if monitor else "keeper"),
        "HM_DATABASE_URI": uri % "monitor",
        "GRPC_ENDPOINT": f"{host}:{NODES[node] + GRPC}",
        "GRPC_ARCHIVE_ENDPOINT": f"{host}:{NODES[node] + GRPC}",
        "GRPC_INSECURE": "true",
        "TENDERMINT_RPC_ENDPOINT": rpc,
        "JSON_RPC_ENDPOINT": eth,
        "EVM_ARCHIVE_RPC_URL": eth,
        "GENESIS_FILE_PATH": str(HOME / f"{node}/config/genesis.json"),
        "ORACLE_CONTRACT_ADDRESS": contracts["ORACLE_ADDRESS"],
        "PERP_CONTRACT_ADDRESS": contracts["PERP_ADDRESS"],
    }
    log = open(HOME / f"{node}-{program.name}.log", "w")
    return subprocess.Popen(
        [program, *args], cwd=folder, env=environment, stdout=log, stderr=log
    )


def tables(node: str, name: str) -> dict[str, list[dict[str, Any]]]:
    listed = database(
        node, "-d", name, "-c",
        "SELECT format('%I.%I', schemaname, tablename) FROM pg_tables "
        "WHERE schemaname NOT IN ('pg_catalog', 'information_schema') ORDER BY 1",
    ).split()  # fmt: skip
    return {
        table: [
            json.loads(row)
            for row in database(
                node, "-d", name, "-c", f"SELECT row_to_json(t) FROM {table} t"
            ).splitlines()
        ]
        for table in listed
    }


def settled(node: str, name: str, wait: int) -> None:
    """Until no table but those of the blocks grows any more."""
    last, since, limit = None, time.time(), time.time() + 240
    while time.time() < limit:
        found = {t: len(rows) for t, rows in tables(node, name).items()}
        found = {t: n for t, n in found.items() if "block" not in t}
        if found != last:
            last, since = found, time.time()
        elif time.time() - since > wait and sum(found.values()):
            return
        time.sleep(3)
    sys.exit(f"{node}: {name} did not come to rest")


def index(node: str) -> None:
    data = HOME / f"{node}-db"
    # The network needs a user that looks like root, and Postgres refuses that one.
    myself = ("unshare", "--user", f"--map-user={USER}")
    clients.run(
        *myself, POSTGRES / "bin/initdb", "-D", data, "-U", "postgres", "-A", "trust",
        "--no-sync", "-E", "UTF8", "--locale=C",
    )  # fmt: skip
    running = []
    try:
        log = open(HOME / f"{node}-postgres.log", "w")
        server = [*myself, POSTGRES / "bin/postgres", "-D", data, "-k", data, "-F"]
        running.append(subprocess.Popen(server, stdout=log, stderr=log))
        ethereum = f"127.0.0.1:{NODES[node] + ETH}"
        flags = ("--json-rpc.enable=true", f"--json-rpc.address={ethereum}")
        settings = HOME / "rust/config/app.toml"
        if node == "rust" and "json-rpc" not in settings.read_text():
            with open(settings, "a") as file:
                file.write(f"[json-rpc]\nenable = true\naddress = '{ethereum}'\n")
        running.append(clients.start(node, *flags))
        clients.wait_for_blocks(node, clients.height(node) + 2)
        for name in ("monitor", "keeper"):
            database(node, "-d", "postgres", "-c", f"CREATE DATABASE {name}")
        running.append(start(node, MONITOR, MONITOR_SOURCE))
        settled(node, "monitor", 15)
        running.append(start(node, KEEPER, KEEPER_SOURCE, "-sync-only"))
        settled(node, "keeper", 20)
        found = {name: tables(node, name) for name in ("monitor", "keeper")}
        found["blocks"] = {
            row["block"]: json.loads(
                urllib.request.urlopen(
                    f"http://127.0.0.1:{NODES[node] + RPC}/block?height={row['block']}"
                ).read()
            )["result"]["block"]["header"]
            for row in found["monitor"]["live.blocks"][-50:]
        }
        (HOME / f"{node}-rows.json").write_text(json.dumps(found))
    finally:
        for process in reversed(running):
            process.terminate()
            process.wait(timeout=60)


def shown(row: dict[str, Any]) -> str:
    return json.dumps({k: v for k, v in row.items() if not OWN.search(k)})


def compare() -> int:
    go, rust = (json.loads((HOME / f"{n}-rows.json").read_text()) for n in NODES)
    failures = 0
    for name in ("monitor", "keeper"):
        for table in sorted(go[name].keys() | rust[name].keys()):
            left, right = (
                Counter(map(shown, found[name].get(table, []))) for found in (go, rust)
            )
            if not left and not right:
                continue
            missing, extra = left - right, right - left
            wrong = bool(missing or extra)
            failures += wrong
            counts = f"{left.total()} and {right.total()} rows"
            print(f"{'DIFFERENT' if wrong else 'same'}  {name} {table}, {counts}")
            for sign, rows in (("go  ", missing), ("rust", extra)):
                for row, count in list(rows.items())[:3]:
                    print(f"    {sign} {count} x {row[:400]}")
    print(f"{failures} differences")
    return failures


def main() -> None:
    if len(sys.argv) > 15:
        index(sys.argv[15])
        return
    alone = ["unshare", "-rn", "sh", "-c", 'ip link set lo up && exec "$@"', "sh"]
    command = [*alone, sys.executable, "-B", *sys.argv]
    running = [subprocess.Popen([*command, node]) for node in NODES]
    if any([process.wait() for process in running]):
        sys.exit("a node failed")
    sys.exit(compare() > 0)


NODES.update(go=26000, rust=26000)

if __name__ == "__main__":
    main()
