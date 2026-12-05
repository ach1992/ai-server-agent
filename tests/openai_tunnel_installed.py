#!/usr/bin/env python3
"""Disposable installed-systemd acceptance; only the upstream URL is replaced.
Run after a fresh local install in native CI, never on an occupied host.
The synthetic control plane never communicates with OpenAI.
"""
import json
import os
import pathlib
import stat
import subprocess
import tempfile

import openai_tunnel_native as fixture

CONFIG = pathlib.Path("/etc/ai-server-agent")
UNIT = pathlib.Path("/etc/systemd/system/ai-server-agent-tunnel.service")
SECRETS = CONFIG / "control/openai-tunnel"
TUNNEL = "ai-server-agent-tunnel"
WRAPPER = r"""
set -Eeuo pipefail
export AI_SERVER_AGENT_MANAGE_LIBRARY_ONLY=1
source /usr/local/lib/ai-server-agent/manage.sh
# Preserve the real manager, service generator, credential handoff and
# checks; only substitute the test-owned loopback control plane URL.
original="$(declare -f tunnel_write_unit)"
eval "${original/tunnel_write_unit/tunnel_write_unit_real}"
tunnel_write_unit(){
  tunnel_write_unit_real "$@" || return
  sed -i "s|--control-plane.base-url=https://api.openai.com|--control-plane.base-url=http://127.0.0.1:$ASA_FIXTURE_PORT|" "$TUNNEL_UNIT"
}
case "$1" in
  configure) configure_openai_tunnel ;;
  repair) repair ;;
  switch) configure_local ;;
  *) exit 2 ;;
esac
"""

def pid(name):
    return int(subprocess.check_output(
        ["systemctl", "show", "-p", "MainPID", "--value", name + ".service"]).strip())

def manager(action, env):
    result = subprocess.run(["/bin/bash", "-c", WRAPPER, "fixture", action],
                            env=env, stdout=subprocess.PIPE,
                            stderr=subprocess.STDOUT, timeout=230)
    if result.returncode:
        # Never print an unclassified credential or response body.
        print(f"FAILED installed manager action {action}: exit {result.returncode}", flush=True)
        raise RuntimeError("installed manager operation failed")

def main():
    assert os.geteuid() == 0 and os.environ.get("ASA_DISPOSABLE_TUNNEL_ACCEPTANCE") == "1"
    assert not UNIT.exists(), "requires fresh local installation"
    assert json.loads((CONFIG / "managed.json").read_text()).get("active_provider") != "openai-tunnel"
    with tempfile.TemporaryDirectory(prefix="asa35-", dir="/root") as tmp, fixture.server() as port:
        key = pathlib.Path(tmp) / "key"
        key.write_text(fixture.KEY + "\n")
        key.chmod(0o600)
        env = dict(os.environ, AI_SERVER_AGENT_TUNNEL_ID=fixture.TID,
                   AI_SERVER_AGENT_TUNNEL_KEY_FILE=str(key), ASA_FIXTURE_PORT=str(port),
                   NO_COLOR="1")
        try:
            manager("configure", env)
            process = pid(TUNNEL)
            assert process > 0
            auth = (SECRETS / "local-authorization").read_bytes().strip()
            assert auth.startswith(b"Bearer ")
            for path in (SECRETS / "runtime-key", SECRETS / "local-authorization"):
                info = path.stat()
                assert info.st_uid == 0 and stat.S_IMODE(info.st_mode) == 0o600
            proc = pathlib.Path(f"/proc/{process}")
            uid = next(line for line in (proc / "status").read_text().splitlines()
                       if line.startswith("Uid:")).split()[1]
            assert int(uid) != 0
            assert fixture.listening_sockets(process) == []
            for path in (UNIT, CONFIG / "managed.json", proc / "cmdline", proc / "environ"):
                data = path.read_bytes()
                assert fixture.KEY.encode() not in data and auth not in data
            with fixture.LOCK:
                fixture.commands.append(fixture.command("installed-valid", "initialize"))
            receipt = fixture.wait_for(lambda: fixture.responses.get("installed-valid"),
                                       "real Agent initialize")
            assert receipt["resp_code"] == 200
            assert receipt["resp_json"]["result"]["serverInfo"]["name"] == "ai-server-agent"
            with fixture.LOCK:
                fixture.commands.append(fixture.command("installed-denied", "initialize",
                                                       "Bearer invalid"))
            assert fixture.wait_for(lambda: fixture.responses.get("installed-denied"),
                                    "invalid bearer")["resp_code"] == 401
            print("PASS installed Agent/native Runtime: poll, authenticated MCP, rejection, nonroot, no TCP listener", flush=True)
            before = (pid("ai-server-agent"), pid("ai-server-agent-executor"))
            manager("repair", env)
            assert before == (pid("ai-server-agent"), pid("ai-server-agent-executor"))
            assert auth == (SECRETS / "local-authorization").read_bytes().strip()
            log = subprocess.check_output(["journalctl", "-u", TUNNEL + ".service", "--no-pager"])
            assert fixture.KEY.encode() not in log and auth not in log
            print("PASS repair preserves Agent and Executor PIDs; no secret in service journal", flush=True)
            manager("switch", env)
            assert pid(TUNNEL) == 0 and (SECRETS / "runtime-key").exists()
            print("PASS switch to Local stops Runtime, retains protected configuration", flush=True)
        finally:
            if UNIT.exists():
                subprocess.run(["systemctl", "disable", "--now", TUNNEL + ".service"],
                               stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=True)

if __name__ == "__main__":
    main()
