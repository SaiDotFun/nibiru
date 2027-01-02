#!/usr/bin/env python3
"""Check or replace the libwasmvm libraries that a plain `go build` links.

  wasmvm-bundle.py check         Fail unless every bundled library has the ABI
                                 in lib/wasmvm/wvm/api.go, the right platform
                                 and the digest in wasmvm-checksums.txt.
  wasmvm-bundle.py install DIR   Verify the release assets in DIR, then copy the
                                 shared libraries and the manifest. DIR holds the
                                 six assets and checksums.txt of one release.
"""

import hashlib
import pathlib
import re
import shutil
import sys

ROOT = pathlib.Path(__file__).resolve().parents[2]
API = "lib/wasmvm/internal/api"
MANIFEST = "contrib/scripts/wasmvm-checksums.txt"
# File name to the bytes that identify its platform, and their offset.
SHARED = {
    "libwasmvm.x86_64.so": (18, b"\x3e\x00"),  # ELF e_machine
    "libwasmvm.aarch64.so": (18, b"\xb7\x00"),
    "libwasmvm.dylib": (0, b"\xca\xfe\xba\xbe"),  # universal Mach-O
}
STATIC = {
    "libwasmvm_muslc.x86_64.a",
    "libwasmvm_muslc.aarch64.a",
    "libwasmvmstatic_darwin.a",
}


def expected_abi(root: pathlib.Path) -> bytes:
    """Return the version text that a matching library contains."""
    source = (root / "lib/wasmvm/wvm/api.go").read_text()
    values = dict(re.findall(r'^const (\w+) = "([^"]+)"', source, re.M))
    return (values["ExpectedVersion"] + values["BuildMetadataPrefix"]).encode()


def read_manifest(path: pathlib.Path) -> dict[str, str]:
    """Return digest by file name. Reject any line that is not one entry."""
    entries: dict[str, str] = {}
    for line in path.read_text().splitlines():
        match = re.fullmatch(r"([0-9a-f]{64}) [ *]([\w.]+)", line)
        if not match or match[2] in entries:
            raise ValueError(f"bad manifest line in {path}: {line!r}")
        entries[match[2]] = match[1]
    return entries


def problems(folder: pathlib.Path, manifest: dict[str, str], abi: bytes,
             names: set[str]) -> list[str]:
    """Describe everything wrong with the named libraries in folder."""
    found = []
    if set(manifest) != set(SHARED) | STATIC:
        found.append(f"manifest lists {sorted(manifest)}")
    for name in sorted(names):
        path = folder / name
        if not path.is_file():
            found.append(f"{name}: missing")
            continue
        data = path.read_bytes()
        if hashlib.sha256(data).hexdigest() != manifest.get(name):
            found.append(f"{name}: digest differs from the manifest")
        if name in SHARED:
            offset, magic = SHARED[name]
            if data[offset:offset + len(magic)] != magic:
                found.append(f"{name}: wrong platform")
            if abi not in data:
                found.append(f"{name}: does not contain ABI {abi.decode()}")
    return found


def check(root: pathlib.Path) -> list[str]:
    return problems(root / API, read_manifest(root / MANIFEST),
                    expected_abi(root), set(SHARED))


def install(root: pathlib.Path, assets: pathlib.Path) -> list[str]:
    """Copy nothing unless all six assets are correct."""
    found = problems(assets, read_manifest(assets / "checksums.txt"),
                     expected_abi(root), set(SHARED) | STATIC)
    if not found:
        for name in SHARED:
            shutil.copyfile(assets / name, root / API / name)
        shutil.copyfile(assets / "checksums.txt", root / MANIFEST)
    return found


def main(argv: list[str]) -> int:
    if argv == ["check"]:
        found = check(ROOT)
    elif len(argv) == 2 and argv[0] == "install":
        found = install(ROOT, pathlib.Path(argv[1]))
    else:
        print(__doc__, file=sys.stderr)
        return 2
    for line in found:
        print(line, file=sys.stderr)
    if not found:
        print("libwasmvm bundle OK")
    return 1 if found else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
