#!/usr/bin/env bash
# Installed maintenance acceptance. Only the disposable candidate CI host.
set -Eeuo pipefail
# Hermetic native-system maintenance fixtures also run in installed acceptance.
# Override every native mutation with a local shell function; no sudo, snapd,
# package manager, journal or host filesystem operation is involved.
native_system_fixture(){ (
  set -Eeuo pipefail
  local root tmp scenario rc expected
  root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
  tmp="$(mktemp -d)"
  trap 'rm -rf -- "$tmp"' EXIT
  source <(sed -n '/^cleanup_root_pressure(){/,/^}/p; /^cleanup_snap_candidates(){/,/^}/p; /^cleanup_system(){/,/^}/p' "$root/manage.sh")
  local cleanup_max_used=80 cleanup_min_free=4096 cleanup_journal_mib=500
  df(){
    if [ "$1" = -Pk ]; then
      printf 'Filesystem 1024-blocks Used Available Capacity Mounted on\n'
      case "$scenario" in
        no-pressure|display-failure) printf 'fixture 100000000 10000000 90000000 10%% /\n';;
        pressure-failure)
          printf 'fixture 100000000 99000000 1000000 99%% /\n'
          printf 'fixture: df failed after producing output\n' >&2
          return 1;;
        apt-clears)
          if grep -Fxq 'apt clean' "$tmp/actions"; then
            printf 'fixture 100000000 10000000 90000000 10%% /\n'
          else
            printf 'fixture 100000000 90000000 10000000 90%% /\n'
          fi;;
        *) printf 'fixture 100000000 99000000 1000000 99%% /\n';;
      esac
    else
      printf 'fixture root filesystem\n'
      [ "$scenario" != display-failure ]
    fi
  }
  apt-get(){ printf 'apt %s\n' "$*" >> "$tmp/actions"; }
  snap(){
    local query count
    case "$*" in
      'list --all'|list)
        query="$*"
        printf 'snap %s\n' "$query" >> "$tmp/actions"
        count="$(grep -Fxc "snap $query" "$tmp/actions")"
        case "$scenario:$query:$count" in
          preview-failure:'list --all':*|recheck-failure:'list --all':2)
            printf 'fixture: snapd inventory unavailable\n' >&2
            return 1;;
          current-failure:list:*|current-preview-failure:list:*|current-recheck-failure:list:2)
            printf 'fixture: snapd current inventory unavailable\n' >&2
            return 1;;
        esac
        if [ "$scenario" = empty-inventory ] ||
           { [ "$scenario" = missing-current ] && [ "$query" = list ]; }; then
          printf 'No snaps are installed yet.\n' >&2
          return 0
        fi
        printf 'Name Version Rev Tracking Publisher Notes\n'
        # Current revision selection is independent of activity. For an
        # intentionally disabled package, both the historical and current
        # revision can carry disabled. Default list still returns current.
        case "$scenario" in
          sole-disabled|sole-disabled-preview)
            printf 'fixture 1 101 stable example disabled\n'
            return 0;;
          missing-current)
            printf 'fixture 1 101 stable example disabled\n'
            return 0;;
          instances)
            if [ "$query" = 'list --all' ]; then
              printf 'fixture_a 1 x101 stable example disabled\n'
            fi
            printf 'fixture_a 2 x102 stable example -\nfixture_b 1 x101 stable example disabled\n'
            return 0;;
        esac
        if [ "$count" -gt 1 ]; then
          case "$scenario" in
            revision-gone)
              printf 'fixture 2 102 stable example -\n'
              return 0;;
            revision-active|revision-now-current-disabled)
              if [ "$scenario" = revision-active ]; then
                printf 'fixture 1 101 stable example -\n'
              else
                printf 'fixture 1 101 stable example disabled\n'
              fi
              if [ "$query" = 'list --all' ]; then
                printf 'fixture 2 102 stable example disabled\n'
              fi
              return 0;;
          esac
        fi
        if [ "$query" = 'list --all' ]; then
          printf 'fixture 1 101 stable example disabled\n'
          if [ "$scenario" = recheck-failure ]; then
            printf 'fixture 0 100 stable example disabled\n'
          fi
        fi
        case "$scenario" in
          disabled-package|disabled-package-preview)
            printf 'fixture 2 102 stable example disabled,held\n';;
          *) printf 'fixture 2 102 stable example -\n';;
        esac;;
      'remove fixture --revision=101') printf 'snap remove 101\n' >> "$tmp/actions";;
      'remove fixture_a --revision=x101') printf 'snap remove fixture_a x101\n' >> "$tmp/actions";;
      *) printf 'unexpected snap arguments: %s\n' "$*" >&2; return 99;;
    esac
  }
  journalctl(){ printf 'journal %s\n' "$*" >> "$tmp/actions"; }
  check(){
    scenario="$1"; expected="$2"; shift 2
    : > "$tmp/actions"
    rc=0
    cleanup_system "$1" > "$tmp/output" 2>&1 || rc=$?
    shift
    [ "$rc" -eq "$expected" ] || {
      cat "$tmp/output" >&2
      printf 'native fixture %s: exit=%s want=%s\n' "$scenario" "$rc" "$expected" >&2
      return 1
    }
    printf '%s\n' "$@" | sed '/^$/d' > "$tmp/expected"
    diff -u "$tmp/expected" "$tmp/actions"
    printf 'native maintenance fixture: %s PASS\n' "$scenario"
  }
  check no-pressure 0 true
  check display-failure 1 true
  check pressure-failure 2 true
  grep -Fq 'fixture: df failed after producing output' "$tmp/output"
  grep -Fq 'Root filesystem pressure unavailable' "$tmp/output"
  check apt-clears 0 true 'apt clean'
  local -a inventory=('snap list --all' 'snap list')
  local -a journal=('journal --vacuum-size=500M')
  check disabled 0 true 'apt clean' "${inventory[@]}" "${inventory[@]}" 'snap remove 101' "${journal[@]}"
  check disabled-package 0 true 'apt clean' "${inventory[@]}" "${inventory[@]}" 'snap remove 101' "${journal[@]}"
  check instances 0 true 'apt clean' "${inventory[@]}" "${inventory[@]}" 'snap remove fixture_a x101' "${journal[@]}"
  check sole-disabled 0 true 'apt clean' "${inventory[@]}" "${journal[@]}"
  check missing-current 0 true 'apt clean' "${inventory[@]}" "${journal[@]}"
  check empty-inventory 0 true 'apt clean' "${inventory[@]}" "${journal[@]}"
  check revision-active 0 true 'apt clean' "${inventory[@]}" "${inventory[@]}" "${journal[@]}"
  check revision-gone 0 true 'apt clean' "${inventory[@]}" "${inventory[@]}" "${journal[@]}"
  check revision-now-current-disabled 0 true 'apt clean' "${inventory[@]}" "${inventory[@]}" "${journal[@]}"
  check recheck-failure 1 true 'apt clean' "${inventory[@]}" 'snap list --all' "${journal[@]}"
  grep -Fq 'fixture: snapd inventory unavailable' "$tmp/output"
  grep -Fq 'Snap inventory revalidation failed for fixture revision 101; skipped.' "$tmp/output"
  check current-failure 1 true 'apt clean' "${inventory[@]}" "${journal[@]}"
  grep -Fq 'Snap current-revision inventory unavailable; skipped.' "$tmp/output"
  check current-recheck-failure 1 true 'apt clean' "${inventory[@]}" "${inventory[@]}" "${journal[@]}"
  grep -Fq 'fixture: snapd current inventory unavailable' "$tmp/output"
  grep -Fq 'Snap inventory revalidation failed for fixture revision 101; skipped.' "$tmp/output"
  check preview 0 false "${inventory[@]}" 'journal --disk-usage'
  grep -Fxq 'fixture 101' "$tmp/output"
  check disabled-package-preview 0 false "${inventory[@]}" 'journal --disk-usage'
  grep -Fxq 'fixture 101' "$tmp/output"
  if grep -Fxq 'fixture 102' "$tmp/output"; then return 1; fi
  check sole-disabled-preview 0 false "${inventory[@]}" 'journal --disk-usage'
  if grep -Fxq 'fixture 101' "$tmp/output"; then return 1; fi
  check preview-failure 1 false 'snap list --all' 'journal --disk-usage'
  grep -Fq 'fixture: snapd inventory unavailable' "$tmp/output"
  check current-preview-failure 1 false "${inventory[@]}" 'journal --disk-usage'
  grep -Fq 'Snap current-revision inventory unavailable; skipped.' "$tmp/output"
  printf 'NATIVE_SYSTEM_MAINTENANCE_FIXTURE_PASS\n'
) }
if [ "${1:-}" = --native-fixture ]; then
  native_system_fixture
  exit
fi
[ "$(id -u)" -ne 0 ] && [ "${GITHUB_ACTIONS:-}" = true ] &&
  [ "${ASA_DISPOSABLE_OPERATOR_ACCEPTANCE:-}" = 1 ] ||
  { echo 'Disposable installed acceptance required' >&2; exit 1; }
native_system_fixture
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
# Exercise the real worker CLI and the same installed maintenance timer.
workspace="$(sudo jq -er '.workspace_dir' /etc/ai-server-agent/config.json)"
scratch_cli(){ sudo -u aiworker env HOME="$home" /usr/local/bin/ai-server-agent scratch "$@"; }
disposable="$(scratch_cli create --workspace "$workspace" --project ci --work maintenance --retain=0s)"
scratch_id="$(jq -er '.id' <<<"$disposable")"
scratch_path="$(jq -er '.path' <<<"$disposable")"
scratch_cli run --workspace "$workspace" --id "$scratch_id" -- sh -c 'printf "fixture" > "$AI_SERVER_AGENT_SCRATCH/artifact"'
scratch_cli release --workspace "$workspace" --id "$scratch_id" >/dev/null
pinned="$(scratch_cli create --workspace "$workspace" --project ci --work preserve --retain=0s)"
pinned_id="$(jq -er '.id' <<<"$pinned")"
pinned_path="$(jq -er '.path' <<<"$pinned")"
scratch_cli run --workspace "$workspace" --id "$pinned_id" -- sh -c 'printf "evidence" > "$AI_SERVER_AGENT_SCRATCH/artifact"'
scratch_cli pin --workspace "$workspace" --id "$pinned_id" >/dev/null
scratch_cli release --workspace "$workspace" --id "$pinned_id" >/dev/null
scratch_cli list --workspace "$workspace" --project ci --work maintenance |
  jq -e --arg id "$scratch_id" 'length==1 and .[0].id==$id and .[0].state=="released"' >/dev/null
# Keep pressure-based shared/OS cleanup inert on this acceptance runner.
policy=(--max-used-percent=100 --min-free-mib=0 --go-cache-mib=0 --journal-mib=0)
report="$(sudo ai-server-agent-manage cleanup --dry-run "${policy[@]}")"
jq -e '.operation=="maintenance" and .apply==false and .managed_go_cache.eligible_entries>=1' <<<"$report" >/dev/null
sudo test -e "$entry/data/artifact"
jq -e --arg id "$scratch_id" --arg pin "$pinned_id" 'any(.items[]; .resource_id==$id and .status=="eligible" and .size_measured==true) and any(.items[]; .resource_id==$pin and .reason=="pinned")' <<<"$report" >/dev/null
sudo test -e "$scratch_path/artifact"
sudo test -e "$pinned_path/artifact"
sudo ai-server-agent-manage cleanup enable "${policy[@]}"
sudo systemctl is-enabled --quiet ai-server-agent-maintenance.timer
sudo systemctl is-active --quiet ai-server-agent-maintenance.timer
sudo grep -Fq 'ExecStart=/usr/local/sbin/ai-server-agent-manage cleanup --scheduled --max-used-percent=100 --min-free-mib=0 --go-cache-mib=0 --journal-mib=0' /etc/systemd/system/ai-server-agent-maintenance.service
# Run the same oneshot used by the daily timer, not a source-only mock.
sudo systemctl start ai-server-agent-maintenance.service
sudo test ! -e "$entry"
sudo test ! -e "$scratch_path"
sudo test -e "$pinned_path/artifact"
scratch_cli unpin --workspace "$workspace" --id "$pinned_id" >/dev/null
sudo ai-server-agent-manage cleanup --apply "${policy[@]}" >/dev/null
sudo test ! -e "$pinned_path"
printf 'INSTALLED_MANAGED_SCRATCH_PASS\n'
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
