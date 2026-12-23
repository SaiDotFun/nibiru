#!/usr/bin/env python3
"""Tests for the pure parts of rehearse_upgrade.py; no builds, nodes or network."""
import io
import pathlib
import sys
import unittest
from contextlib import redirect_stdout
from unittest.mock import patch

sys.dont_write_bytecode = True
sys.path.insert(0, str(pathlib.Path(__file__).resolve().parent))
import rehearse_upgrade as ru  # noqa: E402

ALL_UPGRADES = """package upgrades

var AllUpgrades = []Upgrade{
\tUpgrade1_0_0,
\tNewVanillaUpgrade("v2.26.0"),
\tUpgradeMintWasm,
}

func other() {}
"""

RETIREMENT = """// RetiredStoreNames returns a new slice.
func (InertStoreRetirement) RetiredStoreNames() []string {
\treturn []string{"authz", "devgas", "feeibc", "feegrant"}
}
"""

CONFIG = """proxy_app = "tcp://127.0.0.1:26658"
db_backend = "pebbledb"

[rpc]
laddr = "tcp://127.0.0.1:26657"

[p2p]
laddr = "tcp://0.0.0.0:26656"
"""


class Ports(unittest.TestCase):
    def test_nodes_do_not_share_ports(self):
        used = [ru.port(i, k) for i in range(8) for k in ("p2p", "rpc", "abci", "grpc")]
        self.assertEqual(len(used), len(set(used)))
        self.assertEqual(ru.port(0, "rpc"), 37057)
        self.assertEqual(ru.port(2, "p2p"), 37256)

    def test_peers_skip_self(self):
        ids = ["a" * 40, "b" * 40, "c" * 40]
        self.assertEqual(ru.peers(ids, 1), f"{'a' * 40}@127.0.0.1:37056,{'c' * 40}@127.0.0.1:37256")


class Toml(unittest.TestCase):
    def test_sets_key_in_its_section_only(self):
        out = ru.toml_set(CONFIG, "rpc", "laddr", '"tcp://127.0.0.1:37057"')
        self.assertIn('[rpc]\nladdr = "tcp://127.0.0.1:37057"', out)
        self.assertIn('[p2p]\nladdr = "tcp://0.0.0.0:26656"', out)

    def test_top_level(self):
        out = ru.toml_set(CONFIG, "", "db_backend", '"goleveldb"')
        self.assertIn('db_backend = "goleveldb"', out)

    def test_missing_key_raises(self):
        with self.assertRaises(KeyError):
            ru.toml_set(CONFIG, "rpc", "nope", "1")
        with self.assertRaises(KeyError):
            ru.toml_set(CONFIG, "p2p", "proxy_app", '""')


class Upgrades(unittest.TestCase):
    def test_register_appends_to_list(self):
        out = ru.register_upgrade(ALL_UPGRADES, "rome-2a")
        self.assertIn('\tUpgradeMintWasm,\n\tInertStoreRetirement{}.Upgrade("rome-2a"),\n}', out)
        self.assertTrue(out.endswith("func other() {}\n"))

    def test_register_keeps_existing_name(self):
        once = ru.register_upgrade(ALL_UPGRADES, "rome-2a")
        self.assertEqual(ru.register_upgrade(once, "rome-2a"), once)
        self.assertEqual(ru.register_upgrade(ALL_UPGRADES, "v2.26.0"), ALL_UPGRADES)

    def test_register_without_list_raises(self):
        with self.assertRaises(ValueError):
            ru.register_upgrade("package upgrades\n", "x")

    def test_retired_stores(self):
        self.assertEqual(ru.retired_stores(RETIREMENT), ["authz", "devgas", "feeibc", "feegrant"])
        with self.assertRaises(ValueError):
            ru.retired_stores("package upgrades\n")


class Genesis(unittest.TestCase):
    def test_proposal(self):
        p = ru.proposal("nibi1gov", "rome-2a", 32)
        self.assertEqual(p["messages"][0]["plan"], {"name": "rome-2a", "height": "32", "info": ""})
        self.assertEqual(p["messages"][0]["authority"], "nibi1gov")

    def test_fast_gov(self):
        g = {"app_state": {"gov": {"params": {"voting_period": "48h", "min_deposit": []}},
                           "sudo": {"sudoers": {"root": ""}}}}
        out = ru.fast_gov(g, "nibi1root")["app_state"]
        self.assertEqual(out["gov"]["params"]["voting_period"], "15s")
        self.assertNotIn("expedited_voting_period", out["gov"]["params"])
        self.assertEqual(out["sudo"]["sudoers"]["root"], "nibi1root")

    def test_strip_localhost_keeps_other_connections(self):
        state = {"app_state": {"ibc": {"connection_genesis": {"connections": [
            {"id": "connection-localhost"}, {"id": "connection-0"}]}}}}
        conns = ru.strip_localhost(state)["app_state"]["ibc"]["connection_genesis"]["connections"]
        self.assertEqual(conns, [{"id": "connection-0"}])

    def test_export_errors(self):
        state = {"app_state": {"bank": {}, "feegrant": {}, "wasm": {}}}
        self.assertEqual(ru.export_errors(state, ["authz", "feegrant"]), ["export still has feegrant"])
        self.assertEqual(ru.export_errors({"app_state": {"bank": {}}}, ["authz"]), [])


class Layout(unittest.TestCase):
    def test_retired_absent_and_kept_mounted_pass(self):
        status = {(0, "authz"): "absent", (0, "bank"): "mounted", (1, "authz"): "absent"}
        self.assertEqual(ru.layout_errors(status, ["authz"]), [])

    def test_flags_both_directions_and_errors(self):
        status = {(0, "authz"): "mounted", (1, "bank"): "absent", (2, "wasm"): "error timeout"}
        self.assertEqual(ru.layout_errors(status, ["authz"]),
                         ["node0 authz: mounted", "node1 bank: absent", "node2 wasm: error timeout"])


class Cli(unittest.TestCase):
    def test_plan_build_commands(self):
        plan, _ = ru.parse(["--base-ref", "a", "--new-ref", "b", "--build-prefix", "slot.py",
                            "--workdir", "/w/r"])
        self.assertEqual(plan.build_argv(pathlib.Path("/w/r/nibid-new-abc")),
                         ["slot.py", "go", "build", "-mod=readonly", "-tags", "pebbledb",
                          "-o", "/w/r/nibid-new-abc", "./x/cli"])
        plan, _ = ru.parse(["--base-ref", "a", "--new-ref", "b", "--db-backend", "goleveldb"])
        self.assertNotIn("-tags", plan.build_argv(pathlib.Path("x")))

    def test_rejects_bad_flags(self):
        for argv in (["--validators", "0"], ["--upgrade-delay", "5"], ["--wasmvm-lib", "/nonexistent"]):
            with self.assertRaises(SystemExit), redirect_stdout(io.StringIO()), \
                    patch("sys.stderr", io.StringIO()):
                ru.parse(["--base-ref", "a", "--new-ref", "b", *argv])

    def test_dry_run_builds_and_starts_nothing(self):
        calls = []

        def fake_sh(argv, cwd=None, check=True):
            calls.append([str(a) for a in argv])
            return RETIREMENT if argv[3] == "show" else "abc1234\n"

        out = io.StringIO()
        with patch.object(ru, "sh", fake_sh), patch.object(ru, "Rehearsal") as reh, redirect_stdout(out):
            self.assertEqual(ru.main(["--base-ref", "a", "--new-ref", "b", "--validators", "2"]), 0)
        reh.assert_not_called()
        self.assertEqual([c[3] for c in calls], ["rev-parse", "rev-parse", "show"])
        self.assertIn("node1: rpc 37157", out.getvalue())
        self.assertIn("plan only; pass --run to execute", out.getvalue())


if __name__ == "__main__":
    unittest.main()
