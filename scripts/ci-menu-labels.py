#!/usr/bin/env python3
"""Recognize only existing literal ui_option label edits in manage.sh.

No change in line count, shell syntax, option number, severity, file mode,
or any other line is eligible. Anything uncertain uses normal validation.
"""
import re
import subprocess
import sys

MENUS = {"runtime_menu", "profile_menu", "credential_menu", "connection_menu", "first_run", "menu"}
FUNCTION = re.compile(r"^([A-Za-z_][A-Za-z0-9_]*)\(\)\{")
OPTION = re.compile(r"([ ]+ui_option [0-9]+ )'([^'\r\n]+)'( (?:navigation|caution|destructive))?")


def labels_only(before, after):
    old, new = before.splitlines(keepends=True), after.splitlines(keepends=True)
    if len(old) != len(new):
        return False
    changed = False
    menu = None
    for a, b in zip(old, new):
        if match := FUNCTION.match(a):
            menu = match[1]
        elif a.startswith("}"):
            menu = None
        if a == b:
            continue
        if not a.endswith("\n") or not b.endswith("\n"):
            return False
        x, y = OPTION.fullmatch(a[:-1]), OPTION.fullmatch(b[:-1])
        if menu not in MENUS or not x or not y or (x[1], x[3]) != (y[1], y[3]):
            return False
        if not all(v.isprintable() and v.strip() for v in (x[2], y[2])):
            return False
        changed = True
    return changed


def main():
    base, head = sys.argv[1:]
    def entry(ref):
        return subprocess.check_output(["git", "ls-tree", ref, "--", "manage.sh"], text=True).split()
    try:
        a, b = entry(base), entry(head)
        if len(a) != 4 or len(b) != 4 or a[:2] != b[:2] or a[0] not in ("100644", "100755"):
            return 1
        old, new = (subprocess.check_output(["git", "show", ref + ":manage.sh"]).decode("utf-8") for ref in (base, head))
        return 0 if labels_only(old, new) else 1
    except (ValueError, OSError, subprocess.CalledProcessError):
        return 1


if __name__ == "__main__":
    sys.exit(main())
