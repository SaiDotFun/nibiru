# v2.26.0 Cranelift Upgrade

## Prepare the Release

1. Land the reviewed upgrade stack on main. Check that the candidate includes
   the compiler equivalence fixes and that the Rust and Go Cranelift checks pass
   on Linux x86_64 and aarch64.
2. Push node tag `v2.26.0` on that commit. The Release workflow compiles
   libwasmvm with feature `cranelift` from the tagged source and its Rust
   lockfile, then links a static PIE. It uses the Rust and Go images pinned
   in `contrib/docker/Dockerfile.release-musl`.
3. Reproduce the build on the release architecture from the same tagged
   checkout. Use the Go and Rust image digests and Alpine package revisions
   from the release build. Verify the binary digest and retain the
   `wasmvm/checksums.txt` and `wasmvm/provenance.txt` outputs.

   ```bash
   docker buildx build --platform linux/amd64 \\
     --file contrib/docker/Dockerfile.release-musl \\
     --build-arg VERSION=v2.26.0 --output type=local,dest=build/release .
   ```

   Use `linux/arm64` on an aarch64 builder. Add
   `--build-arg NIBIRU_WASMVM_CRANELIFT=false` with a separate output
   directory to stage a Singlepass candidate from the same checkout.

The standalone libwasmvm tag can follow the node release. Linux `nibid`
builds compile the library from source. macOS builds link Singlepass and
are for development.

## Switch at the Governance Height

1. Install the verified Linux x86_64 or aarch64 binary for plan `v2.26.0`.
   Keep the node's state and Wasm directories. Wait for the governance height
   before starting it.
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

## Coordinated Fallback

Switch compilers only at a height agreed by validators. Compiler
selection is part of the binary, so resume signing after operators
have staged the same fallback release and stopped at the agreed height.
Keep the same upgrade handlers and committed state. Retain both module
cache directories. Verify the linked compiler, then compare app hashes
and confirm fresh block production before resuming normal operations.

A validator fallback release must expect Singlepass in its startup check.
The Singlepass candidate from the build above preserves the upgrade
handler and can be tested on a localnet. The
`--unsafe-skip-mainnet-build-check` flag is for non-validating nodes.
