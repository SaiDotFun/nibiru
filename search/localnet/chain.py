"""Accounts, signatures and transactions for a Nibiru localnet.

Accounts come from the mnemonic that `x/cli/localnet.sh` publishes. Nothing here
reads a keyring, a home directory or an environment variable, and `Localnet`
refuses every chain that is not a localnet on this machine.
"""

import base64
import hashlib
import hmac
import json
import re
import urllib.parse
import urllib.request

# The validator of every localnet that x/cli/localnet.sh creates.
MNEMONIC = (
    "guard cream sadness conduct invite crumble clock pudding hole grit liar hotel "
    "maid produce squeeze return argue turtle know drive eight casino maze host"
)
VALIDATOR = "nibi1zaavvzxez0elundtn32qnk9lkm8kmcsz44g7xl"

# secp256k1

P = 2**256 - 2**32 - 977
N = 0xFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFEBAAEDCE6AF48A03BBFD25E8CD0364141
G = (
    0x79BE667EF9DCBBAC55A06295CE870B07029BFCDB2DCE28D959F2815B16F81798,
    0x483ADA7726A3C4655DA4FBFC0E1108A8FD17B448A68554199C47D08FFB10D4B8,
)


def add(a, b):
    if a is None or b is None:
        return a or b
    if a[0] == b[0]:
        if (a[1] + b[1]) % P == 0:
            return None
        slope = 3 * a[0] * a[0] * pow(2 * a[1], -1, P)
    else:
        slope = (b[1] - a[1]) * pow(b[0] - a[0], -1, P)
    x = (slope * slope - a[0] - b[0]) % P
    return x, (slope * (a[0] - x) - a[1]) % P


def multiply(point, k):
    total = None
    while k:
        if k & 1:
            total = add(total, point)
        point = add(point, point)
        k >>= 1
    return total


def sign(key: int, digest: bytes) -> tuple[int, int, int]:
    """ECDSA with the nonce of RFC 6979. Returns r, s and the recovery bit."""
    secret = key.to_bytes(32, "big")
    z = int.from_bytes(digest, "big")
    seed = secret + (z % N).to_bytes(32, "big")
    v, k = b"\1" * 32, b"\0" * 32

    def mac(data):
        return hmac.digest(k, data, "sha256")

    for step in (b"\0", b"\1"):
        k = mac(v + step + seed)
        v = mac(v)
    while True:
        v = mac(v)
        nonce = int.from_bytes(v, "big")
        if 0 < nonce < N:
            x, y = multiply(G, nonce)
            r = x % N
            s = pow(nonce, -1, N) * (z + r * key) % N
            if r and s:
                odd = y & 1
                return (r, s, odd) if s <= N // 2 else (r, N - s, odd ^ 1)
        k = mac(v + b"\0")
        v = mac(v)


def public_key(key: int) -> bytes:
    x, y = multiply(G, key)
    return bytes([2 + (y & 1)]) + x.to_bytes(32, "big")


def derive(mnemonic: str, path: str) -> int:
    """BIP-39 and BIP-32: the private key at a path such as 44'/60'/0'/0/3."""
    seed = hashlib.pbkdf2_hmac("sha512", mnemonic.encode(), b"mnemonic", 2048)
    node = hmac.digest(b"Bitcoin seed", seed, "sha512")
    for part in path.split("/"):
        key, code = int.from_bytes(node[:32], "big"), node[32:]
        index = int(part.rstrip("'"))
        if part.endswith("'"):
            index += 2**31
            data = b"\0" + node[:32]
        else:
            data = public_key(key)
        node = hmac.digest(code, data + index.to_bytes(4, "big"), "sha512")
        child = (int.from_bytes(node[:32], "big") + key) % N
        node = child.to_bytes(32, "big") + node[32:]
    return int.from_bytes(node[:32], "big")


# Hashes and encodings


def keccak(data: bytes) -> bytes:
    """Keccak-256 with the original padding, which hashlib does not offer."""
    mask = 2**64 - 1

    def rotate(x, n):
        return (x << n | x >> (64 - n)) & mask if n else x

    rate = 136
    padded = bytearray(data + b"\1" + b"\0" * (-(len(data) + 1) % rate))
    padded[-1] |= 0x80
    a = [[0] * 5 for _ in range(5)]
    for start in range(0, len(padded), rate):
        for i in range(rate // 8):
            word = padded[start + 8 * i : start + 8 * i + 8]
            a[i % 5][i // 5] ^= int.from_bytes(word, "little")
        lfsr = 1
        for _ in range(24):
            c = [a[x][0] ^ a[x][1] ^ a[x][2] ^ a[x][3] ^ a[x][4] for x in range(5)]
            d = [c[x - 1] ^ rotate(c[(x + 1) % 5], 1) for x in range(5)]
            a = [[word ^ d[x] for word in a[x]] for x in range(5)]
            x, y, current = 1, 0, a[1][0]
            for t in range(24):
                x, y = y, (2 * x + 3 * y) % 5
                turn = (t + 1) * (t + 2) // 2 % 64
                current, a[x][y] = a[x][y], rotate(current, turn)
            for y in range(5):
                row = [a[x][y] for x in range(5)]
                for x in range(5):
                    a[x][y] = row[x] ^ (~row[(x + 1) % 5] & row[(x + 2) % 5])
            for j in range(7):
                if lfsr & 1:
                    a[0][0] ^= 1 << ((1 << j) - 1)
                lfsr = lfsr << 1 ^ (0x171 if lfsr & 0x80 else 0)
    return b"".join(a[i % 5][i // 5].to_bytes(8, "little") for i in range(4))


def bech32(data: bytes, prefix: str = "nibi") -> str:
    letters = "qpzry9x8gf2tvdw0s3jn54khce6mua7l"
    bits = int.from_bytes(data, "big") << (-8 * len(data) % 5)
    count = (8 * len(data) + 4) // 5
    words = [bits >> 5 * (count - 1 - i) & 31 for i in range(count)]
    expanded = [ord(c) >> 5 for c in prefix] + [0] + [ord(c) & 31 for c in prefix]
    check = 1
    for word in expanded + words + [0] * 6:
        top = check >> 25
        check = (check & 0x1FFFFFF) << 5 ^ word
        for i, generator in enumerate(
            (0x3B6A57B2, 0x26508E6D, 0x1EA119FA, 0x3D4233DD, 0x2A1462B3)
        ):
            if top >> i & 1:
                check ^= generator
    check ^= 1
    words += [check >> 5 * (5 - i) & 31 for i in range(6)]
    return prefix + "1" + "".join(letters[word] for word in words)


def rlp(item) -> bytes:
    if isinstance(item, int):
        item = item.to_bytes((item.bit_length() + 7) // 8, "big")
    if isinstance(item, bytes):
        if len(item) == 1 and item[0] < 0x80:
            return item
        base = 0x80
    else:
        item, base = b"".join(map(rlp, item)), 0xC0
    if len(item) < 56:
        return bytes([base + len(item)]) + item
    size = len(item).to_bytes((len(item).bit_length() + 7) // 8, "big")
    return bytes([base + 55 + len(size)]) + size + item


def varint(n: int) -> bytes:
    out = bytearray()
    while n > 127:
        out.append(n & 127 | 128)
        n >>= 7
    return bytes(out + bytes([n]))


def proto(*fields) -> bytes:
    """Encodes (number, value) pairs. Zero and empty values are left out."""
    out = b""
    for number, value in fields:
        if isinstance(value, int):
            if value:
                out += varint(number << 3) + varint(value)
            continue
        if isinstance(value, str):
            value = value.encode()
        if value:
            out += varint(number << 3 | 2) + varint(len(value)) + value
    return out


def parse_proto(data: bytes) -> dict:
    """The last value of each field of a message without fixed-size fields."""
    at, fields = 0, {}

    def number():
        nonlocal at
        n = shift = 0
        while True:
            byte = data[at]
            at += 1
            n |= (byte & 127) << shift
            shift += 7
            if byte < 128:
                return n

    while at < len(data):
        tag = number()
        value = number()
        if tag & 7 == 2:
            value, at = data[at : at + value], at + value
        elif tag & 7:
            raise ValueError(f"unexpected wire type {tag & 7}")
        fields[tag >> 3] = value
    return fields


def message(type_url: str, *fields) -> bytes:
    return proto((1, type_url), (2, proto(*fields)))


def coin(amount: int, denom: str = "unibi") -> bytes:
    return proto((1, denom), (2, str(amount)))


# Accounts


class Account:
    """One signer. `sequence` counts what was sent, for both address forms."""

    def __init__(self, path: str, ethereum: bool = True):
        self.key = derive(MNEMONIC, path)
        self.public = public_key(self.key)
        self.ethereum = ethereum
        if ethereum:
            x, y = multiply(G, self.key)
            raw = keccak(x.to_bytes(32, "big") + y.to_bytes(32, "big"))[12:]
            self.hex, self.address = "0x" + raw.hex(), bech32(raw)
        else:
            digest = hashlib.sha256(self.public).digest()
            raw = hashlib.new("ripemd160", digest).digest()
            self.hex, self.address = None, bech32(raw)
        self.number = self.sequence = 0

    def cosmos_tx(self, chain_id: str, messages: list[bytes], gas: int) -> bytes:
        kind = "/ethermint.crypto.v1.ethsecp256k1.PubKey"
        if not self.ethereum:
            kind = "/cosmos.crypto.secp256k1.PubKey"
        body = b"".join(proto((1, m)) for m in messages)
        single = proto((1, proto((1, 1))))  # SIGN_MODE_DIRECT
        signer = proto((1, message(kind, (1, self.public))), (2, single), (3, self.sequence))
        fee = proto((1, coin(gas)), (2, gas))
        auth = proto((1, signer), (2, fee))
        document = proto((1, body), (2, auth), (3, chain_id), (4, self.number))
        digest = keccak(document) if self.ethereum else hashlib.sha256(document).digest()
        r, s, _ = sign(self.key, digest)
        signature = r.to_bytes(32, "big") + s.to_bytes(32, "big")
        self.sequence += 1
        return proto((1, body), (2, auth), (3, signature))

    def ethereum_tx(
        self, chain_id: int, to: str, data: bytes, gas: int, price: int, value: int = 0,
        dynamic: bool = False,
    ) -> bytes:
        """A legacy or a dynamic fee transaction. An empty `to` creates a contract."""
        target = bytes.fromhex(to.removeprefix("0x"))
        nonce = self.sequence
        self.sequence += 1
        if dynamic:
            fields = [chain_id, nonce, price, price, gas, target, value, data, []]
            r, s, odd = sign(self.key, keccak(b"\2" + rlp(fields)))
            return b"\2" + rlp(fields + [odd, r, s])
        fields = [nonce, price, gas, target, value, data]
        r, s, odd = sign(self.key, keccak(rlp(fields + [chain_id, 0, 0])))
        return rlp(fields + [chain_id * 2 + 35 + odd, r, s])


def contract_address(sender: str, nonce: int) -> str:
    return "0x" + keccak(rlp([bytes.fromhex(sender[2:]), nonce]))[12:].hex()


# The node


class NotLocalnet(Exception):
    pass


def loopback(url: str) -> str:
    """Returns the URL if it names this machine."""
    parts = urllib.parse.urlsplit(url)
    if parts.scheme != "http" or parts.hostname not in ("127.0.0.1", "::1", "localhost"):
        raise NotLocalnet(f"{url} is not an http URL of this machine")
    return url.rstrip("/")


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args):
        raise NotLocalnet("the node answered with a redirect")


# No proxy from the environment, and no redirect to another host.
OPENER = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect)


def call(url: str, method: str, params, timeout: float = 30) -> dict:
    """Sends one JSON-RPC call and returns the whole answer."""
    body = json.dumps({"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
    request = urllib.request.Request(
        loopback(url), body.encode(), {"Content-Type": "application/json"}
    )
    try:
        with OPENER.open(request, timeout=timeout) as reply:
            return json.load(reply)
    except urllib.error.HTTPError as e:
        return json.load(e)


class Localnet:
    """The two endpoints of a localnet node on this machine."""

    def __init__(self, rpc: str, evm: str):
        self.rpc_url, self.evm_url = loopback(rpc), loopback(evm)
        self.chain_id = self.rpc("status")["node_info"]["network"]
        found = re.fullmatch(r"nibiru-localnet-([0-3])", self.chain_id)
        if not found:
            raise NotLocalnet(f"chain {self.chain_id} is not a localnet")
        self.evm_chain_id = int(self.evm("eth_chainId"), 16)
        # knownEthChainIDMap in app/appconst/appconst.go
        if self.evm_chain_id != 6930 + int(found[1]):
            raise NotLocalnet(f"EVM chain {self.evm_chain_id} is not that of {self.chain_id}")

    def rpc(self, method: str, **params):
        return self._result(call(self.rpc_url, method, params), method)

    def evm(self, method: str, *params):
        return self._result(call(self.evm_url, method, list(params)), method)

    @staticmethod
    def _result(answer: dict, method: str):
        if answer.get("error"):
            raise RuntimeError(f"{method}: {answer['error']}")
        return answer["result"]

    def height(self) -> int:
        return int(self.rpc("status")["sync_info"]["latest_block_height"])

    def load_sequence(self, account: Account) -> None:
        data = proto((1, account.address)).hex()
        path = "/cosmos.auth.v1beta1.Query/Account"
        reply = self.rpc("abci_query", path=path, data=data)["response"]
        if reply["code"]:
            raise RuntimeError(f"account {account.address}: {reply['log']}")
        found = parse_proto(parse_proto(base64.b64decode(reply["value"]))[1])
        fields = parse_proto(found[2])
        if b"EthAccount" in found[1]:
            fields = parse_proto(fields[1])
        account.number, account.sequence = fields.get(3, 0), fields.get(4, 0)

    def send(self, account: Account, messages: list[bytes], gas: int) -> str:
        """Returns the hash once the transaction is in the mempool."""
        raw = account.cosmos_tx(self.chain_id, messages, gas)
        reply = self.rpc("broadcast_tx_sync", tx=base64.b64encode(raw).decode())
        if reply["code"]:
            raise RuntimeError(f"transaction refused: {reply['log']}")
        return reply["hash"]

    def send_evm(self, account: Account, to: str, data: bytes = b"", **options) -> str:
        raw = account.ethereum_tx(self.evm_chain_id, to, data, **options)
        return self.evm("eth_sendRawTransaction", "0x" + raw.hex())
