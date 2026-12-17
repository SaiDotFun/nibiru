import base64
import hashlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import importlib.util
import json
from pathlib import Path
from threading import Thread
from urllib.parse import parse_qs, urlsplit

import pytest


spec = importlib.util.spec_from_file_location("fetch_mainnet_wasm", Path(__file__).with_name("fetch-mainnet-wasm.py"))
fetch_mainnet_wasm = importlib.util.module_from_spec(spec)
spec.loader.exec_module(fetch_mainnet_wasm)
FIXTURES = Path(__file__).resolve().parents[2] / "lib/wasmvm/testdata"


@pytest.mark.parametrize("corrupt", [False, True])
def test_fetches_paginated_code_and_checks_bytes(tmp_path, corrupt):
    codes = {1: (FIXTURES / "hackatom.wasm").read_bytes(), 2: (FIXTURES / "queue.wasm").read_bytes()}
    infos = {
        code_id: {"code_id": str(code_id), "data_hash": hashlib.sha256(wasm).hexdigest().upper()}
        for code_id, wasm in codes.items()
    }

    class LCDHandler(BaseHTTPRequestHandler):
        def do_GET(self):
            url = urlsplit(self.path)
            if url.path == "/code":
                second = parse_qs(url.query).get("pagination.key") == ["AAE="]
                payload = {"code_infos": [infos[2 if second else 1]],
                           "pagination": {"next_key": None if second else "AAE="}}
            else:
                code_id = int(url.path.removeprefix("/code/"))
                wasm = codes[1] if corrupt and code_id == 2 else codes[code_id]
                payload = {"code_info": infos[code_id], "data": base64.b64encode(wasm).decode()}
            self.send_response(200)
            self.end_headers()
            self.wfile.write(json.dumps(payload).encode())

    with ThreadingHTTPServer(("127.0.0.1", 0), LCDHandler) as server:
        thread = Thread(target=server.serve_forever)
        thread.start()
        try:
            endpoint = f"http://127.0.0.1:{server.server_port}/code"
            if corrupt:
                with pytest.raises(ValueError, match="Code 2 disagrees"):
                    fetch_mainnet_wasm.download(endpoint, tmp_path)
                assert not (tmp_path / "inventory.json").exists()
                assert not (tmp_path / "2.wasm").exists()
            else:
                rows = fetch_mainnet_wasm.download(endpoint, tmp_path)
                assert rows == json.loads((tmp_path / "inventory.json").read_text())
                assert [row["code_id"] for row in rows] == [1, 2]
                for row in rows:
                    wasm = codes[row["code_id"]]
                    assert row["wasm_bytes"] == len(wasm)
                    assert wasm == (tmp_path / f"{row['code_id']}.wasm").read_bytes()
        finally:
            server.shutdown()
            thread.join()
