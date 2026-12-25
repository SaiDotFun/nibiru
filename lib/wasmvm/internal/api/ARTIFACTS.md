# Bundled WasmVM libraries

The binary module reader requires ABI `1.6.0`. Its additional querier
callback changes the size of the structure passed by value. For a dynamically linked
node, replace the executable and shared library together. The static Linux
release includes the VM in the executable. Keep
older node binaries paired with their original libraries.

## Source

The Linux amd64 and arm64 shared libraries and the universal macOS library
come from the [v1.14.0-rc.1 test build](https://github.com/SaiDotFun/nibiru/releases/tag/lib/wasmvm/v1.14.0-rc.1).
[Workflow run 51762849949](https://github.com/SaiDotFun/nibiru/actions/runs/51762849949)
built them from [b2f913ac9](https://github.com/SaiDotFun/nibiru/commit/b2f913ac9bd59d8ec72a3bc6e7d8dd4ac16187ec).
The separate [build of #3081](https://github.com/SaiDotFun/nibiru/actions/runs/51776593465)
produced byte-identical shared libraries.

## Verification

Run `python3 contrib/scripts/wasmvm-bundle.py check` from the repository
root to check the three bundled libraries against the ABI, platform and
SHA-256 manifest. The manifest also pins the two Linux musl archives and
the macOS static archive, which are distributed separately.

To refresh the bundle, download all six files listed in the release's
`checksums.txt` and the manifest into one directory. Verify the manifest
against the release digest, then run
`python3 contrib/scripts/wasmvm-bundle.py install DIR`. It checks all six
files before copying the shared libraries and manifest.
