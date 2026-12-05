#!/usr/bin/env python3
"""Exercise pinned native OpenAI runtime against synthetic loopback endpoints.
No OpenAI account, remote tunnel, root operation or production listener.
"""
import argparse
import contextlib
import datetime
import http.server
import json
import os
import pathlib
import subprocess
import tempfile
import threading
import time

TID = "tunnel_" + "a" * 32
KEY = "synthetic-runtime-key-not-an-openai-secret"
BEARER = "Bearer " + "b" * 64
BASE = "/v1/tunnels/" + TID
LOCK = threading.Lock()
responses = {}
headers = []
errors = []
commands = []
polls = 0
# Synthetic upstream delivery is deliberately withheld for selected request
# IDs; the accepted response is a test oracle, not caller-visible output.
interrupted_uploads = {}

class Handler(http.server.BaseHTTPRequestHandler):
    def log_message(self, *_):
        pass

    def reply(self, code, data=None):
        raw = b"" if data is None else json.dumps(data).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        # A terminated runtime can close an idle poll during teardown.
        try:
            self.wfile.write(raw)
        except (BrokenPipeError, ConnectionResetError):
            pass

    def do_GET(self):
        global polls
        if self.path.split("?")[0] != BASE + "/poll":
            self.reply(404)
            return
        if self.headers.get("Authorization") != "Bearer " + KEY:
            with LOCK:
                errors.append("control-plane authentication missing or invalid")
            self.reply(401)
            return
        with LOCK:
            polls += 1
            batch = commands[:1]
            del commands[:1]
        if not batch:
            time.sleep(.15)
        self.reply(200, {"commands": batch})

    def do_POST(self):
        data = json.loads(self.rfile.read(int(self.headers.get("Content-Length", "0"))))
        auth = self.headers.get("Authorization")
        if self.path == "/mcp":
            method = data.get("method")
            with LOCK:
                headers.append((method, auth == BEARER, auth is not None))
            if auth != BEARER:
                self.reply(401, {"error": "unauthorized"})
                return
            if method == "initialize":
                result = {"protocolVersion": "2025-03-26", "capabilities": {"tools": {}},
                          "serverInfo": {"name": "ai-server-agent", "version": "fixture"}}
            elif method == "tools/list":
                result = {"tools": [{"name": "fixture", "description": "test", "inputSchema": {"type": "object"}}]}
            elif method == "notifications/initialized":
                self.reply(202)
                return
            else:
                self.reply(400)
                return
            self.reply(200, {"jsonrpc": "2.0", "id": data.get("id"), "result": result})
        elif self.path == BASE + "/response":
            if auth != "Bearer " + KEY:
                with LOCK:
                    errors.append("response upload authentication missing or invalid")
                self.reply(401)
                return
            with LOCK:
                hold = interrupted_uploads.get(data.get("request_id"))
                if hold is None:
                    responses[data.get("request_id")] = data
                else:
                    hold.setdefault("receipt", data)
                    hold["seen"].set()
            if hold is not None:
                # No upstream acknowledgment or client-visible result. A
                # test-controlled Runtime restart interrupts the real upload.
                hold["release"].wait(120)
                self.close_connection = True
                return
            self.reply(200, {})
        else:
            self.reply(404)

@contextlib.contextmanager
def server():
    srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    thread = threading.Thread(target=srv.serve_forever, daemon=True)
    thread.start()
    try:
        yield srv.server_address[1]
    finally:
        srv.shutdown()
        srv.server_close()
        thread.join()

@contextlib.contextmanager
def interrupt_response(request_id):
    hold = {"seen": threading.Event(), "release": threading.Event()}
    with LOCK:
        assert request_id not in interrupted_uploads
        interrupted_uploads[request_id] = hold
    try:
        yield hold
    finally:
        # Keep the ID suppressed even if the old upload is retried; release
        # the fixture handler and let the connection close without a reply.
        hold["release"].set()


def wait_for(predicate, description, seconds=20):
    end = time.monotonic() + seconds
    while time.monotonic() < end:
        try:
            value = predicate()
            if value:
                return value
        except (OSError, subprocess.SubprocessError, ValueError):
            pass
        time.sleep(.1)
    raise AssertionError("timed out: " + description)

def command(request_id, method, custom_header=None):
    return {
        "request_id": request_id, "shard_token": "fixture:" + request_id,
        "command_type": "jsonrpc", "channel": "main",
        "created_at": datetime.datetime.now(datetime.timezone.utc).isoformat(),
        "headers": {} if custom_header is None else {"authorization": [custom_header]},
        "jsonrpc": {"jsonrpc": "2.0", "id": request_id, "method": method,
                    "params": {"protocolVersion": "2025-03-26", "capabilities": {},
                               "clientInfo": {"name": "fixture", "version": "1"}} if method == "initialize" else {}},
    }

def listening_sockets(pid):
    inodes = set()
    for entry in pathlib.Path(f"/proc/{pid}/fd").iterdir():
        try:
            target = os.readlink(entry)
        except FileNotFoundError:
            continue
        if target.startswith("socket:["):
            inodes.add(target[8:-1])
    result = []
    for name in ("tcp", "tcp6"):
        for row in pathlib.Path("/proc/net/" + name).read_text().splitlines()[1:]:
            fields = row.split()
            if fields[3] == "0A" and fields[9] in inodes:
                result.append(fields[1])
    return result

def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("runtime", type=pathlib.Path)
    args = parser.parse_args()
    runtime = str(args.runtime.resolve())
    with tempfile.TemporaryDirectory(prefix="asa35-") as tmp, server() as cp, server() as mcp:
        root = pathlib.Path(tmp)
        key = root / "runtime-key"
        auth = root / "local-authorization"
        sock = root / "health.sock"
        for path, value in ((key, KEY), (auth, BEARER)):
            path.write_text(value + "\n")
            path.chmod(0o600)
        argv = [
            runtime, "run", f"--control-plane.base-url=http://127.0.0.1:{cp}",
            "--control-plane.tunnel-id=" + TID, "--control-plane.api-key=file:" + str(key),
            f"--mcp.server-url=url=http://127.0.0.1:{mcp}/mcp,channel=main",
            "--mcp.extra-headers=Authorization: file:" + str(auth),
            "--mcp.discovery-extra-headers=Authorization: file:" + str(auth),
            "--mcp.oauth-discovery=disabled", "--mcp.startup-wait-timeout=60s",
            "--health.unix-socket=" + str(sock), "--log.http-raw-unsafe=false",
        ]
        # Inherit no provider credentials or proxy configuration.
        env = {"PATH": os.defpath, "HOME": tmp, "TMPDIR": tmp}
        assert KEY not in " ".join(argv) and BEARER not in " ".join(argv)
        with (root / "runtime.log").open("w+b") as log:
            proc = subprocess.Popen(argv, env=env, stdout=log, stderr=log)
            try:
                def health(path):
                    return subprocess.check_output(
                        ["curl", "-q", "--noproxy", "*", "-fsS", "--max-time", "2",
                         "--unix-socket", str(sock), "http://localhost" + path],
                        stderr=subprocess.DEVNULL)
                wait_for(lambda: health("/healthz"), "native liveness")
                wait_for(lambda: health("/readyz"), "native readiness")
                observation = wait_for(
                    lambda: (p if (p := json.loads(health("/health/control-plane")))
                             .get("details", {}).get("last_success") else None),
                    "successful poll")
                assert observation["details"]["consecutive_failures"] == 0
                assert listening_sockets(proc.pid) == [], "native runtime unexpectedly listens on TCP"
                assert sock.is_socket()
                with LOCK:
                    commands.append(command("valid", "initialize"))
                receipt = wait_for(lambda: responses.get("valid"), "authenticated forwarding")
                assert receipt["resp_code"] == 200 and receipt["resp_json"]["result"]["serverInfo"]["name"] == "ai-server-agent", receipt
                with LOCK:
                    commands.append(command("wrong-header", "initialize", "Bearer synthetic-invalid"))
                receipt = wait_for(lambda: responses.get("wrong-header"), "wrong header rejection")
                assert receipt["resp_code"] == 401, receipt
                assert ("initialize", True, True) in headers
                assert ("initialize", False, True) in headers
                assert not errors, errors
                for path in ("cmdline", "environ"):
                    content = pathlib.Path(f"/proc/{proc.pid}/{path}").read_bytes()
                    assert KEY.encode() not in content and BEARER.encode() not in content
                print("PASS native runtime: private Unix health, successful poll, no TCP listener, correct bearer forwarded, overriding wrong bearer rejected, no secrets in argv/environment")
            finally:
                proc.terminate()
                try:
                    proc.wait(timeout=10)
                except subprocess.TimeoutExpired:
                    proc.kill()
                    proc.wait()
                log.seek(0)
                output = log.read()
                assert KEY.encode() not in output and BEARER.encode() not in output, "synthetic secret appeared in native log"
                if proc.returncode not in (0, -15):
                    print("Runtime exit:", proc.returncode)
                if not responses.get("valid"):
                    print("Runtime diagnostics (synthetic-only):", output.decode(errors="replace")[-5000:])
                print("PASS native log secret scan; process reaped")

if __name__ == "__main__":
    main()
