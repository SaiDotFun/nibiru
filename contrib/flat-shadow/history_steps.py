"""Historical queries for the localnet that moves from IAVL to the flat store.

    history = History(net, check, bank_addr, eth_addr, contract)
    history.served(range(top - 10, top))  # on IAVL: remembers the answers
    history.refused([H - 10, H - 1], H)   # on flat, before the backfill
    history.future()                      # on flat
    history.served([H, H + 1])            # again after new blocks and each kill
    history.served(range(top - 10, top))  # on flat, after the backfill

Run `served` for the old heights again only when the backfill has finished.
"""
import json
import urllib.request

SUPPLY = "0x00" + b"unibi".hex()
WNIBI = "0x0CaCF669f8446BeCA826913a3c6B96aCD4b02a97"


class History:
    """net is a Localnet from localnet.py, and check its check function."""

    def __init__(self, net, check, bank_addr, eth_addr, contract=None, eth_url=None):
        self.net, self.check = net, check
        self.eth_url = eth_url or f"http://{net.host}:8545"
        self.known = {}  # height -> answers, from the first time it was asked
        self.eth_addr = eth_addr
        self.queries = {
            "balances": ("bank", "balances", bank_addr),
            "validators": ("staking", "validators"),
        }
        if contract:
            self.queries["count"] = (
                "wasm", "contract-state", "smart", contract, '{"count":{}}')

    def store(self, height):
        """The raw supply record. IAVL ignores the height of a subspace query,
        so ask for a key."""
        return self.net.rpc(
            f'abci_query?path="/store/bank/key"&data={SUPPLY}&height={height}')["response"]

    def eth(self, height):
        """The NIBI balance, and the WNIBI balance from a contract call."""
        call = {"to": WNIBI, "data": "0x70a08231" + self.eth_addr[2:].lower().zfill(64)}
        return {"eth": self.eth_rpc("eth_getBalance", self.eth_addr, hex(height)),
                "wnibi": self.eth_rpc("eth_call", call, hex(height))}

    def eth_rpc(self, method, *params):
        body = {"jsonrpc": "2.0", "id": 1, "method": method, "params": params}
        req = urllib.request.Request(self.eth_url, json.dumps(body).encode(),
                                     {"Content-Type": "application/json"})
        with urllib.request.urlopen(req, timeout=10) as r:
            return json.load(r)

    def answers(self, height):
        found = {}
        store = self.store(height)
        if store.get("code"):
            raise ValueError(f"store query: {store['log']}")
        found["supply"] = store["value"]
        for name, query in self.queries.items():
            found[name] = self.net.query(*query, "--height", str(height))
        for name, reply in self.eth(height).items():
            if "error" in reply:
                raise ValueError(f"{name}: {reply['error']}")
            found[name] = reply["result"]
        return found

    def served(self, heights):
        """Each height answers, and always the same as the first time."""
        for height in heights:
            try:
                now = self.answers(height)
            except Exception as e:
                self.check(False, f"historical queries at {height}: {e}")
                continue
            first = self.known.setdefault(height, now)
            changed = [name for name in now if now[name] != first[name]]
            self.check(not changed, f"historical queries at {height}"
                       + (f", changed: {', '.join(changed)}" if changed else ""))

    def refused(self, heights, oldest):
        """Each height gives the coverage error on every path, and no value."""
        for height in heights:
            want = ("height is outside retained history: "
                    f"height {height}, oldest {oldest}")
            replies = {}
            store = self.store(height)
            replies["store"] = store.get("log", "") if store.get("code") else store
            if store.get("value"):
                replies["store"] = store
            for name, query in self.queries.items():
                try:
                    replies[name] = self.net.query(*query, "--height", str(height))
                except Exception as e:
                    replies[name] = str(e)
            for name, reply in self.eth(height).items():
                replies[name] = reply.get("error", reply)
            wrong = {name: reply for name, reply in replies.items()
                     if want not in str(reply)}
            self.check(not wrong, f"height {height} is refused"
                       + (f", but got {str(wrong)[:600]}" if wrong else ""))

    def future(self):
        """A height that is not committed yet is refused. Only on flat: IAVL
        answers a store query for a missing height with code 0 and no value."""
        height = self.net.height() + 1000
        reply = self.store(height)
        self.check(reply.get("code") and not reply.get("value"),
                   f"future height {height} is refused")
