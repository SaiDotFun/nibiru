# v2.26.0 Cranelift Upgrade

## Prepare the Release

1. Land the reviewed upgrade stack on main. Check that the candidate includes
   the compiler equivalence fixes and that the Rust and Go Cranelift checks pass
   on Linux x86_64 and aarch64.
2. Push node tag `v2.26.0` on that commit. The Release workflow compiles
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
     --build-arg VERSION=2.26.0 --output type=local,dest=build/release .
   ```

   Use `linux/arm64` on an aarch64 builder. Add
   `--build-arg NIBIRU_WASMVM_CRANELIFT=false` with a separate output
   directory to stage a Singlepass candidate from the same checkout.

The standalone libwasmvm tag can follow the node release. Linux `nibid`
builds compile the library from source. macOS builds link Singlepass and
are for development.

## Switch at the Governance Height

1. Keep running v2.25 with Singlepass until it reaches the scheduled
   upgrade height. When it stops for plan `v2.26.0`, keep the node's state
   and Wasm directories and start the verified v2.26.0 Cranelift binary
   for Linux x86_64 or aarch64. That binary processes the upgrade height
   and subsequent blocks.
2. On first start, the node compiles missing modules from stored contracts
   before starting consensus. Startup logs show the count checked and the
   count that failed. Earlier Homebox measurements totaled about 86 seconds
   across the 289 distinct mainnet codes under Cranelift. That sum measures
   checked storage, compilation, and serialization on one x86_64 host.
   Allow for local disk and CPU differences. Startup uses a five-minute
   warmup budget and logs an early exit if it reaches that budget.
3. Check that the startup log reports `compiler=cranelift`. If the binary
   finds Singlepass on `cataclysm-1`, it stops with
   `requires libwasmvm compiler "cranelift", found "singlepass"`. Older
   libraries without compiler metadata are treated as Singlepass. Verify
   the first committed blocks and compare app hashes at the same heights
   with other operators.

The upgrade handler runs the standard module version check. The compiler
switch requires no store changes or new contract pins.

## Restore and Replay

For a snapshot taken while v2.25 was running, restore it with v2.25
and replay blocks until that binary stops for `v2.26.0`. Switch to the
v2.26.0 Cranelift binary using the restored home.

For an older snapshot, start with the release that was running at the
snapshot height and follow the historical binary sequence. For a sync
from genesis, follow that sequence from the start. A snapshot taken
under v2.26.0 can be restored with the v2.26.0 Cranelift binary.

## Coordinated Fallback

Use the Singlepass build of v2.26.0 only for a coordinated fallback after
this upgrade. It carries the same upgrade handlers. Agree on the fallback
height and stop the nodes together. Confirm every node reports the same
committed height before switching binaries. Keep the committed state and
both module cache directories.

Start the verified Linux Singlepass binary with
`--unsafe-skip-mainnet-build-check`. The v2.26.0 guard expects Cranelift on
mainnet, so this coordinated fallback requires the opt-out. The flag
bypasses the mainnet build check and leaves signing enabled when configured.
Check that startup reports `compiler=singlepass`, then verify fresh block
production and compare app hashes at the same heights.
