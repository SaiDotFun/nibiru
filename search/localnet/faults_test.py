"""The checks of faults.py that would hide a failure if they were wrong."""

import http.server
import json
import pathlib
import socket
import tempfile
import threading
import types
import unittest

import faults


class Checks(unittest.TestCase):
    def test_a_lost_height_is_found(self):
        self.assertEqual(faults.lost([(5, 9)], [(1, 12)]), [])
        self.assertEqual(faults.lost([(1, 3), (5, 9)], [(1, 3), (4, 9)]), [])
        self.assertEqual(faults.lost([(5, 9)], [(5, 8)]), [(5, 9)])
        self.assertEqual(faults.lost([(5, 9)], [(5, 6), (8, 9)]), [(5, 9)])
        self.assertEqual(faults.lost([(5, 9)], []), [(5, 9)])

    def test_halfway_needs_a_batch_and_a_missing_start(self):
        self.assertFalse(faults.halfway([]))
        self.assertFalse(faults.halfway([(1284, 1287)]))
        self.assertTrue(faults.halfway([(1024, 1290)]))
        with self.assertRaisesRegex(SystemExit, "complete"):
            faults.halfway([(1, 1290)])

    def ask(self, reply) -> faults.Asker:
        class Service(http.server.BaseHTTPRequestHandler):
            def do_POST(self):
                self.send_response(200)
                self.end_headers()
                self.wfile.write(json.dumps(reply).encode())

            def log_message(self, *args):
                pass

        server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Service)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        url = f"http://127.0.0.1:{server.server_port}"
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.replies = pathlib.Path(directory.name) / "replies.jsonl"
        asker = faults.Asker(url, [("tx_search", {}, {"total_count": "2"}, False)], self.replies)
        asker.start()
        while asker.counts.total() < 2:
            pass
        return asker

    def test_a_refusal_is_fine_and_a_wrong_answer_is_not(self):
        self.assertIn("tx_search right", self.ask({"result": {"total_count": "2"}}).finish())
        with self.assertRaisesRegex(RuntimeError, "wrong answers.*tx_search wrong"):
            self.ask({"result": {"total_count": "1"}}).finish()
        kept = json.loads(self.replies.read_text().splitlines()[0])
        self.assertEqual(kept[1:], ["wrong", "tx_search", {}, {"result": {"total_count": "1"}}])
        with self.assertRaisesRegex(RuntimeError, "answered no search"):
            self.ask({"error": {"data": "heights 1..=5 are not indexed"}}).finish()

    def test_replies_are_judged(self):
        def judge(reply, method="tx_search", answer=None, growing=False):
            return faults.judge((method, {}, answer or {"total_count": "2"}, growing), reply)

        self.assertEqual(judge({"error": {"message": "heights 1..=5 are not indexed"}}), "refused")
        # The transaction exists, so this is a wrong answer in the form of an error.
        self.assertEqual(judge({"error": {"data": "tx (AB) not found"}}, "tx", {"hash": "AB"}), "wrong")
        self.assertEqual(judge({"result": None}, "eth_getTransactionReceipt", {"status": "0x1"}), "wrong")
        self.assertEqual(judge({"result": []}, "eth_getLogs", [1]), "wrong")
        self.assertEqual(judge({"result": {"total_count": "3"}}), "wrong")
        self.assertEqual(judge({"result": {"total_count": "3"}}, growing=True), "right")
        self.assertEqual(judge({"result": {"total_count": "1"}}, growing=True), "wrong")
        self.assertEqual(judge({"result": [1]}, "eth_getLogs", [1, 2], growing=True), "wrong")

    def test_only_an_event_page_may_name_a_gap(self):
        def page(*pairs):
            return {"events": [], "coverage": [{"min_height": str(a), "max_height": str(b)} for a, b in pairs]}

        full = page((1, 9))
        self.assertTrue(faults.admits_gaps("event_search", page(), full))
        self.assertTrue(faults.admits_gaps("event_search", page((1, 3), (5, 9)), full))
        # It claims every height, so its missing events are a wrong answer.
        self.assertFalse(faults.admits_gaps("event_search", page((1, 9)), full))
        self.assertFalse(faults.admits_gaps("tx_search", {"txs": [], "total_count": "0"}, {}))

    def test_a_taken_port_ends_the_run(self):
        with socket.create_server(("127.0.0.1", 0)) as other:
            port = other.getsockname()[1]
            with self.assertRaisesRegex(SystemExit, f"port {port} is taken"):
                faults.require_free([port])
        faults.require_free([port])

    def test_the_copy_gets_its_own_ports(self):
        with tempfile.TemporaryDirectory() as directory:
            root = pathlib.Path(directory)
            config = root / "original/config"
            config.mkdir(parents=True)
            (config / "addrbook.json").write_text("{}")
            (config / "config.toml").write_text('laddr = "x"\npex = true\n')
            app = '[api]\nenable = true\naddress = "tcp://localhost:1317"\n[grpc]\naddress = "localhost:9090"\n'
            (config / "app.toml").write_text(app + 'metrics-address = "127.0.0.1:6065"\n')
            options = types.SimpleNamespace(
                nibiru=pathlib.Path("/bin/true"), work=root / "work", node_copy=root / "original", ports=29000
            )
            node = faults.Node(options)
            text = (node.home / "config/app.toml").read_text()
            self.assertIn('[api]\nenable = true\naddress = "tcp://127.0.0.1:29006"\n[grpc]\naddress = "localhost:9090"', text)
            self.assertIn('metrics-address = "127.0.0.1:29007"', text)
            self.assertIn("pex = false", (node.home / "config/config.toml").read_text())
            self.assertFalse((node.home / "config/addrbook.json").exists())
            self.assertEqual((config / "app.toml").read_text(), app + 'metrics-address = "127.0.0.1:6065"\n')


if __name__ == "__main__":
    unittest.main()
