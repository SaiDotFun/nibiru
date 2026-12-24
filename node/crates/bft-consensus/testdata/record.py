#!/usr/bin/env python3
"""Record how the Go engine reacts to random inputs, for src/trace_test.rs.

record.py DIR [FIRST [COUNT [STEPS]]]    e.g. record.py testdata/traces 0 8 150
"""
import json, os, pathlib, subprocess, sys, tempfile

here = pathlib.Path(__file__).resolve().parent
repo = here.parents[3]
out = pathlib.Path(sys.argv[1]).resolve()
first, count, steps = (sys.argv[2:] + ["0", "8", "150"][len(sys.argv) - 2 :])[:3]
out.mkdir(parents=True, exist_ok=True)
with tempfile.NamedTemporaryFile("w", suffix=".json") as overlay:
    target = repo / "bft/consensus/rust_trace_test.go"
    json.dump({"Replace": {str(target): str(here / "trace_test.go")}}, overlay)
    overlay.flush()
    env = {**os.environ, "TRACE_DIR": str(out), "TRACE_FIRST": first, "TRACE_COUNT": count, "TRACE_STEPS": steps}
    command = ["go", "test", "-overlay", overlay.name, "-count=1", "-run", "TestRecordTraces", "-v", "./bft/consensus"]
    done = subprocess.run(command, cwd=repo, env=env, capture_output=True, text=True)
lines = [l for l in (done.stdout + done.stderr).splitlines() if l[1:2] != "["]
print("\n".join(l for l in lines if done.returncode or "traces," in l or "halt:" in l)[-6000:])
sys.exit(done.returncode)
