#!/usr/bin/env python3
"""Rehearse a store-changing upgrade on a local multi-validator chain.

Builds nibid from two git refs, starts N validators on the base binary,
passes a MsgSoftwareUpgrade through gov, waits for every node to halt,
restarts them on the new binary, then checks that:

- every node has the same app hash after the upgrade,
- the stores in InertStoreRetirement.RetiredStoreNames are gone on every
  node and a few core stores are still mounted,
- a genesis export has no retired module sections and passes
  validate-genesis,
- a node stopped for the export rejoins.

If the new ref does not register the upgrade, the script adds
InertStoreRetirement{}.Upgrade(NAME) to AllUpgrades in its copy of the tree.
The repository itself is never changed.

Prints the plan and exits by default. Pass --run to execute:

    python3 contrib/scripts/rehearse_upgrade.py \\
        --base-ref origin/main --new-ref HEAD --validators 4 --run

Zero dependencies. Tests: python3 -m unittest contrib/scripts/rehearse_upgrade_test.py
"""
from __future__ import annotations

import argparse
import hashlib
import json
import os
import pathlib
import re
import shlex
import shutil
import signal
import subprocess
import sys
import tempfile
import time
import urllib.request
from dataclasses import dataclass, field

REPO = pathlib.Path(__file__).resolve().parents[2]
WASMVM_LIB = "lib/wasmvm/internal/api/libwasmvm.x86_64.so"
ALL_UPGRADES = "app/upgrades/all_upgrades.go"
RETIREMENT = "app/upgrades/retirement.go"
KEPT_STORES = ["bank", "acc", "staking", "wasm", "evm"]
LOCALHOST_ERR = "connection identifier is not in the format: `connection-{N}`"
# Only these variables reach child processes: the node never sees secrets.
ENV_KEYS = ("PATH", "HOME", "LANG", "GOPATH", "GOCACHE", "GOMODCACHE", "GOFLAGS", "TMPDIR")


# ---------------------------------------------------------------- pure parts
def port(index: int, kind: str, base: int = 37000) -> int:
    """Node `index` uses base + 100 * index + a fixed offset per service."""
    offsets = {"p2p": 56, "rpc": 57, "abci": 58, "grpc": 90}
    return base + 100 * index + offsets[kind]


def toml_set(text: str, section: str, key: str, value: str) -> str:
    """Set `key = value` in `[section]` ("" is the top level). The key must
    already exist there: a missing key means the config format changed."""
    out, cur, hit = [], "", False
    for line in text.splitlines():
        s = line.strip()
        if s.startswith("[") and s.endswith("]"):
            cur = s[1:-1]
        if cur == section and re.match(rf"{re.escape(key)}\s*=", s):
            line, hit = f"{key} = {value}", True
        out.append(line)
    if not hit:
        raise KeyError(f"[{section}] {key} not found")
    return "\n".join(out) + "\n"


def register_upgrade(all_upgrades_go: str, name: str) -> str:
    """Append InertStoreRetirement{}.Upgrade(name) to AllUpgrades, unless an
    upgrade with that name is already there."""
    if f'"{name}"' in all_upgrades_go:
        return all_upgrades_go
    m = re.search(r"var AllUpgrades = \[\]Upgrade\{\n(.*?)\n\}", all_upgrades_go, re.S)
    if not m:
        raise ValueError("AllUpgrades list not found")
    entry = f'\tInertStoreRetirement{{}}.Upgrade("{name}"),'
    return all_upgrades_go[: m.end(1)] + "\n" + entry + all_upgrades_go[m.end(1):]


def retired_stores(retirement_go: str) -> list[str]:
    """The names RetiredStoreNames returns."""
    m = re.search(r"RetiredStoreNames\(\) \[\]string \{\s*return \[\]string\{([^}]*)\}", retirement_go)
    names = re.findall(r'"([^"]+)"', m.group(1)) if m else []
    if not names:
        raise ValueError("RetiredStoreNames not found")
    return names


def peers(node_ids: list[str], index: int) -> str:
    return ",".join(f"{nid}@127.0.0.1:{port(j, 'p2p')}" for j, nid in enumerate(node_ids) if j != index)


def proposal(gov_addr: str, name: str, height: int) -> dict:
    return {
        "messages": [{"@type": "/cosmos.upgrade.v1beta1.MsgSoftwareUpgrade", "authority": gov_addr,
                      "plan": {"name": name, "height": str(height), "info": ""}}],
        "metadata": "", "deposit": "1000000unibi", "title": name, "summary": f"rehearse {name}",
    }


def fast_gov(genesis: dict, root: str) -> dict:
    """Short voting, a small deposit, and `root` as the sudo root."""
    gov = genesis["app_state"]["gov"]["params"]
    gov["voting_period"] = "15s"
    if "expedited_voting_period" in gov:
        gov["expedited_voting_period"] = "10s"
    gov["min_deposit"] = [{"denom": "unibi", "amount": "1000000"}]
    genesis["app_state"]["sudo"]["sudoers"]["root"] = root
    return genesis


def layout_errors(status: dict[tuple[int, str], str], retired: list[str]) -> list[str]:
    """After the upgrade a retired store must be absent and any other store
    mounted. `status` maps (node, store) to "mounted" or "absent"."""
    return [f"node{i} {s}: {v}" for (i, s), v in sorted(status.items())
            if v != ("absent" if s in retired else "mounted")]


def strip_localhost(state: dict) -> dict:
    """Drop IBC's built-in connection-localhost. Its own genesis validation
    rejects that ID, on the base binary too, so validate-genesis of any
    export fails on it."""
    conn = state["app_state"]["ibc"]["connection_genesis"]
    conn["connections"] = [c for c in conn["connections"] if c.get("id") != "connection-localhost"]
    return state


def export_errors(state: dict, retired: list[str]) -> list[str]:
    left = sorted(set(state.get("app_state", {})) & set(retired))
    return [f"export still has {s}" for s in left]


@dataclass
class Plan:
    base_ref: str
    new_ref: str
    validators: int
    upgrade: str
    workdir: pathlib.Path
    build_prefix: list[str] = field(default_factory=list)
    wasmvm_lib: pathlib.Path | None = None
    db_backend: str = "pebbledb"
    upgrade_delay: int = 25

    def binary(self, side: str, commit: str) -> pathlib.Path:
        return self.workdir / f"nibid-{side}-{commit}"

    def build_argv(self, out: pathlib.Path) -> list[str]:
        tags = ["-tags", "pebbledb"] if self.db_backend == "pebbledb" else []
        return [*self.build_prefix, "go", "build", "-mod=readonly", *tags, "-o", str(out), "./x/cli"]

    def describe(self, commits: dict[str, str]) -> list[str]:
        lines = [f"base {self.base_ref} ({commits['base']}) -> new {self.new_ref} ({commits['new']})",
                 f"upgrade {self.upgrade} via gov, {self.upgrade_delay} blocks after the proposal",
                 f"{self.validators} validators, db {self.db_backend}, workdir {self.workdir}"]
        for side in ("base", "new"):
            lines.append(f"build ({side}): " + shlex.join(self.build_argv(self.binary(side, commits[side]))))
        for i in range(self.validators):
            lines.append(f"node{i}: rpc {port(i, 'rpc')}, p2p {port(i, 'p2p')}, grpc {port(i, 'grpc')}")
        return lines


# ---------------------------------------------------------------- execution
class Failed(Exception):
    pass


def log(*a):
    print(time.strftime("%H:%M:%S"), *a, flush=True)


def env() -> dict[str, str]:
    return {k: v for k, v in os.environ.items() if k in ENV_KEYS}


def sh(argv: list, cwd=None, check=True) -> str:
    r = subprocess.run([str(a) for a in argv], cwd=cwd, capture_output=True, text=True, env=env())
    if check and r.returncode:
        raise Failed(f"{shlex.join(map(str, argv))}\n{(r.stdout + r.stderr)[-2000:]}")
    return r.stdout + r.stderr


class Rehearsal:
    def __init__(self, plan: Plan):
        self.p, self.procs = plan, {}

    def home(self, i):
        return self.p.workdir / f"node{i}"

    def cli(self, binary, i, *args, check=True):
        return sh([binary, *args, "--home", self.home(i)], check=check)

    # -- trees and binaries
    def tree(self, ref: str, side: str, register: bool) -> pathlib.Path:
        src = self.p.workdir / f"src-{side}"
        shutil.rmtree(src, ignore_errors=True)
        src.mkdir(parents=True)
        archive = subprocess.Popen(["git", "-C", str(REPO), "archive", ref], stdout=subprocess.PIPE)
        subprocess.run(["tar", "-x", "-C", str(src)], stdin=archive.stdout, check=True)
        if archive.wait():
            raise Failed(f"git archive {ref} failed")
        if self.p.wasmvm_lib:
            shutil.copy(self.p.wasmvm_lib, src / WASMVM_LIB)
        if register:
            f = src / ALL_UPGRADES
            f.write_text(register_upgrade(f.read_text(), self.p.upgrade))
        return src

    def build(self, src, out, rebuild):
        if out.exists() and not rebuild:
            log("reuse", out.name)
            return
        log("CMD", shlex.join(self.p.build_argv(out)), f"(in {src.name})")
        sh(self.p.build_argv(out), cwd=src)

    # -- chain
    def setup(self, base) -> list[str]:
        n, chain = self.p.validators, self.chain
        for i in range(n):
            shutil.rmtree(self.home(i), ignore_errors=True)
            self.cli(base, i, "init", f"val{i}", "--chain-id", chain)
            self.cli(base, i, "keys", "add", "val", "--keyring-backend", "test")
        self.cli(base, 0, "keys", "add", "grantee", "--keyring-backend", "test")
        addrs = [self.cli(base, i, "keys", "show", "val", "-a", "--keyring-backend", "test").strip()
                 for i in range(n)]
        for a in addrs:
            self.cli(base, 0, "genesis", "add-genesis-account", a, "10000000000000unibi")
        g0 = self.home(0) / "config/genesis.json"
        g0.write_text(json.dumps(fast_gov(json.loads(g0.read_text()), addrs[0])))
        gentx = self.home(0) / "config/gentx"
        gentx.mkdir(exist_ok=True)
        for i in range(n):
            if i:
                shutil.copy(g0, self.home(i) / "config/genesis.json")
            self.cli(base, i, "genesis", "gentx", "val", "900000000unibi", "--chain-id", chain,
                     "--keyring-backend", "test", "--ip", "127.0.0.1", "--p2p-port", str(port(i, "p2p")))
            if i:
                for f in (self.home(i) / "config/gentx").glob("*.json"):
                    shutil.copy(f, gentx / f.name)
        self.cli(base, 0, "genesis", "collect-gentxs")
        self.cli(base, 0, "genesis", "validate-genesis")
        ids = [self.node_id(base, i) for i in range(n)]
        for i in range(n):
            if i:
                shutil.copy(g0, self.home(i) / "config/genesis.json")
            self.configure(i, peers(ids, i))
        return addrs

    def node_id(self, base, i):
        for cmd in ("comet", "tendermint"):
            out = self.cli(base, i, cmd, "show-node-id", check=False).strip().splitlines()
            if out and re.fullmatch(r"[0-9a-f]{40}", out[-1]):
                return out[-1]
        raise Failed(f"no node id for node{i}")

    def configure(self, i, peer_list):
        c, a = self.home(i) / "config/config.toml", self.home(i) / "config/app.toml"
        ct, at = c.read_text(), a.read_text()
        for sec, k, v in [("rpc", "laddr", f'"tcp://127.0.0.1:{port(i, "rpc")}"'), ("rpc", "pprof_laddr", '""'),
                          ("p2p", "laddr", f'"tcp://127.0.0.1:{port(i, "p2p")}"'),
                          ("p2p", "persistent_peers", f'"{peer_list}"'), ("p2p", "addr_book_strict", "false"),
                          ("p2p", "allow_duplicate_ip", "true"),
                          ("", "proxy_app", f'"tcp://127.0.0.1:{port(i, "abci")}"'),
                          ("", "db_backend", f'"{self.p.db_backend}"'), ("consensus", "timeout_commit", '"1s"')]:
            ct = toml_set(ct, sec, k, v)
        for sec, k, v in [("", "minimum-gas-prices", '"0unibi"'), ("api", "enable", "false"),
                          ("grpc", "address", f'"127.0.0.1:{port(i, "grpc")}"'), ("grpc-web", "enable", "false"),
                          ("json-rpc", "enable", "false")]:
            at = toml_set(at, sec, k, v)
        c.write_text(ct)
        a.write_text(at)

    def start(self, binary, i, tag):
        out = open(self.p.workdir / f"node{i}-{tag}.log", "w")
        self.procs[i] = subprocess.Popen([str(binary), "start", "--home", str(self.home(i))],
                                         stdout=out, stderr=subprocess.STDOUT, env=env(),
                                         start_new_session=True)

    def stop(self, i):
        p = self.procs.get(i)
        if p and p.poll() is None:
            os.killpg(p.pid, signal.SIGTERM)
            try:
                p.wait(30)
            except subprocess.TimeoutExpired:
                os.killpg(p.pid, signal.SIGKILL)

    def stop_all(self):
        for i in list(self.procs):
            self.stop(i)

    def rpc(self, i, path):
        with urllib.request.urlopen(f"http://127.0.0.1:{port(i, 'rpc')}/{path}", timeout=5) as r:
            return json.load(r)

    def height(self, i):
        try:
            return int(self.rpc(i, "status")["result"]["sync_info"]["latest_block_height"])
        except Exception:
            return 0

    def app_hash(self, i, h):
        return self.rpc(i, f"block?height={h}")["result"]["block"]["header"]["app_hash"]

    def wait(self, h, nodes, timeout=300):
        end = time.time() + timeout
        while time.time() < end:
            if all(self.height(i) >= h for i in nodes):
                return
            if any(self.procs[i].poll() is not None for i in nodes):
                return
            time.sleep(1)
        raise Failed(f"timeout at height {h}: {[self.height(i) for i in nodes]}")

    def store(self, i, name):
        try:
            r = self.rpc(i, f'abci_query?path="/store/{name}/key"&data=0x00')["result"]["response"]
            return "mounted" if r.get("code", 0) == 0 else "absent"
        except Exception as e:
            return f"error {e}"

    def step(self, what, i=0):
        h = self.height(i)
        log(f"STEP {what} | node{i} h {h} app_hash {self.app_hash(i, h) if h else '?'}")

    def tx(self, binary, i, *args):
        log("CMD", binary.name, "tx", *args)
        out = self.cli(binary, i, "tx", *args, "--from", "val", "--keyring-backend", "test",
                       "--chain-id", self.chain, "--node", f"tcp://127.0.0.1:{port(i, 'rpc')}",
                       "--yes", "--gas", "500000", "--fees", "25000unibi", "--output", "json")
        code = re.search(r'"code":(\d+)', out)
        if '"txhash"' not in out or (code and code.group(1) != "0"):
            raise Failed(f"tx {args}: {out[-1500:]}")
        time.sleep(3)

    # -- the rehearsal
    def run(self, base, new, retired):
        n, all_nodes, up = self.p.validators, range(self.p.validators), self.p.upgrade
        self.chain = f"nibiru-rehearse-{n}v"
        addrs = self.setup(base)
        for i in all_nodes:
            self.start(base, i, "base")
        self.wait(3, all_nodes)
        grantee = self.cli(base, 0, "keys", "show", "grantee", "-a", "--keyring-backend", "test").strip()
        if "feegrant" in retired:
            self.tx(base, 0, "feegrant", "grant", addrs[0], grantee)
            self.step("feegrant granted")
        acc = json.loads(self.cli(base, 0, "q", "auth", "module-account", "gov", "--node",
                                  f"tcp://127.0.0.1:{port(0, 'rpc')}", "--output", "json"))["account"]
        gov_addr = acc.get("base_account", acc)["address"]
        upgrade_h = self.height(0) + self.p.upgrade_delay
        prop = self.p.workdir / "proposal.json"
        prop.write_text(json.dumps(proposal(gov_addr, up, upgrade_h)))
        self.tx(base, 0, "gov", "submit-proposal", str(prop))
        self.step(f"proposal 1 submitted ({up} at {upgrade_h})")
        for i in all_nodes:
            self.tx(base, i, "gov", "vote", "1", "yes")
        self.step(f"{n} yes votes")
        before = {(i, s): self.store(i, s) for i in all_nodes for s in retired + KEPT_STORES}
        unmounted = [k for k, v in before.items() if v != "mounted"]
        log(f"before upgrade: {len(before) - len(unmounted)}/{len(before)} stores mounted", unmounted or "")
        self.wait(upgrade_h - 1, all_nodes, timeout=240)
        halted, end = set(), time.time() + 90
        while time.time() < end and len(halted) < n:
            halted |= {i for i in all_nodes
                       if f'UPGRADE "{up}" NEEDED' in (self.p.workdir / f"node{i}-base.log").read_text()}
            time.sleep(1)
        if len(halted) < n:
            raise Failed(f"only nodes {sorted(halted)} halted for {up}")
        for i in all_nodes:
            self.step("halted", i)
        self.stop_all()

        for i in all_nodes:
            self.start(new, i, "new")
        self.wait(upgrade_h + 10, all_nodes)
        dead = [i for i in all_nodes if self.procs[i].poll() is not None]
        if dead:
            raise Failed(f"new binary exited on nodes {dead}; see node{dead[0]}-new.log")
        check_h = upgrade_h + 5
        for i in all_nodes:
            log(f"STEP upgraded | node{i} app_hash at {upgrade_h + 1}: {self.app_hash(i, upgrade_h + 1)}"
                f" at {check_h}: {self.app_hash(i, check_h)}")
        if len({self.app_hash(i, check_h) for i in all_nodes}) != 1:
            raise Failed(f"app hashes differ at {check_h}")
        after = {(i, s): self.store(i, s) for i in all_nodes for s in retired + KEPT_STORES}
        bad = layout_errors(after, retired)
        if bad:
            raise Failed(f"store layout after upgrade: {bad}")
        log(f"after upgrade: {len(retired)} stores gone, {len(KEPT_STORES)} kept on all {n} nodes")

        self.stop(0)
        if n > 1:
            self.step("before export, node0 stopped", 1)
        exported = self.p.workdir / "export.json"
        log("CMD", new.name, "export --output-document", exported.name)
        self.cli(new, 0, "export", "--output-document", str(exported))
        state = json.loads(exported.read_text())
        bad = export_errors(state, retired)
        if bad:
            raise Failed("; ".join(bad))
        log(f"export: initial_height {state.get('initial_height')}, sha256",
            hashlib.sha256(exported.read_bytes()).hexdigest())
        self.validate(new, exported, state)
        if n > 1:
            self.start(new, 0, "rejoin")
            target = max(self.height(i) for i in range(1, n)) + 5
            self.wait(target, all_nodes, timeout=120)
            h = min(self.height(i) for i in all_nodes)
            hashes = {self.app_hash(i, h) for i in all_nodes}
            if len(hashes) != 1:
                raise Failed(f"app hashes differ at {h} after rejoin")
            log(f"STEP node0 rejoined | all at h {h} app_hash {hashes.pop()}")

    def validate(self, new, exported, state):
        r = subprocess.run([str(new), "genesis", "validate-genesis", str(exported), "--home", str(self.home(0))],
                           capture_output=True, text=True, env=env())
        if r.returncode == 0:
            log("validate-genesis ok")
            return
        if LOCALHOST_ERR not in r.stdout + r.stderr:
            raise Failed(f"validate-genesis: {(r.stdout + r.stderr)[-1500:]}")
        stripped = exported.with_name("export-no-localhost.json")
        stripped.write_text(json.dumps(strip_localhost(state)))
        self.cli(new, 0, "genesis", "validate-genesis", str(stripped))
        log("validate-genesis ok without IBC connection-localhost (fails the same way on a base-only chain)")


def parse(argv=None) -> tuple[Plan, argparse.Namespace]:
    ap = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    ap.add_argument("--base-ref", required=True, help="ref the chain starts on")
    ap.add_argument("--new-ref", required=True, help="ref the chain upgrades to")
    ap.add_argument("--validators", type=int, default=4)
    ap.add_argument("--upgrade", default="rome-2a", help="upgrade plan name")
    ap.add_argument("--upgrade-delay", type=int, default=25, help="blocks from proposal to upgrade")
    ap.add_argument("--db-backend", default="pebbledb", choices=["pebbledb", "goleveldb"])
    ap.add_argument("--workdir", type=pathlib.Path,
                    default=pathlib.Path(tempfile.gettempdir()) / "rehearse-upgrade")
    ap.add_argument("--build-prefix", default="", help="command to wrap go build in, e.g. a slot runner")
    ap.add_argument("--wasmvm-lib", type=pathlib.Path, help="libwasmvm .so to copy into both trees")
    ap.add_argument("--rebuild", action="store_true", help="rebuild binaries that exist for a commit")
    ap.add_argument("--keep", action="store_true", help="keep trees, node homes and export after the run")
    ap.add_argument("--run", action="store_true", help="execute; without it, print the plan")
    a = ap.parse_args(argv)
    if a.validators < 1:
        ap.error("--validators must be at least 1")
    if a.upgrade_delay < 15:
        ap.error("--upgrade-delay must leave time for a 15s vote (at least 15)")
    if a.wasmvm_lib and not a.wasmvm_lib.is_file():
        ap.error(f"--wasmvm-lib {a.wasmvm_lib} is not a file")
    plan = Plan(a.base_ref, a.new_ref, a.validators, a.upgrade, a.workdir.resolve(),
                shlex.split(os.path.expanduser(a.build_prefix)), a.wasmvm_lib, a.db_backend, a.upgrade_delay)
    return plan, a


def main(argv=None) -> int:
    plan, a = parse(argv)
    commits = {side: sh(["git", "-C", REPO, "rev-parse", "--short", ref]).strip()
               for side, ref in (("base", plan.base_ref), ("new", plan.new_ref))}
    retired = retired_stores(sh(["git", "-C", REPO, "show", f"{plan.new_ref}:{RETIREMENT}"]))
    for line in plan.describe(commits) + [f"retires {retired}"]:
        log(line)
    if not a.run:
        log("plan only; pass --run to execute")
        return 0
    plan.workdir.mkdir(parents=True, exist_ok=True)
    r = Rehearsal(plan)
    try:
        base_src = r.tree(plan.base_ref, "base", register=False)
        new_src = r.tree(plan.new_ref, "new", register=True)
        base, new = plan.binary("base", commits["base"]), plan.binary("new", commits["new"])
        r.build(base_src, base, a.rebuild)
        r.build(new_src, new, a.rebuild)
        r.run(base, new, retired)
        log("RESULT: PASS")
        return 0
    except Failed as e:
        log("RESULT: FAIL:", e)
        return 1
    finally:
        r.stop_all()
        if not a.keep:
            for p in [*plan.workdir.glob("src-*"), *plan.workdir.glob("node[0-9]*")]:
                if p.is_dir():
                    shutil.rmtree(p, ignore_errors=True)
            for p in plan.workdir.glob("export*.json"):
                p.unlink()


if __name__ == "__main__":
    sys.exit(main())
