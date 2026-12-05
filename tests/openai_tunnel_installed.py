#!/usr/bin/env python3
"""Disposable installed-systemd acceptance using the real manager and runtime.
The fixture substitutes only the upstream URL via an isolated systemd drop-in.
No OpenAI account or remote tunnel is used.
"""
import base64
import json
import os
import pathlib
import re
import stat
import shutil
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
BINARY = "/run/asa-trusted-source-bin/ai-server-agent"
TUNNEL = "ai-server-agent-tunnel.service"
CORE = ("ai-server-agent.service", "ai-server-agent-executor.service")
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
    assert pathlib.Path(BINARY).is_file(), "exact prebuilt candidate required"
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

            # A genuine worker job stays alive while the transport restarts.
            # Use a bounded test-only gate; never replay an uncertain call.
            job = tool("start-job", "start_job", {
                "workspace": str(workspace), "operation_id": "asa35-fixture-persistent",
                "program": {"executable": "/bin/bash", "args": ["-c",
                    "touch ready; while test ! -e release && test $SECONDS -lt 100; do sleep 0.1; done; test -e release || exit 9; head -c 300000 /dev/zero | tr '\\000' x"]},
            })["job_id"]
            assert job.isdigit()
            fixture.wait_for(lambda: (workspace / "ready").exists(), "worker started")
            before = tuple(pid(service) for service in CORE)
            execute([MANAGER, "repair"], env=env)
            assert before == tuple(pid(service) for service in CORE)
            inspect_runtime(auth)
            print("PASS repair preserves core PIDs and protected credential", flush=True)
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
            job = None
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
                legacy_env = dict(env, AI_SERVER_AGENT_UPDATE_CHANNEL="stable",
                                  AI_SERVER_AGENT_VERSION="v0.1.33", AI_SERVER_AGENT_REF="v0.1.33")
                legacy_env.pop("AI_SERVER_AGENT_BINARY", None)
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
            execute([MANAGER, "configure-local"], env=env)
            assert pid(TUNNEL) == 0 and provider() == "local"
            assert (SECRETS / "local-authorization").read_bytes().strip() == auth
            core_healthy()
            print("PASS switch to Local stops Runtime, retains configuration", flush=True)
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
            if job is not None:
                (workspace / "release").touch()
                # The worker command has its own bounded termination path.
                try:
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
