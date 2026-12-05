#!/usr/bin/env python3
"""Disposable installed-systemd acceptance using the real manager and runtime.
The fixture substitutes only the upstream URL via an isolated systemd drop-in.
No OpenAI account or remote tunnel is used.
"""
import base64
import hashlib
import http.client
import json
import os
import pathlib
import re
import stat
import shutil
import shlex
import socket
import subprocess
import tempfile
import time

import openai_tunnel_native as fixture

CONFIG = pathlib.Path("/etc/ai-server-agent")
MANAGED = CONFIG / "managed.json"
STORE = CONFIG / "mcp-credentials.json"
SECRETS = CONFIG / "control/openai-tunnel"
JOURNAL = CONFIG / "control/openai-tunnel-transaction"
UNIT = pathlib.Path("/etc/systemd/system/ai-server-agent-tunnel.service")
DROPIN = UNIT.with_name(UNIT.name + ".d")
RUNTIME = pathlib.Path("/usr/local/lib/ai-server-agent/openai-tunnel")
MANAGER = "/usr/local/sbin/ai-server-agent-manage"
ROOT = pathlib.Path(__file__).resolve().parents[1]
BINARY = os.environ.get("ASA_TUNNEL_TEST_BINARY", "/run/asa-trusted-source-bin/ai-server-agent")
TUNNEL = "ai-server-agent-tunnel.service"
CORE = ("ai-server-agent.service", "ai-server-agent-executor.service")
CORE_FILES = (
    pathlib.Path("/usr/local/bin/ai-server-agent"),
    pathlib.Path(MANAGER),
    *(pathlib.Path("/usr/local/lib/ai-server-agent") / name for name in
      ("manage.sh", "tunnel.sh", "update.sh", "uninstall.sh", "ensure-lifecycle-lock.sh")),
    *(UNIT.parent / name for name in CORE),
    CONFIG / "control/install-state.json",
)
WANTS = tuple(UNIT.parent / (target + ".wants") / TUNNEL
              for target in ("multi-user.target", CORE[0]))
WRAPPER = r"""
set -Eeuo pipefail
export AI_SERVER_AGENT_MANAGE_LIBRARY_ONLY=1
source /usr/local/lib/ai-server-agent/manage.sh
original="$(declare -f tunnel_write_unit)"
eval "${original/tunnel_write_unit/tunnel_write_unit_real}"
tunnel_write_unit(){
  tunnel_write_unit_real "$@" || return
  # Install only a disposable, root-owned override of the control-plane
  # origin before daemon-reload. Normal installed commands and reinstalls
  # continue through the unmodified production manager and installer.
  install -d -o root -g root -m 0755 "${TUNNEL_UNIT}.d"
  {
    printf '[Service]\nExecStart=\n'
    sed -n '/^ExecStart=/s|--control-plane.base-url=https://api.openai.com|--control-plane.base-url=http://127.0.0.1:'"$ASA_FIXTURE_PORT"'|p' "$TUNNEL_UNIT"
  } > "${TUNNEL_UNIT}.d/99-asa35-fixture.conf"
}
configure_openai_tunnel
"""

# Output redaction is targeted, preserving useful native failure messages.
# All credentials here are generated solely for this disposable fixture.
def redact(value):
    text = value.decode(errors="replace") if isinstance(value, bytes) else str(value)
    text = text.replace(fixture.KEY, "[REDACTED_RUNTIME_KEY]")
    return re.sub(r"(?i)(?:bearer[ \t]+)?[0-9a-f]{64}(?![0-9a-f])|sk-[A-Za-z0-9_-]+",
                  "[REDACTED_CREDENTIAL]", text)

def execute(args, env=None, expect=0, timeout=240):
    result = subprocess.run(args, env=env, stdout=subprocess.PIPE,
                            stderr=subprocess.STDOUT, timeout=timeout)
    if (result.returncode == 0) != (expect == 0):
        print(f"FAILED {args[0]} {args[1:2]}: exit {result.returncode}", flush=True)
        print(redact(result.stdout)[-10000:], flush=True)
        diagnostics()
        raise RuntimeError("unexpected installed operation outcome")
    return result.stdout

def diagnostics():
    for args in (
        ["systemctl", "show", "-p", "LoadState,ActiveState,SubState,Result,FragmentPath,MainPID,ExecMainStatus", *CORE, TUNNEL],
        ["journalctl", "-u", TUNNEL, "-u", CORE[0], "-u", CORE[1], "--no-pager", "-n", "60"],
    ):
        result = subprocess.run(args, stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
        print(redact(result.stdout)[-12000:], flush=True)

def pid(service):
    return int(subprocess.check_output(
        ["systemctl", "show", "-p", "MainPID", "--value", service]).strip())

def core_healthy():
    for service in CORE:
        execute(["systemctl", "is-active", "--quiet", service])

def private_state():
    return (json.loads((CONFIG / "config.json").read_text()), STORE.read_bytes(),
            json.loads(MANAGED.read_text()), (SECRETS / "runtime-key").read_bytes(),
            (SECRETS / "local-authorization").read_bytes())

def provider():
    return json.loads(MANAGED.read_text()).get("active_provider")

def probe(request_id, method="initialize", arguments=None, wrong=False):
    cmd = fixture.command(request_id, method, "Bearer invalid" if wrong else None)
    if arguments is not None:
        cmd["jsonrpc"]["params"] = arguments
    with fixture.LOCK:
        fixture.commands.append(cmd)
    response = fixture.wait_for(lambda: fixture.responses.get(request_id), request_id)
    assert response["resp_code"] == (401 if wrong else 200), request_id
    if wrong:
        return None
    assert "error" not in response["resp_json"], request_id
    return response["resp_json"]["result"]

def tool(request_id, name, arguments):
    result = probe(request_id, "tools/call", {"name": name, "arguments": arguments})
    assert result.get("isError") is not True, (name, "MCP tool error")
    value = result["structuredContent"]
    assert value["ok"] is True, (name, "native operation failed")
    return value

def inspect_runtime(auth):
    process = pid(TUNNEL)
    assert process > 0
    assert provider() == "openai-tunnel" and not JOURNAL.exists()
    for path in (SECRETS / "runtime-key", SECRETS / "local-authorization"):
        info = path.stat()
        assert info.st_uid == 0 and stat.S_IMODE(info.st_mode) == 0o600
    proc = pathlib.Path(f"/proc/{process}")
    uid = next(line for line in (proc / "status").read_text().splitlines()
               if line.startswith("Uid:")).split()[1]
    assert int(uid) != 0
    assert fixture.listening_sockets(process) == []
    assert auth == (SECRETS / "local-authorization").read_bytes().strip()
    for path in (UNIT, MANAGED, proc / "cmdline", proc / "environ"):
        data = path.read_bytes()
        assert fixture.KEY.encode() not in data and auth not in data
    status = execute([MANAGER, "status"])
    assert b"OpenAI Secure MCP Tunnel" in status
    assert b"Last successful poll" in status
    assert fixture.KEY.encode() not in status and auth not in status
    assert fixture.KEY.encode() not in (journal := execute(
        ["journalctl", "-u", TUNNEL, "--no-pager"]))
    assert auth not in journal
    core_healthy()

def installation_state():
    return {str(path): (hashlib.sha256(path.read_bytes()).hexdigest(),
                        stat.S_IMODE(path.stat().st_mode)) for path in CORE_FILES}

def assert_live_core():
    expected = hashlib.sha256(CORE_FILES[0].read_bytes()).digest()
    for service in CORE:
        assert pid(service) > 0
        assert hashlib.sha256(pathlib.Path(f"/proc/{pid(service)}/exe").read_bytes()).digest() == expected

def assert_tunnel_disabled():
    assert pid(TUNNEL) == 0
    assert not any(os.path.lexists(path) for path in WANTS)
    result = subprocess.run(["systemctl", "is-enabled", TUNNEL], capture_output=True)
    assert result.returncode != 0

def wait_native_ready():
    def ready():
        if not pid(TUNNEL):
            return False
        args = ["curl", "-fsS", "--noproxy", "*", "--max-time", "2",
                "--unix-socket", "/run/ai-server-agent-tunnel/health.sock"]
        subprocess.check_output(args + ["http://localhost/readyz"], stderr=subprocess.DEVNULL)
        health = json.loads(subprocess.check_output(args + ["http://localhost/health/control-plane"],
                                                   stderr=subprocess.DEVNULL))
        return bool(health["details"].get("last_success")) and health["details"].get("consecutive_failures") == 0
    fixture.wait_for(ready, "native Runtime readiness after core lifecycle", seconds=60)

def direct_probe(auth, port):
    payload = json.dumps(fixture.command("direct", "initialize")["jsonrpc"])
    headers = {"Content-Type": "application/json", "Accept": "application/json, text/event-stream"}
    for authorization, expected in ((None, 401), (auth, 200)):
        connection = http.client.HTTPConnection("127.0.0.1", port, timeout=10)
        try:
            if authorization is not None:
                headers["Authorization"] = authorization.decode()
            connection.request("POST", "/mcp", payload, headers)
            response = connection.getresponse()
            assert response.status == expected
            if expected == 200:
                assert b"ai-server-agent" in response.read(65536)
        finally:
            connection.close()

def local_port():
    return int(json.loads((CONFIG / "config.json").read_text())["listen_address"].rsplit(":", 1)[1])

def legacy_environment(env):
    result = dict(env, AI_SERVER_AGENT_UPDATE_CHANNEL="stable",
                  AI_SERVER_AGENT_VERSION="v0.1.33", AI_SERVER_AGENT_REF="v0.1.33")
    result.pop("AI_SERVER_AGENT_BINARY", None)
    return result

def reject_late_historical_install(env, tmp, snapshot, auth):
    # Inject exactly one native activation failure AFTER the immutable
    # historical installer has replaced the core and lifecycle helpers.
    # Never substitute historical installer bytes or the trust checks.
    shim = pathlib.Path(tmp) / "late-failure-bin"
    shim.mkdir(mode=0o700)
    marker = pathlib.Path(tmp) / "historical-install-observed"
    script = shim / "systemctl"
    script.write_text("""#!/bin/bash
set -eu
if [ "${1:-}" = daemon-reload ] && [ ! -e MARKER ] &&
   jq -e '.channel=="stable" and .version=="v0.1.33"' /etc/ai-server-agent/control/install-state.json >/dev/null &&
   ! grep -Fq 'tunnel-legacy-prepare)' /usr/local/lib/ai-server-agent/manage.sh; then
    sha256sum /usr/local/lib/ai-server-agent/manage.sh /usr/local/lib/ai-server-agent/update.sh /usr/local/lib/ai-server-agent/uninstall.sh /usr/local/sbin/ai-server-agent-manage /usr/local/bin/ai-server-agent > MARKER
    exit 19
fi
exec /usr/bin/systemctl "$@"
""".replace("MARKER", shlex.quote(str(marker))))
    script.chmod(0o755)
    before = installation_state()
    legacy_env = dict(legacy_environment(env), PATH=str(shim) + ":/usr/sbin:/usr/bin:/sbin:/bin")
    pace()
    output = execute([MANAGER, "update"], env=legacy_env, expect=1, timeout=300)
    assert marker.is_file(), "historical install did not reach late failure boundary"
    observed = dict((path, digest) for digest, path in
                    (line.split(None, 1) for line in marker.read_text().splitlines()))
    assert all(observed[path] != before[path][0] for path in observed), "historical file replacement not proved"
    assert b"previous installed lifecycle" in output.lower(), redact(output)[-2000:]
    assert installation_state() == before
    assert private_state() == snapshot
    assert_live_core()
    inspect_runtime(auth)
    assert all(path.is_symlink() for path in WANTS)
    assert probe("after-late-historical-failure")["serverInfo"]["name"] == "ai-server-agent"
    before_pids = tuple(pid(service) for service in CORE)
    execute([MANAGER, "repair"], env=env)
    assert before_pids == tuple(pid(service) for service in CORE)
    assert probe("after-late-failure-repair")["serverInfo"]["name"] == "ai-server-agent"
    print("PASS late historical install failure restores exact executable, manager/helpers, install state, live binding and repair", flush=True)

def pace():
    # This is fixture-only pacing: don't modify real systemd start limits.
    # Read the effective policy and allow a fresh window before a group
    # that must restart core services. Avoid fixed sleeps if unlimited.
    intervals = []
    for service in (*CORE, TUNNEL):
        # The D-Bus property uses integer microseconds unlike systemctl
        # display values on older versions; use it when the unit is loaded.
        obj = subprocess.run(["busctl", "--system", "call", "org.freedesktop.systemd1",
                              "/org/freedesktop/systemd1", "org.freedesktop.systemd1.Manager",
                              "GetUnit", "s", service], capture_output=True, text=True)
        match = re.search(r'"(/org/freedesktop/systemd1/unit/[^"]+)"', obj.stdout)
        if match:
            raw = execute(["busctl", "--system", "get-property", "org.freedesktop.systemd1",
                           match.group(1), "org.freedesktop.systemd1.Unit",
                           "StartLimitIntervalUSec"]).split()
            if len(raw) == 2 and raw[0] == b"t":
                intervals.append(int(raw[1]) / 1000000)
    if intervals and max(intervals) > 0:
        time.sleep(max(intervals) + .25)

def main():
    assert os.geteuid() == 0 and os.environ.get("ASA_DISPOSABLE_TUNNEL_ACCEPTANCE") == "1"
    assert not UNIT.exists() and not DROPIN.exists(), "requires fresh local installation"
    assert provider() != "openai-tunnel"
    assert pathlib.Path(BINARY).is_file() and os.access(BINARY, os.X_OK), "exact executable prebuilt candidate required"
    core_healthy()
    before_default = next(c for c in json.loads(STORE.read_text())["credentials"]
                          if c["principal"]["id"] == "direct-default")
    with tempfile.TemporaryDirectory(prefix="asa35-", dir="/root") as tmp, fixture.server() as port:
        key = pathlib.Path(tmp) / "key"
        key.write_text(fixture.KEY + "\n")
        key.chmod(0o600)
        env = dict(os.environ, AI_SERVER_AGENT_TUNNEL_ID=fixture.TID,
                   AI_SERVER_AGENT_TUNNEL_KEY_FILE=str(key), ASA_FIXTURE_PORT=str(port),
                   AI_SERVER_AGENT_BINARY=BINARY, AI_SERVER_AGENT_NONINTERACTIVE="1",
                   AI_SERVER_AGENT_SETUP_MODE="keep", AI_SERVER_AGENT_YES="1", NO_COLOR="1")
        workspace = pathlib.Path(tempfile.mkdtemp(prefix="asa35-job-", dir="/srv/ai-workspace"))
        shutil.chown(workspace, user="aiworker", group="aiworker")
        job = None
        operation_started = False
        try:
            pace()
            execute(["/bin/bash", "-c", WRAPPER], env=env)
            auth = (SECRETS / "local-authorization").read_bytes().strip()
            assert auth.startswith(b"Bearer ")
            inspect_runtime(auth)
            assert probe("installed-valid")["serverInfo"]["name"] == "ai-server-agent"
            probe("installed-denied", wrong=True)
            assert before_default in json.loads(STORE.read_text())["credentials"]
            print("PASS installed Agent/native Runtime: poll, authenticated MCP, rejection, nonroot, no TCP listener, default credential preserved", flush=True)

            # The enabled Tunnel is pulled in again when its core starts.
            # Explicit and automatic core recovery are distinct boundaries.
            assert all(path.is_symlink() for path in WANTS)
            pace()
            executor_pid = pid(CORE[1])
            execute(["systemctl", "stop", CORE[0]])
            assert pid(TUNNEL) == 0 and pid(CORE[0]) == 0
            execute(["systemctl", "start", CORE[0]])
            wait_native_ready()
            assert pid(CORE[1]) == executor_pid
            assert probe("after-core-start")["serverInfo"]["name"] == "ai-server-agent"
            pace()
            old_agent = pid(CORE[0])
            execute(["systemctl", "kill", "--kill-who=main", "--signal=SIGKILL", CORE[0]])
            fixture.wait_for(lambda: pid(CORE[0]) not in (0, old_agent), "automatic core restart", seconds=60)
            wait_native_ready()
            assert pid(CORE[1]) == executor_pid
            assert probe("after-core-crash")["serverInfo"]["name"] == "ai-server-agent"
            print("PASS enabled Tunnel recovers after explicit Agent stop/start and unexpected core exit", flush=True)

            # Hold the actual accepted response upload until the Runtime
            # is restarted. The caller never receives the first job ID.
            # Reconcile the same operation ID and identical arguments.
            args = {
                "workspace": str(workspace), "operation_id": "asa35-fixture-persistent",
                "program": {"executable": "/bin/bash", "args": ["-c",
                    "printf 'once\\n' >> effects; touch ready; while test ! -e release && test $SECONDS -lt 100; do sleep 0.1; done; test -e release || exit 9; head -c 300000 /dev/zero | tr '\\000' x"]},
            }
            before = tuple(pid(service) for service in CORE)
            old_tunnel = pid(TUNNEL)
            with fixture.interrupt_response("lost-start") as hold:
                cmd = fixture.command("lost-start", "tools/call")
                cmd["jsonrpc"]["params"] = {"name": "start_job", "arguments": args}
                operation_started = True
                with fixture.LOCK:
                    fixture.commands.append(cmd)
                assert hold["seen"].wait(30), "initial response upload not observed"
                fixture.wait_for(lambda: (workspace / "ready").exists(), "worker started")
                assert "lost-start" not in fixture.responses
                execute([MANAGER, "repair"], env=env)
                assert pid(TUNNEL) != old_tunnel and pid(TUNNEL) > 0
            assert before == tuple(pid(service) for service in CORE)
            inspect_runtime(auth)
            job = tool("reconcile-job", "start_job", args)["job_id"]
            assert job.isdigit()
            original = hold["receipt"]["resp_json"]["result"]["structuredContent"]
            assert original["ok"] and job == original["job_id"]
            assert "lost-start" not in fixture.responses
            assert (workspace / "effects").read_text() == "once\n"
            print("PASS lost initial response reconciles original persistent operation, repair preserves core PIDs", flush=True)
            (workspace / "release").touch()
            for attempt in range(50):
                outcome = tool(f"job-status-{attempt}", "job_status", {"job_id": job})
                if outcome["status"] == "completed":
                    break
                time.sleep(.1)
            assert outcome["status"] == "completed" and outcome["exit_code"] == 0
            recovered = bytearray()
            for page in range(100):
                result = tool(f"job-output-{page}", "job_output", {
                    "job_id": job, "stream": "stdout", "offset": len(recovered), "limit": 16384})
                assert not result.get("retention_truncated")
                output = result["output"]
                chunk = base64.b64decode(output) if result["output_encoding"] == "base64" else output.encode()
                recovered.extend(chunk)
                assert len(recovered) == result["next_offset"]
                if result["eof"]:
                    break
                assert chunk
            assert recovered == b"x" * 300000 and result["eof"]
            assert (workspace / "effects").read_text() == "once\n"
            job = None
            operation_started = False
            print("PASS persistent worker job survives Tunnel restart; exact 300000-byte output recovered", flush=True)

            snapshot = private_state()
            key.write_text("synthetic-bad-runtime-key\n")
            # Wrong upstream key must fail and restore the live prior binding.
            output = execute([MANAGER, "configure-openai-tunnel"], env=env, expect=1)
            assert b"Prior local connection state restored" in output
            assert private_state() == snapshot
            key.write_text(fixture.KEY + "\n")
            inspect_runtime(auth)
            assert probe("after-rejected-key")["serverInfo"]["name"] == "ai-server-agent"
            print("PASS rejected upstream key restores prior live binding", flush=True)
            if os.environ.get("ASA_TUNNEL_LEGACY_ACCEPTANCE") == "1":
                reject_late_historical_install(env, tmp, snapshot, auth)
            # Same-version state-preserving reinstall exercises the real
            # installer with the exact already-built binary and no code shim.
            pace()
            execute(["/bin/bash", str(ROOT / "install.sh")], env=env)
            inspect_runtime(auth)
            assert private_state() == snapshot
            assert probe("after-reinstall")["serverInfo"]["name"] == "ai-server-agent"
            print("PASS installed state-preserving reinstall", flush=True)

            # Safe uninstall on the selected live binding must stop/remove
            # only local runtime and unit; preserve protected binding data.
            execute(["/usr/local/lib/ai-server-agent/uninstall.sh"], env=env)
            assert not UNIT.exists() and not RUNTIME.exists()
            assert private_state() == snapshot
            assert not pathlib.Path("/usr/local/bin/ai-server-agent").exists()
            # The fixture-owned drop-in deliberately survives safe uninstall
            # and is used when the exact candidate is installed again.
            pace()
            execute(["/bin/bash", str(ROOT / "install.sh")], env=env)
            inspect_runtime(auth)
            assert private_state() == snapshot
            assert probe("after-safe-uninstall")["serverInfo"]["name"] == "ai-server-agent"
            print("PASS safe uninstall and state-preserving reinstall", flush=True)

            # Verify the protected installed updater against the known
            # immutable pre-Tunnel Stable target, then explicitly reselect
            # the retained binding on the exact current source candidate.
            if os.environ.get("ASA_TUNNEL_LEGACY_ACCEPTANCE") == "1":
                pace()
                legacy_env = legacy_environment(env)
                execute([MANAGER, "update"], env=legacy_env, timeout=300)
                assert provider() == "local" and not UNIT.exists() and not JOURNAL.exists()
                assert pid(TUNNEL) == 0
                assert (SECRETS / "local-authorization").read_bytes().strip() == auth
                assert STORE.read_bytes() == snapshot[1]
                core_healthy()
                pace()
                execute(["/bin/bash", str(ROOT / "install.sh")], env=env)
                execute(["/bin/bash", "-c", WRAPPER], env=env)
                inspect_runtime(auth)
                assert private_state() == snapshot
                print("PASS immutable pre-Tunnel Stable rollback and explicit compatible reactivation", flush=True)
            pace()
            before = tuple(pid(service) for service in CORE)
            config_bytes = (CONFIG / "config.json").read_bytes()
            store_bytes = STORE.read_bytes()
            port = local_port()
            execute([MANAGER, "configure-local"], env=env)
            assert_tunnel_disabled()
            assert provider() == "local"
            assert tuple(pid(service) for service in CORE) == before
            assert (CONFIG / "config.json").read_bytes() == config_bytes
            assert STORE.read_bytes() == store_bytes
            assert (SECRETS / "local-authorization").read_bytes().strip() == auth
            direct_probe(auth, port)
            old_agent = pid(CORE[0])
            execute(["systemctl", "restart", CORE[0]])
            # Type=simple may report start before the HTTP listener binds.
            # Verify readiness, not merely systemctl's command completion.
            fixture.wait_for(lambda: subprocess.check_output(
                ["curl", "-q", "--noproxy", "*", "-fsS", "--max-time", "2",
                 f"http://127.0.0.1:{port}/healthz"], stderr=subprocess.DEVNULL),
                "local HTTP readiness after explicit Agent restart")
            assert pid(CORE[0]) not in (0, old_agent)
            assert_tunnel_disabled()
            direct_probe(auth, port)
            print("PASS same-listener Local switch preserves config/store/core PIDs; disabled Tunnel stays stopped after core restart", flush=True)
            execute(["/bin/bash", "-c", WRAPPER], env=env)
            wait_native_ready()
            before = tuple(pid(service) for service in CORE)
            with socket.socket() as listener:
                listener.bind(("127.0.0.1", 0))
                new_port = listener.getsockname()[1]
            assert new_port != port
            pace()
            execute([MANAGER, "configure-local"], env=dict(env, AI_SERVER_AGENT_PORT=str(new_port)))
            assert_tunnel_disabled()
            assert provider() == "local" and local_port() == new_port
            assert all(old != pid(service) for old, service in zip(before, CORE))
            assert STORE.read_bytes() == store_bytes
            direct_probe(auth, new_port)
            core_healthy()
            print("PASS changed Local port activates new listener and restarts core only when needed", flush=True)
            # Verify actual local purge instead of relying on the outer CI
            # cleanup's best-effort path. The remote fixture receives no CRUD.
            execute(["/usr/local/lib/ai-server-agent/uninstall.sh", "--purge"], env=env)
            assert not CONFIG.exists() and not UNIT.exists() and not RUNTIME.exists()
            assert pathlib.Path("/srv/ai-workspace").is_dir()
            assert subprocess.run(["id", "aiworker"], stdout=subprocess.DEVNULL).returncode == 0
            print("PASS purge removes owned Tunnel state and preserves workspace/aiworker", flush=True)
        finally:
            # Preserve original failure, and do not attempt --now on a
            # never-loaded unit. CI's outer cleanup handles core state.
            if operation_started:
                (workspace / "release").touch()
                # The worker command has its own bounded termination path.
                try:
                    if job is not None:
                        tool("job-stop-cleanup", "job_stop", {"job_id": job})
                except Exception:
                    print("Fixture job cleanup not verified; disposable runner owns remaining state.", flush=True)
            else:
                shutil.rmtree(workspace)
            if UNIT.exists():
                subprocess.run(["systemctl", "disable", TUNNEL], capture_output=True)
                if pid(TUNNEL) > 0:
                    subprocess.run(["systemctl", "stop", TUNNEL], capture_output=True)
            dropin = DROPIN / "99-asa35-fixture.conf"
            if dropin.exists():
                dropin.unlink()
                DROPIN.rmdir()
                subprocess.run(["systemctl", "daemon-reload"], check=True)

if __name__ == "__main__":
    main()
