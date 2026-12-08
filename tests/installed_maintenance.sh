#!/usr/bin/env bash
# Installed maintenance acceptance. Only the disposable candidate CI host.
set -Eeuo pipefail
[ "$(id -u)" -ne 0 ] && [ "${GITHUB_ACTIONS:-}" = true ] &&
  [ "${ASA_DISPOSABLE_OPERATOR_ACCEPTANCE:-}" = 1 ] ||
  { echo 'Disposable installed acceptance required' >&2; exit 1; }
sudo systemctl is-active --quiet ai-server-agent.service
sudo systemctl is-active --quiet ai-server-agent-executor.service
sudo test ! -e /etc/systemd/system/ai-server-agent-maintenance.timer
sudo test ! -e /etc/systemd/system/ai-server-agent-maintenance.service
before="$(sudo systemctl show -p MainPID --value ai-server-agent.service ai-server-agent-executor.service)"
home="$(sudo jq -r '.state_dir' /etc/ai-server-agent/config.json)/worker-home"
cache="$home/.cache/ai-server-agent/go-task-caches"
id=go-run-ci-maintenance
entry="$cache/$id"
# Create only one abandoned task cache using the existing marker/lease contract.
sudo -u aiworker mkdir -p -m 0700 "$cache"
sudo -u aiworker mkdir -m 0700 "$entry" "$entry/data"
printf '{"version":1,"kind":"go-build","id":"%s","created_unix":%s}\n' "$id" "$(( $(date +%s)-7200 ))" |
  sudo -u aiworker tee "$entry/.agent-cache.json" >/dev/null
sudo -u aiworker touch "$entry/.agent-cache.lock" "$entry/data/artifact"
sudo -u aiworker chmod 0600 "$entry/.agent-cache.json" "$entry/.agent-cache.lock"
# Keep pressure-based shared/OS cleanup inert on this acceptance runner.
policy=(--max-used-percent=100 --min-free-mib=0 --go-cache-mib=0 --journal-mib=0)
report="$(sudo ai-server-agent-manage cleanup --dry-run "${policy[@]}")"
jq -e '.operation=="maintenance" and .apply==false and .managed_go_cache.eligible_entries>=1' <<<"$report" >/dev/null
sudo test -e "$entry/data/artifact"
sudo ai-server-agent-manage cleanup enable "${policy[@]}"
sudo systemctl is-enabled --quiet ai-server-agent-maintenance.timer
sudo systemctl is-active --quiet ai-server-agent-maintenance.timer
sudo grep -Fq 'ExecStart=/usr/local/sbin/ai-server-agent-manage cleanup --scheduled --max-used-percent=100 --min-free-mib=0 --go-cache-mib=0 --journal-mib=0' /etc/systemd/system/ai-server-agent-maintenance.service
# Run the same oneshot used by the daily timer, not a source-only mock.
sudo systemctl start ai-server-agent-maintenance.service
sudo test ! -e "$entry"
sudo journalctl -u ai-server-agent-maintenance.service --no-pager -o cat |
  grep -F '"operation":"maintenance"' >/dev/null
sudo ai-server-agent-manage cleanup disable
if sudo systemctl is-enabled --quiet ai-server-agent-maintenance.timer; then
  echo 'Maintenance timer still enabled' >&2; exit 1
fi
if sudo systemctl is-active --quiet ai-server-agent-maintenance.timer; then
  echo 'Maintenance timer still active' >&2; exit 1
fi
[ "$(sudo systemctl show -p MainPID --value ai-server-agent.service ai-server-agent-executor.service)" = "$before" ]
sudo test -e /srv/ai-workspace/lifecycle-workspace-sentinel
# The parent installed lifecycle test subsequently uninstalls the Agent
# and asserts the two owned maintenance units were removed.
printf 'INSTALLED_MAINTENANCE_PASS\n'
