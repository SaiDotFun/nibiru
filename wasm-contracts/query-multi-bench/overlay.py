"""Create Go overlays for the serial raw balance replay. Run from the repo root."""

import json
import sys
from pathlib import Path

out = Path(sys.argv[1]).resolve()
out.mkdir(parents=True, exist_ok=True)
files: dict[str, str] = {}


def edit(name: str, edits: dict[str, str]) -> None:
    path = Path(name).resolve()
    text = path.read_text()
    for before, after in edits.items():
        assert text.count(before) == 1, (path, before)
        text = text.replace(before, after)
    target = out / path.name
    target.write_text(text)
    files[str(path)] = str(target)


keeper = "x/wasm/keeper/"
edit(
    keeper + "query_multi.go",
    {
        "// Discard each item's writes and events while sharing the outer gas meter.\n\t\t\tchild, _ := ctx.CacheContext()": """
    if queries[i].Path != "/cosmos.bank.v1beta1.Query/Balance" { panic("only Balance may share state") }
    child := ctx""",
    },
)
replay = {"const sharedBankOverlay = false": "const sharedBankOverlay = true"}
if "--diag" in sys.argv:
    edit(
        "lib/wasmvm/wvm/queries.go",
        {
            "type QueryResponse queryResponseImpl": """type QueryResponse queryResponseImpl
        var Calls, RequestBytes, ResponseBytes, Views uint64""",
        },
    )
    edit(
        "lib/wasmvm/internal/api/callbacks.go",
        {
            "bz, err := json.Marshal(res)": """bz, err := json.Marshal(res)
        wvm.Calls++
        wvm.RequestBytes += uint64(len(req))
        wvm.ResponseBytes += uint64(len(bz))""",
        },
    )
    edit(
        keeper + "query_plugins.go",
        {
            "subCtx, _ := q.Ctx.WithGasMeter": "wvm.Views++\n subCtx, _ := q.Ctx.WithGasMeter"
        },
    )
    edit(
        "x/bank/keeper/view.go",
        {
            "func (k BaseViewKeeper) GetBalance(": "var BenchReads uint64\nfunc (k BaseViewKeeper) GetBalance(",
            "bz := accountStore.Get([]byte(denom))": "BenchReads++\n bz := accountStore.Get([]byte(denom))",
        },
    )
    replay.update(
        {
            '"encoding/base64"': '''"encoding/base64"
        "github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"
        bankkeeper "github.com/NibiruChain/nibiru/v2/x/bank/keeper"''',
            "start := time.Now()": """wvm.Calls,wvm.RequestBytes,wvm.ResponseBytes,wvm.Views,bankkeeper.BenchReads=0,0,0,0,0
        start := time.Now()""",
            "sample.Gas =": """sample.Views=wvm.Views
        sample.Stats.Calls+=wvm.Calls
        sample.Stats.RequestBytes+=wvm.RequestBytes
        sample.Stats.ResponseBytes+=wvm.ResponseBytes
        sample.Stats.Reads+=bankkeeper.BenchReads
        if mode=="go_keys" {sample.Stats.Reads=uint64(len(values))}
        sample.Gas =""",
            'diag := os.Getenv("QUERY_MULTI_ALLOC") != ""': "diag := true",
        }
    )
edit(keeper + "raw_replay_test.go", replay)
(out / "overlay.json").write_text(json.dumps({"Replace": files}))
