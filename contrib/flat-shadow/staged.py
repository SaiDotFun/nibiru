"""Run one local validator through ordinary, direct and staged scheduled replay.

Build the predecessor with -tags "pebbledb nibiru_flat_staged".
"""
import argparse
import os
from pathlib import Path

import localnet4 as lab


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("predecessor", type=Path)
    parser.add_argument("control", type=Path)
    parser.add_argument("paired_flat", type=Path)
    parser.add_argument("home", type=Path)
    opts = parser.parse_args()
    opts.scheduled = "control"
    opts.backfill_modes = [""]
    opts.paired_flat = str(opts.paired_flat.resolve())
    os.umask(0o077)
    opts.home.mkdir()
    nets = lab.create(str(opts.predecessor.resolve()), str(opts.home.resolve()), first_ip=41, count=1)
    net, = nets
    try:
        net.start_node("--flat-shadow")
        net.wait(10)
        if "following the node" not in net.output():
            raise lab.Failed("shadow has not started following the validator")
        lab.upgrade(nets, str(opts.control.resolve()), opts, staged=True)
        net.stop()
    finally:
        lab.kill(nets)
    lab.finish()


if __name__ == "__main__":
    main()
