#!/usr/bin/env bash
set -Eeuo pipefail

# Standalone lifecycle helpers stay safe for scripts: no ANSI unless TTY,
# always include a textual severity and preserve the command exit status.
cli_message(){
  local severity="$1" color="" message
  shift
  message="$(printf '%s' "$*" | LC_ALL=C tr -d '\000-\037\177')"
  if [ -t 1 ] && [ -z "${NO_COLOR:-}" ] && [ "${TERM:-dumb}" != dumb ]; then
    case "$severity" in
      SUCCESS) color=$'\033[32m' ;;
      WARNING) color=$'\033[33m' ;;
      ERROR) color=$'\033[31m' ;;
    esac
    printf '%s%s:%s %s\n' "$color" "$severity" $'\033[0m' "$message"
  else
    printf '[ai-server-agent] %s: %s\n' "$severity" "$message"
  fi
}
cli_error(){ cli_message ERROR "$*" >&2; }
cli_success(){ cli_message SUCCESS "$*"; }

[ "$(id -u)" -eq 0 ] || { cli_error "Run as root (for example: sudo bash uninstall.sh)."; exit 1; }
PURGE=0
[ "${1:-}" = "--purge" ] && PURGE=1

LIFECYCLE_LOCK_DIR=/run/lock/ai-server-agent
LIFECYCLE_LOCK="$LIFECYCLE_LOCK_DIR/management.lock"
acquire_lifecycle_lock(){
  command -v flock >/dev/null 2>&1 || { cli_error "flock is required for privileged lifecycle serialization"; exit 1; }
  [ ! -L "$LIFECYCLE_LOCK_DIR" ] || { cli_error "Refusing symlinked lifecycle lock directory: $LIFECYCLE_LOCK_DIR"; exit 1; }
  install -d -o root -g root -m 0700 "$LIFECYCLE_LOCK_DIR"
  chown root:root "$LIFECYCLE_LOCK_DIR"; chmod 0700 "$LIFECYCLE_LOCK_DIR"
  [ "$(stat -c '%u:%g:%a' "$LIFECYCLE_LOCK_DIR" 2>/dev/null)" = "0:0:700" ] || { cli_error "Lifecycle lock directory ownership/mode is unsafe"; exit 1; }
  [ ! -L "$LIFECYCLE_LOCK" ] || { cli_error "Refusing symlinked lifecycle lock: $LIFECYCLE_LOCK"; exit 1; }
  ( umask 077; : >> "$LIFECYCLE_LOCK" )
  [ -f "$LIFECYCLE_LOCK" ] && [ ! -L "$LIFECYCLE_LOCK" ] || { cli_error "Lifecycle lock is not a regular file"; exit 1; }
  chown root:root "$LIFECYCLE_LOCK"; chmod 0600 "$LIFECYCLE_LOCK"
  [ "$(stat -c '%u:%g:%a' "$LIFECYCLE_LOCK" 2>/dev/null)" = "0:0:600" ] || { cli_error "Lifecycle lock ownership/mode is unsafe"; exit 1; }
  if [ "$(readlink /proc/$$/fd/9 2>/dev/null || true)" = "$LIFECYCLE_LOCK" ]; then
    flock -n 9 || { cli_error "Another AI Server Agent management operation is already active. Retry after it finishes."; exit 1; }
    return 0
  fi
  exec 9>>"$LIFECYCLE_LOCK"
  flock -n 9 || { cli_error "Another AI Server Agent management operation is already active. Retry after it finishes."; exit 1; }
}

if [ "${AI_SERVER_AGENT_YES:-0}" != "1" ]; then
  [ -t 0 ] && [ -r /dev/tty ] || { cli_error 'Uninstall/purge confirmation requires a terminal. For an explicitly authorized scripted operation, use AI_SERVER_AGENT_YES=1.'; exit 1; }
  if [ "$PURGE" -eq 1 ]; then
    prompt='PURGE Agent-owned config, state, runtime, and aiagent/aibrowser identities? Workspace and aiworker are preserved. [y/N] '
  else
    prompt='Remove Agent services/binaries only, preserving config, state, users and workspace? [y/N] '
  fi
  ans=''
  IFS= read -r -p "$prompt" ans </dev/tty || exit 20
  [[ "$ans" =~ ^[Yy]$ ]] || { cli_message INFO 'Cancelled; no uninstall/purge started.'; exit 0; }
fi

acquire_lifecycle_lock

if ! active_jobs="$(systemctl list-units --type=service --state=activating,active,deactivating,reloading --no-legend --no-pager 'ai-job-*.service' 2>/dev/null)"; then
  cli_error "Unable to determine whether AI Server Agent persistent jobs are active; refusing uninstall."
  exit 1
fi
if [ -n "$(printf '%s\n' "$active_jobs" | sed '/^[[:space:]]*$/d')" ]; then
  cli_error "Active AI Server Agent persistent jobs exist; stop them before uninstall or purge to avoid orphaning host work."
  printf '%s\n' "$active_jobs" >&2
  exit 1
fi

# Do not orphan the optional integration or touch an externally managed
# same-name service. The remote OpenAI object is never deleted.
tunnel_unit=/etc/systemd/system/ai-server-agent-tunnel.service
if [ "$PURGE" -eq 0 ] &&
   { [ -e /etc/ai-server-agent/control/openai-tunnel-transaction ] ||
     [ -L /etc/ai-server-agent/control/openai-tunnel-transaction ]; }; then
  cli_error "Resolve the protected Tunnel transaction with Repair before safe uninstall."
  exit 1
fi
tunnel_uninstall_quiescent(){
  local state main control job
  state="$(systemctl show -p ActiveState --value ai-server-agent-tunnel.service)" || return 1
  case "$state" in inactive|failed) ;; *) return 1;; esac
  main="$(systemctl show -p MainPID --value ai-server-agent-tunnel.service)" || return 1
  control="$(systemctl show -p ControlPID --value ai-server-agent-tunnel.service)" || return 1
  job="$(systemctl show -p Job --value ai-server-agent-tunnel.service)" || return 1
  [ "$main" = 0 ] && [ "$control" = 0 ] && { [ -z "$job" ] || [ "$job" = 0 ]; }
}
tunnel_selected="$(jq -r '.active_provider // empty' /etc/ai-server-agent/managed.json 2>/dev/null || true)"
# A foreign unit must not interfere with ordinary removal if no managed
# binding selected it. An inconsistent selected binding needs reconciliation.
if [ "$tunnel_selected" = openai-tunnel ] || {
  [ -f "$tunnel_unit" ] && [ ! -L "$tunnel_unit" ] &&
    grep -Fxq '# AI Server Agent managed OpenAI Secure MCP Tunnel v1' "$tunnel_unit";
}; then
  if [ ! -e "$tunnel_unit" ] && [ ! -L "$tunnel_unit" ]; then
    # A failed/partial setup or safe-uninstalled configuration may have no
    # unit. Do not silently leave a loaded service behind.
    [ -z "$(systemctl show -p FragmentPath --value ai-server-agent-tunnel.service)" ] &&
      [ "$(systemctl show -p LoadState --value ai-server-agent-tunnel.service)" = not-found ] &&
      tunnel_uninstall_quiescent ||
      { cli_error "Managed Tunnel service has no owned unit file; reconcile before uninstall."; exit 1; }
  else
    [ -f "$tunnel_unit" ] && [ ! -L "$tunnel_unit" ] &&
      [ "$(stat -c '%u:%g:%a:%h' "$tunnel_unit")" = 0:0:644:1 ] &&
      grep -Fxq '# AI Server Agent managed OpenAI Secure MCP Tunnel v1' "$tunnel_unit" ||
      { cli_error "Unowned or unsafe Tunnel unit; left untouched. Reconcile the service before uninstall."; exit 1; }
    fragment="$(systemctl show -p FragmentPath --value ai-server-agent-tunnel.service)"
    { [ "$fragment" = "$tunnel_unit" ] || { [ -z "$fragment" ] && [ "$(systemctl show -p LoadState --value ai-server-agent-tunnel.service)" = not-found ] && tunnel_uninstall_quiescent; }; } ||
      { cli_error "Tunnel service resolves to a different unit; left untouched."; exit 1; }
    # A parser-rejected owned unit can be disabled even when systemd
    # refuses stop with "not loaded". Check processes and queued jobs.
    systemctl disable ai-server-agent-tunnel.service
    if ! tunnel_uninstall_quiescent; then systemctl stop ai-server-agent-tunnel.service; fi
    tunnel_uninstall_quiescent ||
      { cli_error "Tunnel shutdown was not verified."; exit 1; }
    case "$(systemctl is-enabled ai-server-agent-tunnel.service 2>/dev/null || true)" in disabled|static) ;; *) cli_error "Tunnel disable was not verified."; exit 1;; esac
    rm -f -- "$tunnel_unit"
    cli_message INFO "Owned OpenAI Tunnel service removed locally; remote Tunnel unchanged."
  fi
fi

# Optional maintenance units are created only by explicit cleanup enable.
# Remove only our own files, not a foreign unit with the same name. The
# lifecycle lock excludes an active installed maintenance manager here.
maintenance_marker='# AI Server Agent managed host maintenance v1'
for unit in ai-server-agent-maintenance.timer ai-server-agent-maintenance.service; do
  file="/etc/systemd/system/$unit"
  if [ ! -e "$file" ] && [ ! -L "$file" ]; then continue; fi
  if [ ! -f "$file" ] || [ -L "$file" ] ||
     [ "$(stat -c '%u:%g:%a:%h' "$file")" != 0:0:644:1 ] ||
     ! grep -Fxq "$maintenance_marker" "$file"; then
    cli_message WARNING "Unowned maintenance unit $unit left untouched."
    continue
  fi
  fragment="$(systemctl show -p FragmentPath --value "$unit")" ||
    { cli_error "Could not inspect maintenance unit $unit."; exit 1; }
  load="$(systemctl show -p LoadState --value "$unit")" ||
    { cli_error "Could not inspect maintenance unit load state $unit."; exit 1; }
  if [ "$fragment" != "$file" ] && { [ -n "$fragment" ] || [ "$load" != not-found ]; }; then
    cli_error "Maintenance unit $unit resolves to a different definition; reconcile before uninstall."
    exit 1
  fi
  if [ "$unit" = ai-server-agent-maintenance.timer ]; then systemctl disable "$unit"; fi
  if [ "$load" != not-found ]; then systemctl stop "$unit"; fi
  state="$(systemctl show -p ActiveState --value "$unit")"
  case "$state" in inactive|failed) ;; *) cli_error "Maintenance unit $unit is not quiescent."; exit 1;; esac
  rm -f -- "$file"
done

systemctl disable --now ai-server-agent.service ai-server-agent-executor.service 2>/dev/null || true
rm -f /etc/systemd/system/ai-server-agent.service /etc/systemd/system/ai-server-agent-executor.service
rm -f /usr/local/bin/ai-server-agent /usr/local/sbin/ai-server-agent-manage
rm -rf /usr/local/lib/ai-server-agent
systemctl daemon-reload

if [ "$PURGE" -eq 1 ]; then
  rm -rf /etc/ai-server-agent /var/lib/ai-server-agent /var/log/ai-server-agent /opt/ai-server-agent
  # aibrowser is an Agent-provisioned nologin identity, never the preserved
  # aiworker project account. Refuse to remove a mismatched external user.
  browser_identity="$(getent passwd aibrowser || true)"
  if [ -n "$browser_identity" ]; then
    IFS=: read -r _ _ _ _ _ browser_home browser_shell <<< "$browser_identity"
    [ "$browser_home" = /var/lib/ai-server-agent/browser-home ] &&
      [ "$browser_shell" = /usr/sbin/nologin ] || {
        cli_error 'Unexpected aibrowser account identity; refusing account removal.'
        exit 1
      }
    userdel aibrowser || { cli_error 'Could not remove Agent-owned aibrowser account.'; exit 1; }
  fi
  if getent group aibrowser >/dev/null 2>&1; then
    groupdel aibrowser || { cli_error 'Could not remove Agent-owned aibrowser group.'; exit 1; }
  fi
  userdel aiagent 2>/dev/null || true
  groupdel aiagent 2>/dev/null || true
  [ -f "$LIFECYCLE_LOCK" ] && [ ! -L "$LIFECYCLE_LOCK" ] && [ "$(stat -c '%u:%g:%a' "$LIFECYCLE_LOCK" 2>/dev/null)" = "0:0:600" ] || {
    cli_error "Lifecycle lock namespace was lost during purge; refusing to report a clean purge."
    exit 1
  }
  cli_success "Purged Agent-owned config, state, logs, optional runtimes, management helpers, and the aiagent/aibrowser service accounts/groups. Workspace /srv/ai-workspace and its aiworker account/group were intentionally preserved."
else
  cli_success "Agent services, binary, management command and /usr/local/lib/ai-server-agent (including optional adapter resources stored there) removed."
  cli_message INFO "Config, state, logs, /opt/ai-server-agent Browser runtime, users/groups and /srv/ai-workspace (aiworker) were preserved. Reinstall may require re-provisioning optional adapters; --purge also removes Agent-owned state/runtime."
fi
