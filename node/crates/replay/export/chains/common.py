"""A localnet of one validator, taken through an upgrade that turns eight native
modules into contracts. record.py runs a scenario of contracts.py, mint.py,
hooks.py or staking.py on it. All keys are throwaway keys."""

import base64
import contextlib
import json
import os
import re
import subprocess
import time
import urllib.request

CHAIN = "nibiru-stakingnet-0"
UPGRADE = "x-all-eight"
RPC = "http://127.0.0.1:26657"
KEYS = ["--keyring-backend", "test", "--chain-id", CHAIN]
FEE = ["--gas", "3000000", "--fees", "300000unibi"]


def wait(what, test, seconds=60):
    """Returns the first true result of test."""
    end = time.time() + seconds
    while time.time() < end:
        with contextlib.suppress(OSError):
            if result := test():
                return result
        time.sleep(0.05)
    raise SystemExit(f"timeout: {what}")


def rpc(path):
    with urllib.request.urlopen(f"{RPC}/{path}", timeout=5) as r:
        return json.load(r)["result"]


def height():
    return int(rpc("status")["sync_info"]["latest_block_height"])


def richer(app):
    """A genesis change: 10**12 unibi more for each account."""
    more = 10**12
    for balance in app["bank"]["balances"]:
        coin = next(c for c in balance["coins"] if c["denom"] == "unibi")
        coin["amount"] = str(int(coin["amount"]) + more)
    for coin in app["bank"]["supply"]:
        if coin["denom"] == "unibi":
            coin["amount"] = str(int(coin["amount"]) + more)


def next_block():
    """Waits for a new block, so that what follows shares the one after it."""
    now = height()
    wait("a block", lambda: height() > now)


class Chain:
    def __init__(self, nibid, d):
        self.nibid, self.d, self.home = nibid, d, d / "node0/nibid"

    def run(self, *args):
        done = subprocess.run([self.nibid, *args, "--home", str(self.home)], capture_output=True, text=True)
        if done.returncode:
            raise RuntimeError(f"{args}\n{done.stderr[-2000:]}")
        return done.stdout or done.stderr

    def query(self, *args):
        return json.loads(self.run("q", *args, "--node", RPC.replace("http", "tcp"), "-o", "json"))

    def address(self, key="node0"):
        return self.run("keys", "show", key, "-a", "--keyring-backend", "test").strip()

    def sign(self, *args, key="node0"):
        """A signed transaction of an account in a node's keyring that is not sent."""
        sender = ["--from", key, *KEYS]
        unsigned, signed = self.d / "unsigned.json", self.d / "signed.json"
        node = ["--node", RPC.replace("http", "tcp")]
        unsigned.write_text(self.run("tx", *args, *sender, *FEE, *node, "--generate-only"))
        signed.write_text(self.run("tx", "sign", str(unsigned), *sender, *node))
        return base64.b64decode(self.run("tx", "encode", str(signed)).strip())

    def sign_messages(self, messages, key, gas=3_000_000):
        """A signed transaction of JSON messages."""
        unsigned, signed = self.d / "unsigned.json", self.d / "signed.json"
        fee = {
            "amount": [{"denom": "unibi", "amount": str(gas // 10)}],
            "gas_limit": str(gas),
            "payer": "",
            "granter": "",
        }
        unsigned.write_text(
            json.dumps(
                {
                    "body": {
                        "messages": messages,
                        "memo": "",
                        "timeout_height": "0",
                        "extension_options": [],
                        "non_critical_extension_options": [],
                    },
                    "auth_info": {"signer_infos": [], "fee": fee, "tip": None},
                    "signatures": [],
                }
            )
        )
        signed.write_text(
            self.run("tx", "sign", str(unsigned), "--from", key, *KEYS, "--node", RPC.replace("http", "tcp"))
        )
        return base64.b64decode(self.run("tx", "encode", str(signed)).strip())

    def broadcast(self, tx):
        sent = rpc(f"broadcast_tx_sync?tx=0x{tx.hex()}")
        assert sent["code"] == 0, sent
        return sent["hash"]

    def result(self, tx_hash):
        return wait(f"tx {tx_hash}", lambda: rpc(f"tx?hash=0x{tx_hash}"))

    def tx(self, *args):
        found = self.result(self.broadcast(self.sign(*args)))
        code = found["tx_result"]["code"]
        print(f"height {found['height']}: {' '.join(args[:2])} code {code}", flush=True)
        assert code == 0, found["tx_result"]["log"]
        return found["tx_result"]

    def do(self, what, message, key="node0", ok=True, **options):
        """Sends one message and checks whether it works. ok=None takes both."""
        found = self.result(self.broadcast(self.sign_messages([message], key, **options)))
        result = found["tx_result"]
        print(f"height {found['height']}: {what}: {result['codespace']} {result['code']}", flush=True)
        assert ok is None or (result["code"] == 0) == ok, result["log"]
        return result

    def start(self):
        with open(self.d / "node.log", "ab") as log:
            self.node = subprocess.Popen([self.nibid, "start", "--home", str(self.home)], stdout=log, stderr=log)

    def stop(self):
        self.node.terminate()
        self.node.wait(30)


def sub(path, *changes):
    text = path.read_text()
    for pattern, new in changes:
        text, n = re.subn(pattern, new, text, count=1, flags=re.M)
        assert n == 1, f"{path.name} has no {pattern}"
    path.write_text(text)


def init(nibid, d, genesis):
    """The home of a chain. genesis may change app_state."""
    subprocess.run(
        [
            nibid,
            "testnet",
            "--v",
            "1",
            "-o",
            str(d),
            "--chain-id",
            CHAIN,
            "--keyring-backend",
            "test",
            "--starting-ip-address",
            "127.0.0.1",
        ],
        check=True,
        capture_output=True,
    )
    c = Chain(nibid, d)
    path = c.home / "config/genesis.json"
    # `nibid testnet` signs a commission above the maximum, which genesis refuses.
    doc = json.loads(path.read_text())
    app = doc["app_state"]
    app["genutil"]["gen_txs"] = []
    app["sudo"]["sudoers"]["root"] = c.address()
    path.write_text(json.dumps(doc))
    gentx = d / "gentxs/node0.json"
    gentx.unlink()
    c.run(
        "genesis",
        "gentx",
        "node0",
        "100000000unibi",
        *KEYS,
        "--commission-rate",
        "0.1",
        "--commission-max-rate",
        "0.2",
        "--commission-max-change-rate",
        "0.01",
        "--ip",
        "127.0.0.1",
        "--output-document",
        str(gentx),
    )
    c.run("genesis", "collect-gentxs", "--gentx-dir", str(gentx.parent))
    doc = json.loads(path.read_text())
    app = doc["app_state"]
    app["gov"]["params"].update(voting_period="4s", max_deposit_period="30s")
    app["slashing"]["params"].update(
        signed_blocks_window="20", min_signed_per_window="0.5", downtime_jail_duration="60s"
    )
    app["staking"]["params"]["unbonding_time"] = "120s"
    richer(app)
    genesis(app)
    path.write_text(json.dumps(doc, indent=1))
    sub(
        c.home / "config/config.toml",
        (r"^timeout_commit = .*", 'timeout_commit = "300ms"'),
        (r'^pprof_laddr = ".*"', 'pprof_laddr = ""'),
        (r'^laddr = "tcp://[^"]*:26657"', f'laddr = "{RPC.replace("http", "tcp")}"'),
    )
    return c


@contextlib.contextmanager
def activated(nibid, d, genesis=lambda app: None, before=lambda c: None):
    """A running chain just after the upgrade. before(c) runs while its modules
    are still native, and must not submit a proposal."""
    c = init(nibid, d, genesis)
    os.environ["NIBIRU_STAKINGNET_PRE"] = "1"
    c.start()
    try:
        wait("first blocks", lambda: height() >= 2)
        before(c)
        plan = height() + 48
        prop = d / "prop.json"
        authority = re.search(r"nibi1[0-9a-z]+", json.dumps(c.query("auth", "module-account", "gov"))).group()
        prop.write_text(
            json.dumps(
                {
                    "messages": [
                        {
                            "@type": "/cosmos.upgrade.v1beta1.MsgSoftwareUpgrade",
                            "authority": authority,
                            "plan": {"name": UPGRADE, "height": str(plan), "info": ""},
                        }
                    ],
                    "deposit": "10000000unibi",
                    "title": UPGRADE,
                    "summary": UPGRADE,
                }
            )
        )
        c.tx("gov", "submit-proposal", str(prop))
        c.tx("gov", "vote", "1", "yes")
        wait("the halt", lambda: "UPGRADE" in (d / "node.log").read_text(errors="replace"), 90)
        time.sleep(1)
        c.stop()
        del os.environ["NIBIRU_STAKINGNET_PRE"]
        c.start()
        wait("blocks after the upgrade", lambda: height() >= plan + 2)
        c.upgrade = plan
        yield c
        last = height() + 2
        wait("the last blocks", lambda: height() >= last)
    finally:
        c.stop()
