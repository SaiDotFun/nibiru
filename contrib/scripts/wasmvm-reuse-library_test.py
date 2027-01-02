"""Run: python3 contrib/scripts/wasmvm-reuse-library_test.py"""

import json
import os
import pathlib
import subprocess
import sys
import tempfile
import unittest

SCRIPT = pathlib.Path(__file__).with_name("wasmvm-reuse-library.py")
# Stands in for GitHub: serves $FAKE/artifacts.json and copies $FAKE/files.
GH = """#!/bin/sh
if [ "$1" = api ]; then exec cat "$FAKE/artifacts.json"; fi
echo "$3" > "$FAKE/run"
mkdir -p "$9" && cp "$FAKE"/files/* "$9"
"""


def artifact(run=1, branch="main", head_repo=7, expired=False):
    return {
        "expired": expired,
        "workflow_run": {
            "id": run, "head_branch": branch,
            "head_repository_id": head_repo, "repository_id": 7,
        },
    }


class ReuseTest(unittest.TestCase):
    def reuse(self, artifacts, library="library\n"):
        with tempfile.TemporaryDirectory() as folder:
            fake = pathlib.Path(folder)
            (fake / "files").mkdir()
            (fake / "files/lib.a").write_text("library\n")
            sums = subprocess.run(["sha256sum", "lib.a"], cwd=fake / "files",
                                  check=True, capture_output=True, text=True).stdout
            (fake / "files/checksums.txt").write_text(sums)
            (fake / "files/lib.a").write_text(library)
            if artifacts is not None:
                (fake / "artifacts.json").write_text(json.dumps({"artifacts": artifacts}))
            (fake / "gh").write_text(GH)
            (fake / "gh").chmod(0o755)
            env = {**os.environ, "FAKE": folder, "GITHUB_REPOSITORY": "o/r",
                   "PATH": f"{folder}:{os.environ['PATH']}"}
            out = subprocess.run([sys.executable, SCRIPT, "name", fake / "out"],
                                 check=True, capture_output=True, text=True, env=env).stdout
            run = (fake / "run").read_text().strip() if (fake / "run").exists() else None
            return out.strip(), run, (fake / "out/lib.a").exists()

    def test_takes_the_newest_usable_build_from_main(self):
        found = [artifact(1, branch="feature"), artifact(2, head_repo=8),
                 artifact(3, expired=True), artifact(4), artifact(5)]
        self.assertEqual(self.reuse(found), ("reused=true", "4", True))

    def test_builds_without_a_usable_artifact(self):
        for found in ([], [artifact(branch="feature")], [artifact(head_repo=8)],
                      [artifact(expired=True)]):
            self.assertEqual(self.reuse(found), ("reused=false", None, False))

    def test_builds_when_the_checksum_is_wrong(self):
        self.assertEqual(self.reuse([artifact()], "damaged\n"), ("reused=false", "1", False))

    def test_builds_when_github_does_not_answer(self):
        self.assertEqual(self.reuse(None), ("reused=false", None, False))

    def test_builds_when_an_artifact_has_no_run(self):
        found = [{"expired": False, "workflow_run": None}]
        self.assertEqual(self.reuse(found), ("reused=false", None, False))


if __name__ == "__main__":
    unittest.main()
