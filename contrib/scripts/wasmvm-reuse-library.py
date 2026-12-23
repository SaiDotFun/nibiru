#!/usr/bin/env python3
"""Download libraries that an earlier run on main built from the same inputs.

usage: wasmvm-reuse-library.py ARTIFACT_NAME OUTPUT_DIRECTORY

Prints reused=true or reused=false for GITHUB_OUTPUT. Whatever goes wrong, the
answer is false and the caller builds from source.
"""

import json
import os
import shutil
import subprocess
import sys


def find_run(artifacts: list[dict]) -> int | None:
    """Return the run of the first usable artifact.

    A fork can also have a branch named main, so the repository must match too.
    """
    for artifact in artifacts:
        run = artifact["workflow_run"]
        if (
            not artifact["expired"]
            and run["head_branch"] == "main"
            and run["head_repository_id"] == run["repository_id"]
        ):
            return run["id"]
    return None


def reuse(name: str, directory: str) -> bool:
    repo = os.environ["GITHUB_REPOSITORY"]
    try:
        reply = subprocess.run(
            ["gh", "api", f"repos/{repo}/actions/artifacts?name={name}&per_page=100"],
            check=True, stdout=subprocess.PIPE, timeout=60,
        ).stdout
        run = find_run(json.loads(reply)["artifacts"])
        if run is None:
            print(f"no earlier build of {name}", file=sys.stderr)
            return False
        subprocess.run(
            ["gh", "run", "download", str(run), "-R", repo, "-n", name, "-D", directory],
            check=True, stdout=sys.stderr, timeout=180,
        )
        subprocess.run(
            ["sha256sum", "--check", "--strict", "checksums.txt"],
            check=True, cwd=directory, stdout=sys.stderr,
        )
    except (subprocess.SubprocessError, OSError, ValueError, KeyError, TypeError) as error:
        print(f"cannot reuse {name}: {error}", file=sys.stderr)
        shutil.rmtree(directory, ignore_errors=True)
        return False
    print(f"reused {name} from run {run}", file=sys.stderr)
    return True


if __name__ == "__main__":
    if len(sys.argv) != 3:
        sys.exit(__doc__)
    print(f"reused={str(reuse(sys.argv[1], sys.argv[2])).lower()}")
