#!/usr/bin/env python3
"""Validate the hosted proof roots against the commands that really run.

The classifier's AST closure routes helper files automatically; this cheap
contract catches drift in the small explicit set of hosted entrypoints.
Separate manually authorized host-only tests are not promoted to CI.
"""
import os
from pathlib import Path
import re
import subprocess

ROOT = Path(__file__).resolve().parents[1]
env = {**os.environ, "GO111MODULE": "off", "GOTOOLCHAIN": "local",
       "GOPROXY": "off", "GOSUMDB": "off"}
registered = {}
for line in subprocess.check_output(
    ["go", "run", "scripts/ci-go-test-scope.go", "--inventory"], cwd=ROOT,
    env=env, text=True
).splitlines():
    directory, name, *gates = line.split()
    key = directory, name
    if key in registered:
        raise SystemExit(f"duplicate hosted proof: {key}")
    registered[key] = set(gates)

actual = {}
def record(directory, name, gates):
    actual.setdefault((directory, name), set()).update(gates)

# The proof commands are literal exact test names, except for the two
# explicitly grouped test arrays. Do not infer proof from grep/log strings.
for filename in ("ci.yml", "security.yml"):
    workflow = (ROOT / ".github/workflows" / filename).read_text()
    for block in re.split(r"(?m)^      - name: ", workflow)[1:]:
        ifline = re.search(r"(?m)^        if: (.*)$", block)
        gates = set(re.findall(r"needs\.change-scope\.outputs\.(\w+_changed)", ifline[1] if ifline else ""))
        for cmd in re.finditer(r"(?m)^.*?(?:-run|-test\.run) '\^((?:Test\w+))\$'.*$", block):
            # Commands can span shell continuations; the only compiled
            # test binary invocations in these workflows are Executor.
            context = block[max(0,cmd.start()-300):cmd.end()]
            directory = "internal/mcp" if re.search(r"go test[^\n]*\./internal/mcp", context) else "internal/executor"
            record(directory, cmd[1], gates)
        for group in re.findall(r"(?m)^          worker_tests=\(\n([\s\S]*?)^          \)", block):
            for name in group.split():
                if not re.fullmatch(r"Test\w+", name):
                    raise SystemExit(f"unexpected SQL proof inventory token {name}")
                record("internal/executor", name, gates)

browser = (ROOT / "tests/browser_flow_ci.sh").read_text()
for group, directory in (("browser_tests", "internal/browser"), ("executor_tests", "internal/executor")):
    match = re.search(rf"(?m)^{group}=\(\n([\s\S]*?)^\)", browser)
    if not match:
        raise SystemExit(f"missing actual Browser proof list {group}")
    for name in match[1].split():
        record(directory, name, {"browser_flow_changed"})

if set(registered) != set(actual):
    raise SystemExit(f"hosted proof inventory drift: unregistered={set(actual)-set(registered)}, not executed={set(registered)-set(actual)}")
for key, gates in actual.items():
    if not gates or not gates <= registered[key]:
        raise SystemExit(f"hosted proof gate drift: {key}: {gates} vs {registered[key]}")
for directory, name in registered:
    # Ensure all exact named test declarations exist. The AST classifier
    # additionally fails conservatively on parse/identity uncertainty.
    if not any(re.search(rf"(?m)^func {name}\(", p.read_text()) for p in (ROOT / directory).glob("*_test.go")):
        raise SystemExit(f"registered hosted proof has no source: {directory}/{name}")
print(f"Hosted fixture inventory: {len(registered)} exact proof roots verified")
