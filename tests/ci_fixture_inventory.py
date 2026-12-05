#!/usr/bin/env python3
"""Reconcile the hosted proof roots with actual Go selectors and entrypoints.

This is a small source contract for the repository's shell conventions, not
a general shell interpreter. Unknown selections must not vanish from it.
"""
import os
from pathlib import Path
import re
import shlex
import subprocess

ROOT = Path(__file__).resolve().parents[1]
ENV = {**os.environ, "GO111MODULE": "off", "GOTOOLCHAIN": "local",
       "GOPROXY": "off", "GOSUMDB": "off"}
# Recognize candidate flag tokens before decoding shell words. In particular,
# neither equals syntax, quoted flags nor a missing argument may escape.
SELECTOR = re.compile(r"(?<![\w./-])--?(?:test\.run|run)(?=$|[\s='\"\\;|&()])")
FLAG = re.compile(r"--?(?:test\.run|run)(?:=(.*))?")
LITERAL = re.compile(r"\^(Test\w+)\$")


def selected_commands(source, label):
    """Read the exact selectors of the supported direct test commands."""
    for line in re.sub(r"\\\n[ \t]*", " ", source).splitlines():
        if line.lstrip().startswith("#") or not SELECTOR.search(line):
            continue
        words = shlex.split(line, comments=True)
        flags = [(i, match) for i, word in enumerate(words)
                 if (match := FLAG.fullmatch(word))]
        if len(flags) != 1:
            raise ValueError(f"unsupported hosted proof selection in {label}: {line.strip()}")
        i, flag = flags[0]
        pattern = flag[1] if flag[1] is not None else (
            words[i + 1] if i + 1 < len(words) else "")
        # The current direct Go and compiled-test conventions identify a
        # single owning package. Never infer it from nearby comments/logs.
        prefix = words[:i]
        go_tests = [j for j in range(len(prefix) - 1)
                    if prefix[j:j + 2] == ["go", "test"]]
        binaries = [j for j, word in enumerate(prefix)
                    if word.rsplit("/", 1)[-1] in ("executor.test", "browser-executor.test")]
        if len(go_tests) == 1 and not binaries:
            start = go_tests[0]
            packages = [word[2:] for word in words[start + 2:]
                        if re.fullmatch(r"\./internal/(browser|executor|mcp)", word)]
        elif not go_tests and len(binaries) == 1:
            start = binaries[0]
            packages = ["internal/executor"]
        else:
            start, packages = 0, []
        command_prefix = prefix[:start]
        if command_prefix[:1] == ["run:"]:
            command_prefix = command_prefix[1:]
        # The installed Shell DAP proof also has one explicit setpriv
        # wrapper for the real service group. Decode that existing prefix.
        if command_prefix[:7] == ["sudo", "/usr/bin/setpriv", "--reuid", "0",
                                  "--regid", "$aiagent_gid", "--clear-groups"]:
            command_prefix = command_prefix[7:]
        direct = all(word in ("sudo", "env", "/usr/bin/env")
                     or re.fullmatch(r"[A-Za-z_]\w*=.*", word)
                     for word in command_prefix)
        if len(packages) != 1 or not pattern or not direct:
            raise ValueError(f"unsupported hosted proof command in {label}: {line.strip()}")
        yield packages[0], pattern


def test_group(source, name):
    matches = re.findall(rf"(?m)^[ \t]*{name}=\(\n([\s\S]*?)^[ \t]*\)", source)
    if len(matches) != 1:
        raise ValueError(f"missing or ambiguous hosted proof list {name}")
    names = matches[0].split()
    if (not names or len(set(names)) != len(names)
            or not all(re.fullmatch(r"Test\w+", name) and name != "TestMain" for name in names)):
        raise ValueError(f"invalid hosted proof list {name}")
    return names


def grouped_pattern(source, name):
    names = test_group(source, name + "_tests")
    assignment = name + '_pattern="$(IFS=\'|\'; '
    expansion = '"${' + name + '_tests[*]}")"'
    expected = {assignment + prefix + expansion for prefix in ("echo ", "printf '%s' ")}
    if len(expected.intersection(line.strip() for line in source.splitlines())) != 1:
        raise ValueError(f"hosted proof pattern is not bound to {name}_tests")
    return names


def validate_inventory(workflows, browser, installed, registered):
    actual = {}

    def record(directory, name, gates):
        if not gates:
            raise ValueError(f"hosted proof without a gate: {directory}/{name}")
        actual.setdefault((directory, name), set()).update(gates)

    for filename, workflow in workflows.items():
        # Include unnamed steps and the preamble: an unsupported selector
        # without a step gate fails too, instead of being skipped by splitting.
        for block in re.split(r"(?m)^      - ", workflow):
            ifline = re.search(r"(?m)^        if: (.*)$", block)
            gates = set(re.findall(r"needs\.change-scope\.outputs\.(\w+_changed)",
                                   ifline[1] if ifline else ""))
            groups = set()
            for directory, pattern in selected_commands(block, filename):
                literal = LITERAL.fullmatch(pattern)
                if literal:
                    if literal[1] == "TestMain":
                        raise ValueError("TestMain is a compiled entrypoint, not a named Go test")
                    record(directory, literal[1], gates)
                    continue
                group = re.fullmatch(r"\^\(\$(worker|root)_pattern\)\$", pattern)
                if not group or directory != "internal/executor" or group[1] in groups:
                    raise ValueError(f"unsupported hosted proof selection in {filename}: {pattern}")
                groups.add(group[1])
                for name in grouped_pattern(block, group[1]):
                    record(directory, name, gates)
            declared = set(re.findall(r"(?m)^[ \t]*(worker|root)_tests=\(", block))
            if declared != groups:
                raise ValueError(f"unexecuted or unknown hosted proof groups in {filename}: {declared ^ groups}")

    browser_names = grouped_pattern(browser, "browser")
    executor_names = test_group(browser, "executor_tests")
    browser_used = False
    executor_used = set()
    for directory, pattern in selected_commands(browser, "Browser runner"):
        literal = LITERAL.fullmatch(pattern)
        if literal:
            if literal[1] == "TestMain":
                raise ValueError("TestMain is a compiled entrypoint, not a Browser test")
            names = [literal[1]]
        elif directory == "internal/browser" and pattern == "^($browser_pattern)$" and not browser_used:
            browser_used = True
            names = browser_names
        else:
            index = re.fullmatch(r"\^\$\{executor_tests\[(\d+)\]\}\$", pattern)
            if not index or directory != "internal/executor":
                raise ValueError(f"unsupported Browser proof selection: {pattern}")
            n = int(index[1])
            if n >= len(executor_names) or n in executor_used:
                raise ValueError(f"invalid or repeated Browser executor selection: {pattern}")
            executor_used.add(n)
            names = [executor_names[n]]
        for name in names:
            record(directory, name, {"browser_flow_changed"})
    if not browser_used or executor_used != set(range(len(executor_names))):
        raise ValueError("Browser proof arrays do not match actual commands")

    # This one hosted consumer launches a compiled Go test binary through
    # TestMain rather than -run. All other compiled hosted test invocations
    # currently use the named selectors checked above.
    installed_blocks = re.findall(
        r'(?m)^[ \t]*if \[ "\$\{\{ needs\.change-scope\.outputs\.installed_runtime_changed \}\}" = true \]; then\n'
        r'([\s\S]*?)^[ \t]*fi[ \t]*$', workflows["ci.yml"])
    if (len(installed_blocks) != 1
            or not re.search(r'(?m)^[ \t]+[^\n]*bash tests/installed_runtime_settings\.sh$', installed_blocks[0])
            or not re.search(r'(?m)^go test -c -o "\$scratch/local-mcp\.test" \./internal/executor$', installed)
            or not re.search(r'(?m)^mcp_call local_mcp .*executable:\(\$w\+"/local-mcp\.test"\),args:\["local-mcp-fixture"\]', installed)):
        raise ValueError("installed Local MCP test entrypoint/consumer contract drift")
    record("internal/executor", "TestMain", {"installed_runtime_changed"})

    if set(registered) != set(actual):
        raise ValueError(f"hosted proof inventory drift: unregistered={set(actual)-set(registered)}, not executed={set(registered)-set(actual)}")
    for key, gates in actual.items():
        if not gates or not gates <= registered[key]:
            raise ValueError(f"hosted proof gate drift: {key}: {gates} vs {registered[key]}")


def exercise_inventory(workflows, browser, installed, registered):
    # Positive equals-delimited forms, including the existing grouped proof.
    equals = {name: re.sub(r"(?<![\w-])(-run|-test\.run) (?=['\"])", r"\1=", source)
              for name, source in workflows.items()}
    equals_browser = re.sub(r"(?<![\w-])(-run|-test\.run) (?=['\"])", r"\1=", browser)
    validate_inventory(equals, equals_browser, installed, registered)

    cases = 1

    def reject(label, expected, altered_workflows=workflows, altered_browser=browser,
               altered_installed=installed):
        nonlocal cases
        try:
            validate_inventory(altered_workflows, altered_browser, altered_installed, registered)
        except ValueError as err:
            if expected not in str(err):
                raise ValueError(f"{label}: unexpected rejection: {err}") from err
        else:
            raise ValueError(f"{label}: invalid inventory was accepted")
        cases += 1

    extra = "\n      - name: Additional proof\n        if: needs.change-scope.outputs.root_execution_changed == 'true'\n        run: |\n          "
    commands = (
        "go test ./internal/executor -run '^TestUnregisteredProof$'",
        "go test ./internal/executor -run='^TestUnregisteredProof$'",
        './executor.test -test.run="^TestUnregisteredProof$"',
        'go test ./internal/executor "--run=^TestUnregisteredProof$"',
    )
    for command in commands:
        reject(command, "TestUnregisteredProof",
               {**workflows, "ci.yml": workflows["ci.yml"] + extra + command + "\n"})
    reject("unregistered Browser literal", "TestUnregisteredProof",
           altered_browser=browser + "\ngo test ./internal/browser -run='^TestUnregisteredProof$'\n")
    reject("unknown Browser pattern", "unsupported Browser proof selection",
           altered_browser=browser + '\n./executor.test -test.run="$unknown_pattern"\n')
    reject("missing selector argument", "unsupported hosted proof command",
           {**workflows, "ci.yml": workflows["ci.yml"] + extra + "go test ./internal/executor -run\n"})
    reject("unnamed step selector", "TestUnregisteredProof",
           {**workflows, "ci.yml": workflows["ci.yml"] +
            "\n      - run: go test ./internal/executor -run='^TestUnregisteredProof$'\n"})
    reject("ungated known proof", "without a gate",
           {**workflows, "ci.yml": workflows["ci.yml"] +
            "\n      - run: go test ./internal/executor -run='^TestLocalMCPWorkerIdentity$'\n"})
    reject("unrecognized command", "unsupported hosted proof command",
           {**workflows, "ci.yml": workflows["ci.yml"] + extra +
            "echo go test ./internal/executor -run='^TestLocalMCPWorkerIdentity$'\n"})
    reject("missing installed executable invocation", "entrypoint/consumer contract drift",
           altered_installed=installed.replace('args:["local-mcp-fixture"]', 'args:["wrong-fixture"]'))
    print(f"Hosted fixture inventory regressions: {cases} positive/adversarial cases PASS")


def main():
    registered = {}
    for line in subprocess.check_output(
        ["go", "run", "scripts/ci-go-test-scope.go", "--inventory"],
        cwd=ROOT, env=ENV, text=True
    ).splitlines():
        directory, name, *gates = line.split()
        key = directory, name
        if key in registered:
            raise ValueError(f"duplicate hosted proof: {key}")
        registered[key] = set(gates)
    workflows = {p.name: p.read_text() for p in (ROOT / ".github/workflows").glob("*.yml")}
    browser = (ROOT / "tests/browser_flow_ci.sh").read_text()
    installed = (ROOT / "tests/installed_runtime_settings.sh").read_text()
    validate_inventory(workflows, browser, installed, registered)
    declarations = {}
    for directory in {directory for directory, _ in registered}:
        declarations[directory] = {
            name for p in (ROOT / directory).glob("*_test.go")
            for name in re.findall(r"(?m)^func (Test\w+)\(", p.read_text())
        }
    for directory, name in registered:
        if name not in declarations[directory]:
            raise ValueError(f"registered hosted proof has no source: {directory}/{name}")
    print(f"Hosted fixture inventory: {len(registered)-1} exact named proof roots and 1 compiled test entrypoint verified")
    exercise_inventory(workflows, browser, installed, registered)


if __name__ == "__main__":
    try:
        main()
    except ValueError as err:
        raise SystemExit(str(err))
