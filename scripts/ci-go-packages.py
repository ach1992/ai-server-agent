#!/usr/bin/env python3
"""Resolve changed Go packages and affected consumers using Go's native import graph.

Source changes propagate through production imports; test-only changes do not.
Test imports are included when deciding which packages' tests are affected.
A missing/deleted package or unknown input falls back to the whole module.
"""
import json
import subprocess
import sys


def packages_for(targets, packages):
    if "all" in targets or not targets:
        return ["./..."]
    by_dir = {}
    for p in packages:
        # go list emits the module-relative package name via ImportPath.
        module = p.get("Module") or {}
        prefix = module.get("Path", "")
        name = p["ImportPath"]
        if not prefix or not (name == prefix or name.startswith(prefix + "/")):
            return ["./..."]
        by_dir[name[len(prefix):].lstrip("/") or "."] = name
    source, selected = set(), set()
    for target in targets:
        kind, sep, path = target.partition(":")
        if not sep or kind not in ("source", "test") or path not in by_dir:
            return ["./..."]
        name = by_dir[path]
        selected.add(name)
        if kind == "source":
            source.add(name)
    # A change in a library can affect any downstream consumer, including
    # packages that only import the library in tests.
    while True:
        next_source = source | {
            p["ImportPath"] for p in packages if source.intersection(p.get("Imports", []))
        }
        if next_source == source:
            break
        source = next_source
    selected |= source
    selected |= {
        p["ImportPath"] for p in packages
        if source.intersection(p.get("TestImports", []) + p.get("XTestImports", []))
    }
    return sorted(selected) or ["./..."]


def main():
    targets = sys.argv[1].split(",") if len(sys.argv) == 2 and sys.argv[1] else []
    if "all" in targets or not targets:
        print("./...")
        return
    raw = subprocess.check_output(["go", "list", "-json", "./..."], text=True)
    decoder = json.JSONDecoder()
    packages = []
    while raw.strip():
        obj, end = decoder.raw_decode(raw.lstrip())
        packages.append(obj)
        raw = raw.lstrip()[end:]
    print("\n".join(packages_for(targets, packages)))


if __name__ == "__main__":
    main()
