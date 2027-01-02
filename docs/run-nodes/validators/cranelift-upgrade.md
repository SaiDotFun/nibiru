# v3.0.0 Upgrade

This is one upgrade from v2.25.0. The new binary compiles contracts with
Cranelift, moves application state to a new storage format, `flat.db`, and
retires 11 modules. They are `authz`, `devgas`, `feegrant`, `feeibc`,
`08-wasm`, `capability`, `ibc`, `interchainaccounts`, `transfer`, `crisis`
and `oracle`. Interchain accounts has two stores, so the upgrade detaches
12 stores in total. No new setting is required.

## Prepare the Release

1. Land the reviewed upgrade stack on main. Check that the candidate includes
   the compiler equivalence fixes and that the Rust and Go Cranelift checks pass
   on Linux x86_64 and aarch64.
2. Push node tag `v3.0.0` on that commit. The Release workflow compiles
   libwasmvm with feature `cranelift` from the tagged source and its Rust
   lockfile, then links a static PIE. It uses the Rust and Go images pinned
   in `contrib/docker/Dockerfile.release-musl`.
3. The release publishes each Linux tarball alongside its WasmVM archive
   checksum, build provenance, and Alpine package manifest. To rebuild,
   use the same tagged checkout on the release architecture. Compare the
   image digests and `wasmvm/` outputs with the release records. Package
   versions come from the Alpine repository at build time.

   ```bash
   docker buildx build --platform linux/amd64 \
     --file contrib/docker/Dockerfile.release-musl \
     --build-arg VERSION=3.0.0 --output type=local,dest=build/release .
   ```

   Use `linux/arm64` on an aarch64 builder.

The standalone libwasmvm tag can follow the node release. Linux `nibid`
builds compile the library from source. macOS builds link Singlepass and
are for development.

## Switch at the Governance Height

Plan for at least 5 GB of free disk space before the switch. The first
start adds about 2.1 GB of compiled modules under `data/wasm/cache` and
leaves the old cache in place. Keep `data/wasm` intact. It also contains
the contracts. The state copy needs its own space beside `application.db`:
in one test with mainnet state, about 0.6 GB before the node began to free
old data. An archive needs far more, because `flat.db` grows with every
older height that the node keeps.

1. Keep running v2.25 with Singlepass until it reaches the scheduled
   upgrade height. When it stops for plan `v3.0.0`, keep the node's state
   and Wasm directories and start the verified v3.0.0 Cranelift binary
   for Linux x86_64 or aarch64. That binary processes the upgrade height
   and subsequent blocks.
2. Expect several minutes without new blocks. The node first copies its state
   to `flat.db` and then compiles the stored contracts. How long the copy
   takes depends on the type of the old database. With mainnet state, four
   processors, and a fast SSD:

   - From Pebble: about 4 minutes for the copy, about 8 minutes in total.
   - From GoLevelDB: about 10 minutes for the copy, about 14 minutes in total.

   The Pebble total was measured in one run, with 211 seconds to compile 297
   contracts. The GoLevelDB total is calculated from its measured copy and the
   same compile time. Slower disks and fewer processors take longer. To look up the
   type, list these files in the home directory of your node:

   ```bash
   ls ~/.nibid/data/application.db | grep -E '^(CURRENT|MANIFEST-|OPTIONS-)'
   grep -h 'pebble_version=' ~/.nibid/data/application.db/OPTIONS-* 2>/dev/null
   ```

   Pebble writes `pebble_version=` in an `OPTIONS-` file. GoLevelDB has a
   `MANIFEST-` file and no `OPTIONS-` file. It can have both `CURRENT` and
   `CURRENT.bak`. If neither pattern fits, check the data directory and
   database type before using these estimates.

3. The copy starts with `importing the stopped application`, reports its
   progress as `flat import`, and ends with
   `this node has switched to the flat store`. A node that is stopped during
   the copy continues at its next start.
4. Leave the node running when it logs `warming Wasm module cache`.
   It compiles missing modules before joining consensus. After five
   minutes it stops waiting and logs an early exit. Any modules still
   missing compile on first use. Later starts reuse the compiled files.
5. Check that the startup log reports `compiler=cranelift` and the expected
   validator identity. Compare app hashes at the same heights with other
   operators after the first committed blocks.

After the upgrade the node compares the new database with the old one,
converts the older heights that it keeps, and removes the old data by itself.
It makes blocks and answers queries during that time. With default pruning,
the node keeps 362,880 heights. At 0.71 seconds per block that covers about
three days. The old database can shrink much earlier. Its removal depends
on verification and how quickly the node converts the remaining history.
Do not delete or move `application.db` or `flat.db`.

## Restore and Replay

For a snapshot taken while v2.25 was running, restore it with v2.25
and replay blocks until that binary stops for `v3.0.0`. Switch to the
v3.0.0 Cranelift binary using the restored home.

For an older snapshot, start with the release that was running at the
snapshot height and follow the historical binary sequence. For a sync
from genesis, follow that sequence from the start. A snapshot taken
under v3.0.0 can be restored with the v3.0.0 Cranelift binary.

## Mainnet Signing and Observers

For `cataclysm-1`, validators require Linux amd64 or arm64 and a library
that reports Cranelift. Missing or unreadable compiler metadata prevents
signing. Remove `--unsafe-skip-mainnet-build-check` from service definitions.
The command now rejects that flag.

On other platforms or with a different compiler, ordinary `nibid start`
automatically runs an embedded observer. It can sync and serve RPC. Look for
`Mainnet observer mode enabled. Consensus signing is disabled.` in the log.
An observer may fall out of sync if its runtime computes different results.

Startup rejects an ineligible build with a remote signer or a consensus key
in the locally known active validator set. It checks again after replay.
An observer has no consensus signer even if its key joins the validator set
later. Restart with a supported build before activating the validator.

This upgrade needs the ordinary `nibid start`, without
`--with-tendermint=false`. It runs consensus and the application in one
process. On `cataclysm-1` and `nibiru-testnet-2`, an application that is
started separately from consensus refuses to start. Change your service
before the upgrade height.

If Cranelift fails after activation, stop and coordinate a corrected build
with the other validators. Preserve committed state and signing records.
Singlepass builds remain available for development and comparison tests.
