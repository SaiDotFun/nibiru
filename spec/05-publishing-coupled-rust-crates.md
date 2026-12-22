# Publishing the Nibiru Rust crates

The workspace releases `nibiru-std-derive` and `nibiru-std` together.
The standard library re-exports the procedural macros. Contract authors
only need to depend on [the standard library](../lib/nibiru-std/README.md).

## Prepare the release

1. Set the workspace version, its `nibiru-std` dependency and the library's
   `nibiru-std-derive` dependency to the same release version. Refresh the
   workspace and native WasmVM lockfiles.
2. Check both names and versions on crates.io. An uploaded version is immutable.
3. Run the workspace tests, the library tests with `testing,schema`, Clippy,
   documentation and optimized contract builds. Check the contract fixtures
   and the native VM tests.
4. From a clean checkout of the reviewed commit, run `just rs publish`.
   Cargo packages and verifies both crates using a temporary registry.
   The dry run skips both uploads.

## Publish and verify

After CI and review pass, use the merged revision and authenticate Cargo
with the publishing account. Run `just rs publish-run` once. The
[publishing script](../contrib/scripts/publish-coupled.sh) uses the
workspace toolchain to publish the derive crate before the standard library.

From outside the repository, create a fresh consumer pinned to the exact
release of `nibiru-std`. Build for `wasm32-unknown-unknown` and run native
tests with the `testing` feature. Confirm both packages resolve from
crates.io in the consumer lockfile.

If publication stops after the derive upload, verify the published archive
against the reviewed source. Once the exact derive version is available,
run `cargo publish --locked --registry crates-io -p nibiru-std --dry-run`
and repeat without `--dry-run` to finish the release.
