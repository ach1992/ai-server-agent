#!/usr/bin/env python3
"""Drive the real fresh-install menu on a disposable acceptance runner.

Send answers only after their exact prompt is observed. Prerequisite
processes (sudo, apt/dpkg) may consume or flush pre-fed terminal input.
The transcript is private; progress contains only nonsecret stage names.
"""
import argparse
import errno
import os
import pty
import re
import select
import signal
import stat
import sys
import time

STAGES = (
    ("purpose", b"SERVER PURPOSE", b"Choose [1]: ", b"2\n"),
    ("connection", b"Initial connection setup", b"Choose [2]: ", b"0\n"),
    ("credential-decline", b"Reveal the new Authorization value once in this terminal?",
     b"[y/N] ", b"n\n"),
)


def drive(command, transcript, timeout):
    deadline = time.monotonic() + timeout
    stage = 0
    saw_heading = False
    pending = b""
    pid, master = pty.fork()
    if pid == 0:
        try:
            os.execvp(command[0], command)
        except OSError as exc:
            print(f"installer exec failed: {exc}", file=sys.stderr, flush=True)
            os._exit(127)
    status = None
    try:
        while True:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                name = STAGES[stage][0] if stage < len(STAGES) else "installer-exit"
                raise RuntimeError(f"fresh install timed out awaiting {name}")
            if not select.select([master], [], [], min(remaining, 1))[0]:
                continue
            try:
                data = os.read(master, 4096)
            except OSError as exc:
                if exc.errno != errno.EIO:
                    raise
                data = b""  # Linux PTY slave closed.
            if not data:
                break
            transcript.write(data)
            transcript.flush()
            pending += data
            if stage < len(STAGES):
                name, heading, prompt, answer = STAGES[stage]
                if not saw_heading:
                    index = pending.find(heading)
                    if index >= 0:
                        saw_heading = True
                        pending = pending[index + len(heading):]
                if saw_heading:
                    index = pending.find(prompt)
                    if index >= 0:
                        # Never queue a response to a later prompt early.
                        os.write(master, answer)
                        print(f"FIRST_INSTALL_STAGE={name} ANSWERED", flush=True)
                        stage += 1
                        saw_heading = False
                        pending = pending[index + len(prompt):]
            # Keep only enough text to match a fragmented heading/prompt.
            pending = pending[-4096:]
        while time.monotonic() < deadline:
            done, child_status = os.waitpid(pid, os.WNOHANG)
            if done:
                status = child_status
                break
            time.sleep(0.05)
        if status is None:
            raise RuntimeError("fresh installer closed PTY but did not exit")
        exit_code = os.waitstatus_to_exitcode(status)
        if exit_code != 0 or stage != len(STAGES):
            raise RuntimeError(f"fresh installer exit={exit_code}, answered={stage}/{len(STAGES)}")
    finally:
        os.close(master)
        if status is None:
            # This is our own PTY child, never an unrelated runner process.
            try:
                os.kill(pid, signal.SIGTERM)
            except ProcessLookupError:
                pass
            until = time.monotonic() + 2
            while time.monotonic() < until:
                done, _ = os.waitpid(pid, os.WNOHANG)
                if done:
                    break
                time.sleep(0.05)
            else:
                try:
                    os.kill(pid, signal.SIGKILL)
                except ProcessLookupError:
                    pass
                os.waitpid(pid, 0)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--timeout", type=float, required=True)
    parser.add_argument("transcript")
    parser.add_argument("command", nargs=argparse.REMAINDER)
    args = parser.parse_args()
    if not args.command or not 0 < args.timeout < float("inf"):
        parser.error("a command and positive finite fixture timeout are required")
    # The caller created a private mktemp file, never a shared public log.
    fd = os.open(args.transcript, os.O_RDWR | os.O_NOFOLLOW | os.O_NONBLOCK)
    with os.fdopen(fd, "r+b") as transcript:
        info = os.fstat(transcript.fileno())
        if not stat.S_ISREG(info.st_mode) or info.st_uid != os.getuid() or info.st_mode & 0o077:
            raise RuntimeError("fresh-install transcript must be private and caller-owned")
        transcript.truncate(0)
        try:
            drive(args.command, transcript, args.timeout)
        finally:
            transcript.flush()
            # Retain native diagnostics while never reproducing a bearer
            # value from an unexpected credential-reveal path.
            transcript.seek(0)
            for line in transcript:
                line = re.sub(rb"(Authorization:\s*Bearer\s+)\S+", rb"\1[REDACTED]", line, flags=re.I)
                sys.stdout.buffer.write(line)
            sys.stdout.buffer.flush()


if __name__ == "__main__":
    main()
