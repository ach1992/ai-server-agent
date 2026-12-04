#!/usr/bin/env python3
"""Exercise the first-install PTY driver without touching installed services."""
import io
import os
from pathlib import Path
import shlex
import subprocess
import sys
import tempfile
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parent))
from installed_first_run import drive

# Emulate a prerequisite's input-queue reset, then the real menu strings and
# read semantics. Fragment a prompt so a single read is not sufficient.
MENU = r'''
import select, sys, termios, time
if len(sys.argv) > 1 and sys.argv[1] == "prefed":
    if not select.select([0], [], [], 3)[0]:
        sys.exit(18)
    print("PREFED_INPUT_WITNESS", flush=True)
termios.tcflush(0, termios.TCIFLUSH)
for heading, prompt, expected in [
    ("SERVER PURPOSE", "Choose [1]: ", "2"),
    ("Initial connection setup", "Choose [1]: ", "0"),
    ("Reveal the new Authorization value once in this terminal?", "[y/N] ", "n"),
]:
    print(heading, flush=True)
    sys.stdout.write(prompt[:4]); sys.stdout.flush()
    time.sleep(0.05)
    actual = input(prompt[4:])
    if actual != expected:
        sys.exit(17)
print("ALL_CHOICES_VERIFIED", flush=True)
'''


class FirstRunPTYTest(unittest.TestCase):
    def test_prefed_input_is_not_reliable(self):
        # This reproduces input loss, not the particular runner's apt internals.
        # A closed input pipe may instead return EOF/default; either is wrong.
        command = [sys.executable, "-c", MENU, "prefed"]
        result = subprocess.run(
            ["timeout", "5", "script", "-qefc", shlex.join(command), "/dev/null"],
            input=b"2\n0\nn\n", capture_output=True, timeout=7)
        self.assertIn(b"PREFED_INPUT_WITNESS", result.stdout)
        self.assertIn(b"SERVER PURPOSE", result.stdout)
        self.assertNotIn(b"ALL_CHOICES_VERIFIED", result.stdout)
        self.assertNotEqual(result.returncode, 0)

    def test_prompt_synchronization_survives_input_reset(self):
        transcript = io.BytesIO()
        drive([sys.executable, "-c", MENU], transcript, 4)
        self.assertIn(b"ALL_CHOICES_VERIFIED", transcript.getvalue())

    def test_unexpected_bearer_is_not_printed(self):
        with tempfile.TemporaryDirectory() as directory:
            transcript = Path(directory) / "transcript"
            transcript.touch(mode=0o600)
            value = "a" * 64  # Synthetic, never a real credential.
            result = subprocess.run(
                [sys.executable, str(Path(__file__).with_name("installed_first_run.py")),
                 "--timeout", "4", str(transcript), sys.executable, "-c",
                 "print('Authorization: Bearer ' + " + repr(value) + ")"],
                capture_output=True, timeout=6)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn(b"[REDACTED]", result.stdout)
            self.assertNotIn(value.encode(), result.stdout + result.stderr)
            self.assertIn(value.encode(), transcript.read_bytes())
            self.assertEqual(os.stat(transcript).st_mode & 0o777, 0o600)

    def test_early_exit_is_not_success(self):
        with self.assertRaisesRegex(RuntimeError, "answered=0/3"):
            drive([sys.executable, "-c", "pass"], io.BytesIO(), 2)

    def test_timeout_identifies_missing_prompt(self):
        with self.assertRaisesRegex(RuntimeError, "awaiting purpose"):
            drive([sys.executable, "-c", "import time; time.sleep(10)"], io.BytesIO(), 0.2)


if __name__ == "__main__":
    unittest.main()
