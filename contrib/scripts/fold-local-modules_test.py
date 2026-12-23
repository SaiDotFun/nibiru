#!/usr/bin/env python3
"""Tests for fold-local-modules.py on small real module trees.

The end-to-end case builds and tests the result with the go toolchain when it
is installed, so the rewrite is proven to compile, not just to look right.
"""

import importlib.util
import io
from contextlib import redirect_stdout
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest


sys.dont_write_bytecode = True
SCRIPTS = Path(__file__).resolve().parent
SPEC = importlib.util.spec_from_file_location("fold", SCRIPTS / "fold-local-modules.py")
assert SPEC is not None and SPEC.loader is not None
fold = importlib.util.module_from_spec(SPEC)
sys.modules["fold"] = fold  # dataclasses look the module up by name
SPEC.loader.exec_module(fold)


ROOT_GO_MOD = """module example.com/root

go 1.22

require (
\tupstream.io/math v1.0.0
\tupstream.io/math/extra v1.0.0 // indirect
\tother.io/keep v1.2.3
)

replace (
\t// In-tree copy.
\tupstream.io/math => ./lib/third_party/math
\tother.io/keep => other.io/keep v1.2.4
)

replace upstream.io/math/extra => ./lib/third_party/extra

tool (
	upstream.io/math/cmd/gen
	other.io/keep/cmd/x
)
"""

MATH_GO = """package math

import "runtime"

// Add adds. See "upstream.io/math" docs.
func Add(a, b int) int { return a + b }

// Caller reports whether the direct caller is Add, by its full name.
func CallerName() string {
\tpc, _, _, _ := runtime.Caller(1)
\treturn runtime.FuncForPC(pc).Name()
}

// AddName is the name runtime reports for Add's caller frames.
const AddName = "upstream.io/math.Add"
"""

EXTRA_GO = """package extra

import (
\tm "upstream.io/math"
)

type T struct {
\tN int `tag:"upstream.io/math.Int"`
}

func Twice(a int) int { return m.Add(a, a) }
"""

MAIN_GO = """package main

import (
\t"fmt"

\t"upstream.io/math"
\t"upstream.io/math/extra"
\tunresolved "upstream.io/math/missing"
)

var _ = unresolved.X

func main() { fmt.Println(math.Add(1, 2), extra.Twice(2)) }
"""


def write(root: Path, rel: str, text: str) -> None:
    path = root / rel
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(text)


class Parsing(unittest.TestCase):
    def test_local_replaces_only(self):
        module, local = fold.parse_go_mod(ROOT_GO_MOD)
        self.assertEqual(module, "example.com/root")
        self.assertEqual(local, [
            ("upstream.io/math", "./lib/third_party/math"),
            ("upstream.io/math/extra", "./lib/third_party/extra"),
        ])

    def test_edit_go_mod_drops_folded_require_and_replace(self):
        mods = [fold.Module("upstream.io/math/extra", "lib/third_party/extra", "example.com/root/lib/third_party/extra"),
                fold.Module("upstream.io/math", "lib/third_party/math", "example.com/root/lib/third_party/math")]
        out = fold.edit_go_mod(ROOT_GO_MOD, mods)
        self.assertIn("\texample.com/root/lib/third_party/math/cmd/gen\n", out)
        self.assertIn("\tother.io/keep/cmd/x\n", out)
        self.assertNotIn("upstream.io/math ", out)
        self.assertNotIn("upstream.io/math/extra", out)
        self.assertIn("other.io/keep v1.2.3", out)
        self.assertIn("other.io/keep => other.io/keep v1.2.4", out)

    def test_outside_importers_repeat_until_stable(self):
        listing = "\n".join([
            "example.com/root/app\texample.com/root\tupstream.io/a upstream.io/b",
            "upstream.io/a\tupstream.io/a\tupstream.io/b fmt",
            "upstream.io/b\tupstream.io/b\tfmt",
            "remote.io/x\tremote.io/x\tupstream.io/a",
            "fmt\t\t",
        ])
        kept = fold.outside_importers(listing, {"upstream.io/a", "upstream.io/b"}, "example.com/root")
        # remote.io/x keeps a; a then imports b from outside the fold, so b stays too.
        self.assertEqual(kept, {"upstream.io/a": ["remote.io/x (remote.io/x)"],
                                "upstream.io/b": ["upstream.io/a (upstream.io/a)"]})
        self.assertEqual(fold.outside_importers(listing.replace("remote.io/x\tremote.io/x\tupstream.io/a", ""),
                                                {"upstream.io/a", "upstream.io/b"}, "example.com/root"), {})

    def test_still_required(self):
        listing = "example.com/root\nupstream.io/math v1.0.0 => ./lib\nother.io/keep v1.2.3\n"
        self.assertEqual(fold.still_required(listing, ["upstream.io/math", "upstream.io/math/extra"]),
                         ["upstream.io/math"])
        self.assertEqual(fold.still_required("example.com/root\n", ["upstream.io/math"]), [])

    def test_go_version_compare(self):
        self.assertTrue(fold.older_than("1.18", (1, 22)))
        self.assertTrue(fold.older_than("1.21.6", (1, 22)))
        self.assertFalse(fold.older_than("1.22", (1, 22)))
        self.assertFalse(fold.older_than("1.23.2", (1, 22)))


class Rewriting(unittest.TestCase):
    def setUp(self):
        self.tmp = Path(tempfile.mkdtemp())
        self.addCleanup(shutil.rmtree, self.tmp)
        root = self.tmp
        write(root, "go.mod", ROOT_GO_MOD.replace("\tother.io/keep v1.2.3\n", "").replace(
            "\tother.io/keep => other.io/keep v1.2.4\n", "").split("\ntool (")[0])
        write(root, "lib/third_party/math/go.mod", "module upstream.io/math\n\ngo 1.18\n")
        write(root, "lib/third_party/math/go.sum", "")
        write(root, "lib/third_party/math/math.go", MATH_GO)
        write(root, "lib/third_party/math/math_test.go",
              'package math\n\nimport "testing"\n\n'
              'func TestName(t *testing.T) {\n'
              '\tif got := wrapper(); got != AddName+"Wrapper" {\n'
              '\t\tt.Fatalf("got %q want %q", got, AddName+"Wrapper")\n\t}\n}\n\n'
              'func AddWrapper() string { return CallerName() }\n\n'
              'func wrapper() string { return AddWrapper() }\n')
        write(root, "lib/third_party/extra/go.mod",
              "module upstream.io/math/extra\n\ngo 1.22\n\nrequire upstream.io/math v1.0.0\n")
        write(root, "lib/third_party/extra/extra.go", EXTRA_GO)
        write(root, "cmd/app/main.go", MAIN_GO)
        write(root, "testutil/testdata/fixture.go",
              'package testdata\n\nimport "upstream.io/math"\n\nvar Three = math.Add(1, 2)\n')
        write(root, "tools/go.mod", "module example.com/tools\n\ngo 1.22\n")
        write(root, "tools/t.go", 'package tools\n\nimport _ "upstream.io/math"\n')
        write(root, "proto/a.proto", 'option (gogoproto.customtype) = "upstream.io/math.Int";\n')

    def plan(self):
        return fold.make_plan(self.tmp)

    def test_plan_maps_and_counts(self):
        plan = self.plan()
        by_old = {m.old: m for m in plan.modules}
        self.assertEqual(by_old["upstream.io/math"].new, "example.com/root/lib/third_party/math")
        self.assertEqual(by_old["upstream.io/math/extra"].new, "example.com/root/lib/third_party/extra")
        self.assertEqual(by_old["upstream.io/math"].go, "1.18")
        # extra must not be read as a subpackage of math
        extra = plan.edits[self.tmp / "lib/third_party/extra/extra.go"]
        self.assertIn('m "example.com/root/lib/third_party/math"', extra)
        self.assertIn('`tag:"upstream.io/math.Int"`', extra)  # raw string kept
        self.assertEqual(plan.protos, ["proto/a.proto"])

    def test_rewrites_strings_not_comments(self):
        plan = self.plan()
        math_go = plan.edits[self.tmp / "lib/third_party/math/math.go"]
        self.assertIn('const AddName = "example.com/root/lib/third_party/math.Add"', math_go)
        self.assertIn('// Add adds. See "upstream.io/math" docs.', math_go)

    def test_leaves_unknown_dirs_testdata_and_other_modules(self):
        plan = self.plan()
        main_go = plan.edits[self.tmp / "cmd/app/main.go"]
        self.assertIn('unresolved "upstream.io/math/missing"', main_go)
        self.assertTrue(any("upstream.io/math/missing" in x for x in plan.left))
        fixture = plan.edits[self.tmp / "testutil/testdata/fixture.go"]
        self.assertIn('import "example.com/root/lib/third_party/math"', fixture)
        self.assertNotIn(self.tmp / "tools/t.go", plan.edits)

    def test_dry_run_writes_nothing(self):
        before = {p: p.read_bytes() for p in self.tmp.rglob("*") if p.is_file()}
        with redirect_stdout(io.StringIO()) as out:
            self.assertEqual(fold.main(["--root", str(self.tmp), "--no-import-check"]), 0)
        after = {p: p.read_bytes() for p in self.tmp.rglob("*") if p.is_file()}
        self.assertEqual(before, after)
        self.assertIn("dry run", out.getvalue())
        self.assertIn("loop variables become per-iteration", out.getvalue())

    def test_linkname(self):
        plan = fold.Plan("example.com/root", [fold.Module(
            "upstream.io/math", "lib/third_party/math", "example.com/root/lib/third_party/math")])
        src = "package x\n\n//go:linkname add upstream.io/math.Add\nfunc add(a, b int) int\n"
        out = fold.rewrite_source(src, plan.modules, self.tmp, plan, "x.go")
        self.assertIn("//go:linkname add example.com/root/lib/third_party/math.Add", out)

    @unittest.skipUnless(shutil.which("go"), "go toolchain not installed")
    def test_run_builds_and_tests(self):
        main = self.tmp / "cmd/app/main.go"
        main.write_text(MAIN_GO.replace('\tunresolved "upstream.io/math/missing"\n',
                                        '\t"example.com/root/testutil/testdata"\n')
                        .replace("var _ = unresolved.X\n", "var _ = testdata.Three\n"))
        with redirect_stdout(io.StringIO()):
            self.assertEqual(fold.main(["--root", str(self.tmp), "--run"]), 0)
        self.assertFalse((self.tmp / "lib/third_party/math/go.mod").exists())
        self.assertFalse((self.tmp / "lib/third_party/math/go.sum").exists())
        gomod = (self.tmp / "go.mod").read_text()
        self.assertNotIn("upstream.io", gomod)
        env = {"GOFLAGS": "-mod=mod", "GOWORK": "off", "GOPROXY": "off",
               "PATH": __import__("os").environ["PATH"],
               "HOME": __import__("os").environ.get("HOME", "/tmp"),
               "GOCACHE": str(self.tmp / ".gocache"), "GOPATH": str(self.tmp / ".gopath")}
        for cmd in (["go", "build", "./..."], ["go", "test", "./lib/..."],
                    ["go", "run", "./cmd/app"]):
            result = subprocess.run(cmd, cwd=self.tmp, env=env, capture_output=True, text=True)
            self.assertEqual(result.returncode, 0, f"{cmd}: {result.stderr}")
        self.assertEqual(result.stdout.strip(), "3 4")


if __name__ == "__main__":
    unittest.main()
