"""Known values for the encodings, and the checks that keep this on a localnet."""

import http.server
import json
import threading
import unittest

import chain


class Encodings(unittest.TestCase):
    def test_accounts(self):
        validator = chain.Account("44'/118'/0'/0/0", ethereum=False)
        self.assertEqual(validator.address, chain.VALIDATOR)
        # The address of private key 0x46...46, from EIP-155.
        x, y = chain.multiply(chain.G, int("46" * 32, 16))
        raw = chain.keccak(x.to_bytes(32, "big") + y.to_bytes(32, "big"))
        self.assertEqual(raw[12:].hex(), "9d8a62f656a8d1615c1294fd71e9cfb3e4855a4f")

    def test_keccak(self):
        self.assertEqual(
            chain.keccak(b"").hex(),
            "c5d2460186f7233c927e7db2dcc703c0e500b653ca82273b7bfad8045d85a470",
        )
        topic = chain.keccak(b"Transfer(address,address,uint256)").hex()
        self.assertEqual(
            topic, "ddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef"
        )
        # Lengths around one block of 136 bytes.
        self.assertEqual(len({chain.keccak(b"a" * n) for n in range(130, 280)}), 150)

    def test_ethereum_transaction_of_eip_155(self):
        account = chain.Account("44'/60'/0'/0/0")
        account.key, account.sequence = int("46" * 32, 16), 9
        raw = account.ethereum_tx(1, "0x" + "35" * 20, b"", 21000, 20 * 10**9, 10**18)
        self.assertEqual(
            raw.hex(),
            "f86c098504a817c800825208943535353535353535353535353535353535353535880de0"
            "b6b3a76400008025a028ef61340bd939bc2195fe537567866003e1a15d3c71ff63e15906"
            "20aa636276a067cbe9d8997f761aecb703304b3800ccf555c9f3dc64214b297fb1966a3b"
            "6d83",
        )
        self.assertEqual(account.sequence, 10)

    def test_proto_round_trip(self):
        data = chain.proto((1, "a"), (3, 300), (4, 0), (5, b"\1\2"))
        self.assertEqual(chain.parse_proto(data), {1: b"a", 3: 300, 5: b"\1\2"})


class Node(http.server.BaseHTTPRequestHandler):
    """Answers as a node of `chain` with EVM chain ID `evm`."""

    chain, evm = "", 0

    def do_POST(self):
        request = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        result = {"node_info": {"network": self.chain}}
        if request["method"] == "eth_chainId":
            result = hex(self.evm)
        body = json.dumps({"result": result}).encode()
        self.send_response(200)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *_):
        pass


class OnlyLocalnets(unittest.TestCase):
    def connect(self, network, evm):
        handler = type("Handler", (Node,), {"chain": network, "evm": evm})
        with http.server.HTTPServer(("127.0.0.1", 0), handler) as server:
            threading.Thread(target=server.serve_forever, daemon=True).start()
            url = f"http://127.0.0.1:{server.server_port}"
            try:
                return chain.Localnet(url, url)
            finally:
                server.shutdown()

    def test_other_chains_are_refused(self):
        self.assertEqual(self.connect("nibiru-localnet-1", 6931).evm_chain_id, 6931)
        for network, evm in [
            ("cataclysm-1", 6900),
            ("nibiru-testnet-2", 6911),
            ("nibiru-devnet-1", 6920),
            ("nibiru-localnet-0", 6900),
            ("nibiru-localnet-0", 6931),
            ("nibiru-localnet-0-x", 6930),
            ("", 6930),
        ]:
            with self.assertRaises(chain.NotLocalnet, msg=network):
                self.connect(network, evm)

    def test_other_machines_are_refused(self):
        for url in [
            "https://rpc.nibiru.fi",
            "http://rpc.nibiru.fi",
            "http://10.0.0.1:26657",
            "http://127.0.0.1.example.com",
            "http://127.0.0.1@example.com",
            "https://127.0.0.1",
        ]:
            with self.assertRaises(chain.NotLocalnet, msg=url):
                chain.loopback(url)


if __name__ == "__main__":
    unittest.main()
