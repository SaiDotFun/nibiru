"""Regression cases for the four-validator upgrade checks."""

import hashlib
import unittest
from unittest.mock import Mock

import one_upgrade as upgrade


class UpgradeChecks(unittest.TestCase):
    def test_kill_during_copy(self):
        copy = "flat import phase=copy records=1 total=2\n"
        self.assertTrue(upgrade.interrupted_copy(copy))
        for later in ("phase=copy records=2 total=2", "phase=verify", upgrade.SWITCHED, "starting node with ABCI", upgrade.VOTED):
            self.assertFalse(upgrade.interrupted_copy(copy + later), later)

    def test_verification_before_vote(self):
        partial = "flat import phase=verify records=1 total=20\n"
        complete = "flat import phase=verify records=20 total=20\n"
        handoff = upgrade.SWITCHED + "\n"
        vote = upgrade.VOTED + "\n"
        self.assertFalse(upgrade.verified_handoff(partial + handoff + vote))
        self.assertFalse(upgrade.verified_handoff(complete + vote + handoff))
        self.assertFalse(upgrade.verified_handoff(complete + vote))
        self.assertTrue(upgrade.verified_handoff(partial + complete + handoff + vote))
        self.assertFalse(upgrade.verified_handoff(handoff + vote))
        self.assertTrue(upgrade.verified_handoff(handoff + vote, reuse=True))
        self.assertFalse(upgrade.verified_handoff(partial + handoff + vote, reuse=True))

    def test_missing_store(self):
        node = Mock(signer="node0")
        reply = {"code": 6, "log": "no such store: authz: unknown request"}
        node.rpc.return_value = {"response": reply}
        self.assertEqual(upgrade.ask(node, "authz", "00", 4), (6, None))
        with self.assertRaises(upgrade.lab.Failed):
            upgrade.ask(node, "feegrant", "00", 4)
        reply["log"] = "unknown height"
        with self.assertRaises(upgrade.lab.Failed):
            upgrade.ask(node, "authz", "00", 4)

    def test_bank_requires_success_and_data(self):
        node = Mock(signer="node0")
        for reply in ({"code": 1, "value": "AQ=="}, {"code": 0}, {"value": ""}):
            node.rpc.return_value = {"response": reply}
            with self.assertRaises(upgrade.lab.Failed):
                upgrade.bank_hash(node, 4)
        node.rpc.return_value = {"response": {"value": "AQ=="}}
        self.assertEqual(upgrade.bank_hash(node, 4), hashlib.sha256(b"\x01").hexdigest())
