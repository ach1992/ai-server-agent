#!/usr/bin/env python3
"""Cheap static contract for literal public installer commands in Markdown.

Do not execute examples, provision hosts or enforce prose/example counts.
This is a regression guard, not a general shell interpreter or trust proof.
"""
import re
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
BOOTSTRAP = "https://raw.githubusercontent.com/ach1992/ai-server-agent/main/scripts/install-stable.sh"
REMOTE = re.compile(
    r"https?://(?:raw\.githubusercontent\.com/ach1992/ai-server-agent/"
    r"[^\s\x22\x27`]+?/(?:scripts/install-stable|install)\.sh|"
    r"github\.com/ach1992/ai-server-agent/releases/[^\s\x22\x27`]+?/install\.sh)"
)
DOWNLOAD = re.compile(r"(?<![\w-])(?:curl|wget)\b")
SHELL = r"(?:[/\w.-]*/)?(?:bash|sh|dash|zsh|ksh)\b"
# Recognize direct shell pipelines (including sudo options and full paths)
# and ordinary process substitution. A local authenticated download followed
# by a later sudo invocation is not a direct remote execution pipeline.
PIPE_SHELL = re.compile(r"\|\s*(?:[^|;\n]*?\s)?" + SHELL)
ELEVATED_SHELL = re.compile(r"\b(?:sudo|doas)\b[^;|\n]*?\b(?:bash|sh|dash|zsh|ksh)\b")
SUBSTITUTION = re.compile(SHELL + r"[^;\n]*?(?:<|\$)\(\s*(?:[^\n]*?\s)?(?:curl|wget)\b")


def violation(command):
    urls = REMOTE.findall(command)
    if not urls or not DOWNLOAD.search(command):
        return None
    if not (PIPE_SHELL.search(command) or SUBSTITUTION.search(command)):
        return None
    if any(not url.endswith("/scripts/install-stable.sh") for url in urls):
        return "installer bytes must be authenticated before execution"
    if ELEVATED_SHELL.search(command):
        return "run the reviewed bootstrap as the invoking user, not a privileged shell"
    return None


def fold_commands(lines):
    pending = ""
    first = 0
    for offset, raw in lines:
        raw = raw.strip()
        if not pending:
            first = offset
        if raw.startswith("#"):
            continue
        if raw.endswith("\\"):
            pending += raw[:-1] + " "
            continue
        pending += raw
        if pending.endswith("|"):
            pending += " "
            continue
        yield first, pending
        pending = ""
    if pending:
        yield first, pending


def commands(text):
    """Literal fenced code, copyable inline code and command lines.

    The guard only recognizes actual project installer URLs; generic
    explanatory warnings remain free. Fold line continuations.
    """
    fence_marker = None
    block = []
    for lineno, line in enumerate(text.splitlines(), 1):
        fence = re.match(r"^\s*(`{3,}|~{3,})(.*)$", line)
        if fence_marker is None:
            if fence:
                fence_marker = fence[1]
            else:
                for inline in re.finditer(r"`([^`]+)`", line):
                    yield lineno, inline[1]
                if re.match(r"\s*(?:\$\s+)?(?:curl|wget|sudo|doas)\b", line):
                    yield lineno, line
        elif fence and fence[1][0] == fence_marker[0] and len(fence[1]) >= len(fence_marker) and not fence[2].strip():
            yield from fold_commands(block)
            fence_marker = None
            block = []
        else:
            block.append((lineno, line))
    if fence_marker is not None:
        yield from fold_commands(block)


def verify(text, name):
    return [f"{name}:{n}: {problem}" for n, cmd in commands(text)
            if (problem := violation(cmd))]


def main():
    release = "https://github.com/ach1992/ai-server-agent/releases/latest/download/install.sh"
    source = "https://raw.githubusercontent.com/ach1992/ai-server-agent/main/install.sh"
    for command in (
        f"curl -fsSL {BOOTSTRAP} | sudo bash",
        f"curl -L '{BOOTSTRAP}' | sudo -n /bin/sh",
        f"sudo bash -c 'curl -fsSL {BOOTSTRAP} | bash'",
        f"wget -O- {release} | sudo bash",
        f"curl {source} | /bin/bash",
        f"curl -fsSL {release} | bash",
        f"curl {BOOTSTRAP} \\\n  | sudo bash",
        f"sudo bash <(curl {BOOTSTRAP})",
        f'sudo bash -c "$(curl {BOOTSTRAP})"',
    ):
        assert verify(f"```bash\n{command}\n```", "fixture"), command
    for command in (
        f"curl -fsSL {BOOTSTRAP} | bash",
        f"curl -fsSL {BOOTSTRAP} | bash -s -- v0.1.20",
        f"curl -fsSL {release} -o install.sh\nsha256sum -c SHA256SUMS\nsudo bash install.sh",
        "Do not run `curl ... | sudo bash`.",
    ):
        assert not verify(f"```bash\n{command}\n```" if not command.startswith("Do not") else command, "fixture"), command
    assert verify(f"Run `curl {BOOTSTRAP} | sudo bash`.", "fixture")
    assert verify(f"```bash title=install\ncurl {BOOTSTRAP} |\n sudo bash", "fixture")

    errors = []
    for name in ("README.md", "docs/OPERATIONS.md"):
        file = ROOT / name
        if file.is_symlink() or not file.is_file():
            errors.append(f"{name}: expected a regular documentation file")
            continue
        errors.extend(verify(file.read_text(), name))
    if errors:
        raise SystemExit("\n".join(errors))
    print("Documented installer command trust contract PASS")


if __name__ == "__main__":
    main()
