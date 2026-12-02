import importlib.util
from pathlib import Path
import unittest

spec = importlib.util.spec_from_file_location(
    "ci_go_packages", Path(__file__).resolve().parents[1] / "scripts/ci-go-packages.py"
)
planner = importlib.util.module_from_spec(spec)
spec.loader.exec_module(planner)


class PackageSelection(unittest.TestCase):
    def setUp(self):
        def package(name, imports=(), tests=(), external=()):
            return dict(ImportPath="example.com/repo/" + name,
                        Module={"Path": "example.com/repo"},
                        Imports=list(imports), TestImports=list(tests),
                        XTestImports=list(external))
        self.packages = [
            package("leaf"), package("middle", ["example.com/repo/leaf"]),
            package("cmd", ["example.com/repo/middle"]),
            package("testconsumer", tests=["example.com/repo/cmd"]),
            package("external", external=["example.com/repo/leaf"]),
            package("unrelated"),
        ]

    def select(self, *targets):
        return planner.packages_for(targets, self.packages)

    def test_source_reverse_dependencies_and_test_consumers(self):
        self.assertEqual(self.select("source:leaf"), sorted(
            "example.com/repo/" + x
            for x in ("leaf", "middle", "cmd", "testconsumer", "external")
        ))

    def test_test_only_no_reverse_dependencies(self):
        self.assertEqual(self.select("test:leaf"), ["example.com/repo/leaf"])

    def test_multiple_and_fallback(self):
        self.assertEqual(self.select("test:leaf", "test:cmd"),
                         ["example.com/repo/cmd", "example.com/repo/leaf"])
        for target in ("all", "source:deleted", "unknown"):
            self.assertEqual(self.select(target), ["./..."])
        self.assertEqual(self.select(), ["./..."])


if __name__ == "__main__":
    unittest.main()
