"""Syncs the same generated chain with Rust and with Go's reactor.

Usage: python3 bench.py GOBENCH RUST_SYNC [BLOCKS TXS TXBYTES VALIDATORS PEERS ROUNDS]

GOBENCH is `go build ./node/crates/bft-blocksync/testdata/gobench`. RUST_SYNC is
`cargo build --release -p nibiru-bft-blocksync --example sync`. Go serves the
chain to both from memory. Each writes to its own database on disk. Transfer
rates have no limit. Both run on an application that does nothing, on the same
four cores. The source has the other cores.
"""

import os
import subprocess
import sys
import tempfile

CORES = 4
# A limit on Go's threads would not hold for Rust.
ENV = {k: v for k, v in os.environ.items() if k != "GOMAXPROCS"}


def run(command: list[str]) -> tuple[float, float, float]:
    """Returns seconds, CPU seconds and peak memory in MiB."""
    limits = ["timeout", "60", "taskset", "-c", f"0-{CORES - 1}"]
    child = subprocess.Popen(
        limits + command, stdout=subprocess.PIPE, text=True, env=ENV
    )
    assert child.stdout
    seconds = child.stdout.read()
    _, status, usage = os.wait4(child.pid, 0)
    child.returncode = os.waitstatus_to_exitcode(status)
    if child.returncode:
        raise SystemExit(f"{command[0]} failed: {child.returncode}")
    cpu = usage.ru_utime + usage.ru_stime
    return float(seconds), cpu, usage.ru_maxrss / 1024


def main() -> None:
    go, rust = map(os.path.abspath, sys.argv[1:3])
    numbers = [int(arg) for arg in sys.argv[3:]] or [1000, 50, 1000, 60, 4, 3]
    blocks, *_, rounds = numbers
    with tempfile.TemporaryDirectory() as folder:
        genesis = os.path.join(folder, "genesis.json")
        others = f"{CORES}-{(os.cpu_count() or CORES) - 1}"
        chain = [str(n) for n in numbers[:-1]]
        with subprocess.Popen(
            ["taskset", "-c", others, go, "serve", genesis, *chain],
            env=ENV,
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            text=True,
        ) as source:
            assert source.stdin and source.stdout
            peers = source.stdout.readline().split()
            height = blocks - 5  # the last ones have nothing to prove them
            args = [genesis, str(height), *peers]
            print("blocks, txs, bytes, validators, peers:", *chain, flush=True)
            for _ in range(rounds):
                for name, command in ("go", [go, "sync"]), ("rust", [rust]):
                    took, cpu, memory = run(command + args)
                    print(
                        f"{name:5} {height / took:7.0f} blocks/s"
                        f" {cpu / height * 1e6:7.0f} us CPU/block"
                        f" {memory:6.0f} MiB",
                        flush=True,
                    )
            source.stdin.close()


if __name__ == "__main__":
    main()
