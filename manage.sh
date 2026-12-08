#!/usr/bin/env bash
set -Eeuo pipefail

CONFIG_DIR="/etc/ai-server-agent"
CONFIG_FILE="$CONFIG_DIR/config.json"
STATE_DIR="/var/lib/ai-server-agent"
CONTROL_DIR="$CONFIG_DIR/control"
INSTALL_STATE="$CONTROL_DIR/install-state.json"
MANAGED_STATE="$CONFIG_DIR/managed.json"
TLS_DIR="$CONFIG_DIR/tls"
AUTH_HEADER_FILE="$CONFIG_DIR/mcp.authorization"
CREDENTIAL_STORE="$CONFIG_DIR/mcp-credentials.json"
LIB_DIR="/usr/local/lib/ai-server-agent"
UPDATE_HELPER="$LIB_DIR/update.sh"
UNINSTALL_HELPER="$LIB_DIR/uninstall.sh"
AGENT_USER="aiagent"
DEFAULT_PORT=3210
CF_API="https://api.cloudflare.com/client/v4"
CF_TOKEN=""
CF_TXN_STATE="$CONTROL_DIR/cloudflare-transaction.json"
CF_PENDING_KIND=""
CF_PENDING_ZONE=""
CF_PENDING_HOST=""
CF_PENDING_VALUE=""
CF_PENDING_PHASE=""
CF_PENDING_MARKER=""
CF_PENDING_FINGERPRINT=""
CF_TXN_PHASE="prepared"
CF_TXN_BACKUP_DIR="$CONTROL_DIR/cloudflare-transaction-backup"
CF_TXN_BACKUP_READY=false
MANAGEMENT_LOCK="/run/lock/ai-server-agent/management.lock"
MANAGEMENT_LOCK_FD=""
CF_RESULT_DNS_FINGERPRINT=""
CF_RESULT_ORIGIN_FINGERPRINT=""
CF_RESULT_SSL_FINGERPRINT=""
CF_COMMIT_HOST=""
CF_COMMIT_PORT=""
CF_COMMIT_ZONE_ID=""
CF_COMMIT_ZONE_NAME=""
CF_COMMIT_DNS_ID=""
CF_COMMIT_DNS_OWNED=false
CF_COMMIT_ORIGIN_RULESET_ID=""
CF_COMMIT_ORIGIN_RULE_ID=""
CF_COMMIT_SSL_RULESET_ID=""
CF_COMMIT_SSL_RULE_ID=""
CF_COMMIT_CERT_ID=""
CF_COMMIT_DNS_FINGERPRINT=""
CF_COMMIT_ORIGIN_FINGERPRINT=""
CF_COMMIT_SSL_FINGERPRINT=""

# The installed wrapper validates both protected management modules.
source "$(dirname -- "${BASH_SOURCE[0]}")/tunnel.sh"

ui_width(){
  local width="${COLUMNS:-}"
  if ! [[ "$width" =~ ^[0-9]+$ ]]; then width=""; fi
  if [ -z "$width" ] && command -v tput >/dev/null 2>&1 && [ -t 1 ]; then
    width="$(tput cols 2>/dev/null || true)"
  fi
  [[ "$width" =~ ^[0-9]+$ ]] || width=96
  [ "$width" -lt 40 ] && width=40
  [ "$width" -gt 100 ] && width=100
  printf '%s\n' "$width"
}

# Text from config/provider/user input is data, never terminal formatting.
ui_strip_controls(){
  printf '%s' "$1" | LC_ALL=C tr '\000-\037\177' ' '
}
ui_wrap(){
  local indent="$1" text="$2" width="${3:-}" line word
  local -a words=()
  [ -n "$width" ] || width="$(ui_width)"
  text="$(ui_strip_controls "$text")"
  read -r -a words <<<"$text"
  line="$indent"
  if [ "${#words[@]}" -eq 0 ]; then
    printf '%s\n' "$indent"
    return 0
  fi
  local available=$((width - ${#indent}))
  [ "$available" -gt 0 ] || available=1
  for word in "${words[@]}"; do
    # A long URL/path/identifier must not overrun a narrow console.
    while [ "${#word}" -gt "$available" ]; do
      if [ "${#line}" -gt "${#indent}" ]; then
        printf '%s\n' "$line"
        line="$indent"
      fi
      printf '%s%s\n' "$indent" "${word:0:available}"
      word="${word:available}"
    done
    if [ "${#line}" -gt "${#indent}" ] && [ $((${#line} + 1 + ${#word})) -gt "$width" ]; then
      printf '%s\n' "$line"
      line="$indent$word"
    elif [ "${#line}" -eq "${#indent}" ]; then
      line+="$word"
    else
      line+=" $word"
    fi
  done
  printf '%s\n' "$line"
}

log(){
  if [ -t 1 ]; then
    local line first=1
    while IFS= read -r line; do
      if [ "$first" = 1 ]; then
        printf '%sINFO%s  %s\n' "${CYAN:-}" "${RESET:-}" "${line:6}"
        first=0
      else
        printf '%s\n' "$line"
      fi
    done < <(ui_wrap '      ' "$*")
  else
    printf '[ai-server-agent] %s\n' "$(ui_strip_controls "$*")"
  fi
}
warn(){
  if [ -t 2 ]; then
    printf '\n%s%sWARNING%s\n' "${YELLOW:-}" "${BOLD:-}" "${RESET:-}" >&2
    ui_wrap '  ' "$*" >&2
    printf '\n' >&2
  else
    printf '[ai-server-agent] WARNING: %s\n' "$(ui_strip_controls "$*")" >&2
  fi
}
die(){
  if [ -t 2 ]; then
    printf '\n%s%sERROR%s\n' "${RED:-}" "${BOLD:-}" "${RESET:-}" >&2
    ui_wrap '  ' "$*" >&2
    printf '\n' >&2
  else
    printf '[ai-server-agent] ERROR: %s\n' "$(ui_strip_controls "$*")" >&2
  fi
  exit 1
}
need_root(){ [ "$(id -u)" -eq 0 ] || die "Run as root (for example: sudo ai-server-agent-manage)."; }
need_cmd(){ command -v "$1" >/dev/null 2>&1 || die "$1 is required. Run the installer/update repair path first."; }

acquire_management_lock(){
  [ -n "${MANAGEMENT_LOCK_FD:-}" ] && return 0
  need_cmd flock
  local lock_dir
  lock_dir="$(dirname "$MANAGEMENT_LOCK")"
  [ ! -L "$lock_dir" ] || die "Refusing symlinked lifecycle lock directory."
  install -d -o root -g root -m 0700 "$lock_dir" || die "Could not secure lifecycle lock directory."
  [ "$(stat -c '%u:%g:%a' "$lock_dir")" = "0:0:700" ] || die "Unsafe lifecycle lock directory."
  [ ! -L "$MANAGEMENT_LOCK" ] || die "Refusing symlinked management lock."
  ( umask 077; : >> "$MANAGEMENT_LOCK" ) || die "Could not create lifecycle lock."
  [ -f "$MANAGEMENT_LOCK" ] && [ ! -L "$MANAGEMENT_LOCK" ] || die "Unsafe lifecycle lock file."
  chown root:root "$MANAGEMENT_LOCK" || die "Could not secure lifecycle lock owner."
  chmod 0600 "$MANAGEMENT_LOCK" || die "Could not secure lifecycle lock mode."
  [ "$(stat -c '%u:%g:%a' "$MANAGEMENT_LOCK")" = "0:0:600" ] || die "Unsafe lifecycle lock mode."
  if [ "$(readlink /proc/$$/fd/9 2>/dev/null || true)" = "$MANAGEMENT_LOCK" ]; then
    MANAGEMENT_LOCK_FD=9
    flock -n 9 || die "Another lifecycle operation is active."
    return 0
  fi
  exec {MANAGEMENT_LOCK_FD}>>"$MANAGEMENT_LOCK" || die "Could not open lifecycle lock."
  flock -n "$MANAGEMENT_LOCK_FD" || die "Another lifecycle operation is active."

}


if [ -t 1 ] && [ -z "${NO_COLOR:-}" ] && [ "${TERM:-dumb}" != dumb ]; then
  BOLD=$'\033[1m'; DIM=$'\033[2m'; GREEN=$'\033[32m'; CYAN=$'\033[36m'; YELLOW=$'\033[33m'; RED=$'\033[31m'; RESET=$'\033[0m'
else
  BOLD=""; DIM=""; GREEN=""; CYAN=""; YELLOW=""; RED=""; RESET=""
fi

# Clear only interactive terminals; never print untrusted control sequences.
ui_safe_value(){
  local value
  # Remove terminal controls rather than executing user-controlled escapes.
  # Bash substring slicing is character-aware on UTF-8 shells.
  value="$(ui_strip_controls "$1")"
  if [ "${#value}" -gt 180 ]; then value="${value:0:177}..."; fi
  printf '%s' "$value"
}
ui_height(){
  local lines="${LINES:-}"
  if ! [[ "$lines" =~ ^[0-9]+$ ]]; then lines=""; fi
  if [ -z "$lines" ] && [ -t 1 ] && command -v tput >/dev/null 2>&1; then
    lines="$(tput lines 2>/dev/null || true)"
  fi
  [[ "$lines" =~ ^[0-9]+$ ]] || lines=24
  printf '%s\n' "$lines"
}
ui_section(){
  if [ "${UI_COMPACT:-0}" = 1 ]; then
    printf '%s%s%s%s\n' "$CYAN" "$BOLD" "$1" "$RESET"
  else
    printf '\n%s%s%s%s\n' "$CYAN" "$BOLD" "$1" "$RESET"
  fi
}
ui_detail(){
  ui_wrap "  $(printf '%-12s' "$1") " "$(ui_safe_value "$2")"
}
# The same numbering, spacing and severity meanings on every menu.
ui_option(){
  local number="$1" label="$2" intent="${3:-normal}" color="$CYAN" line first=1
  case "$intent" in
    destructive) color="$RED" ;;
    caution) color="$YELLOW" ;;
    navigation) color="$DIM" ;;
  esac
  while IFS= read -r line; do
    if [ "$first" = 1 ]; then
      printf '  %s%2s)%s %s\n' "$color" "$number" "$RESET" "${line#      }"
      first=0
    else
      printf '%s\n' "$line"
    fi
  done < <(ui_wrap '      ' "$label")
}
ui_notice(){
  local kind="$1" message="$2" color="$CYAN"
  case "$kind" in
    success) color="$GREEN" ;;
    warning) color="$YELLOW" ;;
    error) color="$RED" ;;
  esac
  printf '\n%s%s%s:%s\n' "$color" "$BOLD" "${kind^^}" "$RESET"
  ui_wrap '  ' "$message"
  printf '\n'
}
# An interrupted interactive prompt must keep the enclosing menu alive;
# standalone noninteractive CLI subcommands keep their original signal model.
ui_enable_menu_interrupt(){
  UI_SIGINT_CAUGHT=0
  trap 'UI_SIGINT_CAUGHT=1' INT
}
ui_read_choice(){
  local dest="$1" prompt="$2" answer
  UI_SIGINT_CAUGHT=0
  if IFS= read -r -p "$prompt" answer </dev/tty; then
    printf -v "$dest" '%s' "$answer"
    return 0
  fi
  if [ "${UI_SIGINT_CAUGHT:-0}" = 1 ]; then
    ui_notice info 'Input cancelled (Ctrl+C); no operation started.'
    return 130
  fi
  return 1
}
# Read-only views are interruptible in flight. State-changing functions may
# be midway through a local commit, service restart, or remote Cloudflare
# transaction, so they must finish or roll back without SIGINT interruption.
# Safe cancellation of those actions is offered at interactive inputs.
# Children retain strict errexit; never call transactional functions in if/&&.
ui_menu_action(){
  local rc had_errexit=0 protected=1
  case "$1" in
    status|runtime_show|profile_show|credential_status|chatgpt_setup) protected=0 ;;
  esac
  case $- in *e*) had_errexit=1 ;; esac
  UI_LAST_ACTION_OK=0
  UI_SIGINT_CAUGHT=0
  if [ "$protected" = 1 ]; then
    ui_notice warning 'Protected change: use Back/No at prompts to cancel. Once writes/restarts begin, Ctrl+C cannot safely interrupt; wait for success or verified recovery.'
  fi
  set +e
  if [ "$protected" = 1 ]; then
    ( trap '' INT; set -Eeuo pipefail; "$@" )
  else
    ( trap - INT; set -Eeuo pipefail; "$@" )
  fi
  rc=$?
  if [ "$had_errexit" = 1 ]; then set -e; fi
  case "$rc" in
    0) UI_LAST_ACTION_OK=1 ;;
    20) ui_notice info 'Operation deferred/cancelled (exit 20). Check the result above; if a change had started, verify its final state before retrying.' ;;
    130)
      if [ "$protected" = 0 ] && [ "${UI_SIGINT_CAUGHT:-0}" = 1 ]; then
        ui_notice info 'Read-only operation interrupted (Ctrl+C); returned to the menu.'
      else
        ui_notice error 'Action ended unexpectedly (exit 130). Inspect the operation result and any affected state before retrying.'
      fi ;;
    *) ui_notice error "Action failed (exit $rc). The menu remains available. Inspect the message above before retrying." ;;
  esac
  return 0
}
ui_cancel_requested(){
  case "$1" in b|B|back|Back|BACK) return 0 ;; *) return 1 ;; esac
}

header(){
  local width identity channel version ref label profile connection host port
  width="$(ui_width)"
  UI_COMPACT=0
  if [ "$(ui_height)" -lt 29 ] || [ "$width" -lt 55 ]; then UI_COMPACT=1; fi
  if [ -t 1 ] && [ -z "${NO_COLOR:-}" ] && [ "${TERM:-dumb}" != dumb ]; then printf '\033[H\033[2J'; fi
  identity="$(installed_identity)"
  IFS='|' read -r channel version ref <<<"$identity"
  case "$channel" in
    stable) version="Stable $version" ;;
    source) version="Source ${ref:0:12}" ;;
    *) version="Unknown (inspect Status)" ;;
  esac
  label="$(config_get server_label)"
  profile="$(config_get environment_profile)"
  host="$(managed_get '.hostname')"
  port="$(current_port)"
  if tunnel_active; then
    connection="OpenAI Secure MCP Tunnel (local :$port)"
  elif [ "$(current_mode)" = public ] && [ -n "$host" ]; then
    connection="Public HTTPS: https://$host/mcp"
  elif [ "$(current_mode)" = public ]; then
    connection="Public listener, port $port (check TLS/domain)"
  else
    if [ "$UI_COMPACT" = 1 ]; then
      connection="Local: 127.0.0.1:$port"
    else
      connection="Local/private: 127.0.0.1:$port (tunnel or SSH)"
    fi
  fi
  printf '%sAI Server Agent%s  %sManagement console%s\n' "$BOLD" "$RESET" "$DIM" "$RESET"
  printf '%*s\n' "$width" '' | tr ' ' '-'
  ui_detail 'Repository' 'ach1992/ai-server-agent'
  ui_detail 'Build' "$version"
  ui_detail 'Server' "${label:-$(hostname -s 2>/dev/null || printf 'unknown')} (${profile:-development})"
  ui_detail 'Connection' "$connection"
  if [ "$UI_COMPACT" != 1 ]; then
    printf '%*s\n' "$width" '' | tr ' ' '-'
  fi
}

pause(){
  if ui_has_interactive_tty; then read -r -p "Press Enter to continue... " _ </dev/tty || true; fi
}

confirm(){
  local prompt="$1" default="${2:-no}" ans=""
  prompt="$(ui_strip_controls "$prompt")"
  if ! ui_has_interactive_tty; then
    [ "$default" = "yes" ]
    return
  fi
  if [ "$default" = "yes" ]; then
    if ! read -r -p "$prompt [Y/n]: " ans </dev/tty; then
      # Interrupted/EOF confirmation is a refusal; caller reports cancellation.
      return 1
    fi
    case "$ans" in ''|y|Y|yes|YES) return 0 ;; *) return 1 ;; esac
  else
    if ! read -r -p "$prompt [y/N]: " ans </dev/tty; then
      # Interrupted/EOF confirmation is a refusal; caller reports cancellation.
      return 1
    fi
    case "$ans" in y|Y|yes|YES) return 0 ;; *) return 1 ;; esac
  fi
}

# /dev/tty may have readable mode bits without a controlling terminal.
# Accept piped installers that still have a live terminal on stdout/stderr;
# never prompt when all three standard descriptors are non-TTY.
ui_has_interactive_tty(){
  [ -r /dev/tty ] || return 1
  { [ -t 0 ] || [ -t 1 ] || [ -t 2 ]; } || return 1
  ( : </dev/tty ) 2>/dev/null
}
prompt_value(){
  local prompt="$1" default="${2:-}" value
  prompt="$(ui_strip_controls "$prompt")"
  default="$(ui_strip_controls "$default")"
  ui_has_interactive_tty || die "Interactive input requires a terminal. Use the documented AI_SERVER_AGENT_* variables for automation."
  if [ -n "$default" ]; then
    read -r -p "$prompt [$default] (b=cancel): " value </dev/tty
    if ui_cancel_requested "$value"; then
      printf 'Cancelled at input prompt; no operation committed.\n' >&2
      return 20
    fi
    printf '%s\n' "${value:-$default}"
  else
    read -r -p "$prompt (b=cancel): " value </dev/tty
    if ui_cancel_requested "$value"; then
      printf 'Cancelled at input prompt; no operation committed.\n' >&2
      return 20
    fi
    printf '%s\n' "$value"
  fi
}

json_get(){
  local file="$1" expr="$2"
  [ -s "$file" ] || return 0
  jq -r "$expr // empty" "$file" 2>/dev/null || true
}

config_get(){ json_get "$CONFIG_FILE" ".${1}"; }
managed_get(){ json_get "$MANAGED_STATE" "$1"; }

current_port(){
  local listen
  listen="$(config_get listen_address)"
  case "${listen##*:}" in ''|*[!0-9]*) printf '%s\n' "$DEFAULT_PORT" ;; *) printf '%s\n' "${listen##*:}" ;; esac
}

current_mode(){
  local listen
  listen="$(config_get listen_address)"
  case "$listen" in 0.0.0.0:*) printf 'public\n' ;; *) printf 'local\n' ;; esac
}

installed_identity(){
  local json channel version ref track_ref
  if [ ! -e "$INSTALL_STATE" ]; then printf 'unknown|unknown|\n'; return 0; fi
  if [ ! -f "$INSTALL_STATE" ] || [ -L "$INSTALL_STATE" ] || [ "$(stat -c '%s' "$INSTALL_STATE" 2>/dev/null || printf 999999)" -gt 4096 ]; then
    warn "Install identity metadata is invalid; refusing to execute or trust it."
    printf 'unknown|unknown|\n'
    return 0
  fi
  json="$(cat -- "$INSTALL_STATE" 2>/dev/null || true)"
  if ! jq -e 'type=="object" and (keys|sort)==["channel","ref","track_ref","version"] and (.channel|type)=="string" and (.version|type)=="string" and (.ref|type)=="string" and (.track_ref|type)=="string"' >/dev/null 2>&1 <<<"$json"; then
    warn "Install identity metadata has an invalid schema; refusing to trust it."
    printf 'unknown|unknown|\n'
    return 0
  fi
  channel="$(jq -r '.channel' <<<"$json")"; version="$(jq -r '.version' <<<"$json")"; ref="$(jq -r '.ref' <<<"$json")"; track_ref="$(jq -r '.track_ref' <<<"$json")"
  case "$channel" in
    stable)
      if ! [[ "$version" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || [ "$ref" != "$version" ] || [ "$track_ref" != "$version" ]; then
        warn "Stable install identity metadata is inconsistent; refusing to trust it."
        printf 'unknown|unknown|\n'; return 0
      fi
      ;;
    source)
      if [ "$version" != source ] || ! [[ "$ref" =~ ^([0-9a-f]{40}|binary)$ ]] || ! [[ "$track_ref" =~ ^[A-Za-z0-9._/-]+$|^[0-9a-fA-F]{40}$ ]]; then
        warn "Source install identity metadata is invalid; refusing to trust it."
        printf 'unknown|unknown|\n'; return 0
      fi
      ;;
    *) warn "Install identity channel is invalid; refusing to trust it."; printf 'unknown|unknown|\n'; return 0 ;;
  esac
  printf '%s|%s|%s\n' "$channel" "$version" "$ref"
}

write_config(){
  local mode="$1" port="$2" cert="$3" key="$4" bind tmp
  [ -s "$CONFIG_FILE" ] || die "Agent config is missing: $CONFIG_FILE"
  [[ "$port" =~ ^[0-9]+$ ]] && [ "$port" -ge 1024 ] && [ "$port" -le 65535 ] || die "Port must be between 1024 and 65535."
  case "$mode" in local) bind="127.0.0.1:$port" ;; public) bind="0.0.0.0:$port" ;; *) die "Invalid mode: $mode" ;; esac
  if [ "$mode" = "public" ]; then
    [ -r "$cert" ] && [ -r "$key" ] || die "Public mode requires a readable certificate and private key."
  fi
  tmp="$(mktemp)"
  jq --arg listen "$bind" --arg cert "$cert" --arg key "$key" \
    '.listen_address=$listen | .tls_cert_file=$cert | .tls_key_file=$key' "$CONFIG_FILE" > "$tmp"
  install -o root -g "$AGENT_USER" -m 0640 "$tmp" "$CONFIG_FILE"
  rm -f "$tmp"
}

restart_and_verify_local(){
  local port
  port="$(current_port)"
  # Bash errexit is suppressed when this helper is called from an if/&&
  # condition. Always check restart itself: a failed systemctl command may
  # leave the *old* services active with a healthy endpoint, which is NOT
  # proof the new runtime configuration has been applied.
  systemctl restart ai-server-agent-executor.service ai-server-agent.service || return 1
  sleep 1
  systemctl is-active --quiet ai-server-agent-executor.service || return 1
  systemctl is-active --quiet ai-server-agent.service || return 1
  if [ -n "$(config_get tls_cert_file)" ]; then
    curl -kfsS "https://127.0.0.1:$port/healthz" >/dev/null
  else
    curl -fsS "http://127.0.0.1:$port/healthz" >/dev/null
  fi
}

# Operational settings are managed locally as root through the existing
# lifecycle lock. They are never exposed as an unauthenticated MCP mutation.
RUNTIME_BINARY="/usr/local/bin/ai-server-agent"

runtime_setting_allowed(){
  case "${1:-}" in
    http_read_header_timeout_seconds|http_idle_timeout_seconds|command_timeout_seconds|workspace_file_timeout_seconds|text_fallback_bytes|sync_output_spool_mib|transfer_staging_mib|transfer_session_ttl_seconds|transfer_active_sessions|worker_command_slots|worker_admission_wait_seconds|persistent_task_slots|persistent_service_slots|job_capture_mib|job_retained_sets|stdio_session_slots|browser_concurrent_slots) return 0 ;;
    *) return 1 ;;
  esac
}
runtime_config_safe(){
  [ -f "$CONFIG_FILE" ] && [ ! -L "$CONFIG_FILE" ] || die "Runtime configuration is missing or unsafe."
  [ "$(stat -c '%u:%a' "$CONFIG_FILE")" = "0:640" ] || die "Runtime configuration must be root-owned and mode 0640."
}
runtime_binary_safe(){
  [ -f "$RUNTIME_BINARY" ] && [ ! -L "$RUNTIME_BINARY" ] && [ -x "$RUNTIME_BINARY" ] || die "Installed Agent executable is missing or unsafe."
  [ "$(stat -c '%u' "$RUNTIME_BINARY")" = 0 ] || die "Installed Agent executable must be root-owned."
  [ -z "$(find "$RUNTIME_BINARY" -maxdepth 0 -perm /022 -print)" ] || die "Installed Agent executable must not be group/other writable."
}
runtime_pending_backup(){
  find "$CONFIG_DIR" -maxdepth 1 -name '.runtime-old.*' -print -quit
}
runtime_show(){
  runtime_config_safe
  runtime_binary_safe
  if [ -n "$(runtime_pending_backup)" ]; then
    warn "A previous runtime change left protected rollback state. Inspect it and reconcile the installed config/services before new changes."
  fi
  local width
  width="$(ui_width)"
  printf '%sRuntime settings%s\n' "$BOLD" "$RESET"
  ui_wrap '  ' 'Current values are shown as key=value.' "$width"
  ui_wrap '  ' 'Changes apply only after a verified Agent + Executor restart.' "$width"
  printf '\n'
  COLUMNS="$width" "$RUNTIME_BINARY" -config "$CONFIG_FILE" runtime-settings
}

runtime_menu(){
  ui_has_interactive_tty || die "Interactive runtime settings require a terminal."
  while true; do
    header
    ui_section 'Execution capacity'
    local worker tasks services sessions browsers choice key value
    worker="$(config_get runtime.worker_command_slots)"
    tasks="$(config_get runtime.persistent_task_slots)"
    services="$(config_get runtime.persistent_service_slots)"
    sessions="$(config_get runtime.stdio_session_slots)"
    browsers="$(config_get runtime.browser_concurrent_slots)"
    case "${worker:-0}" in
      0) worker='Automatic: effective CPUs (max 64), no idle jobs' ;;
      *) worker="$worker simultaneous commands" ;;
    esac
    ui_detail 'Commands' "$worker"
    ui_detail 'Tasks' "${tasks:-6} persistent jobs concurrently"
    ui_detail 'Root' '1 concurrent root command (fixed)'
    ui_detail 'Services' "${services:-3} persistent jobs concurrently"
    ui_detail 'Sessions' "${sessions:-8} LSP/DAP/terminal/Browser sessions"
    ui_detail 'Browsers' "${browsers:-2} simultaneous sessions/runs; shared profile exclusive"
    printf '\n'
    ui_wrap '  ' 'Settings: worker_command_slots (0=auto, 1..64); persistent_task_slots and persistent_service_slots (1..64).'
    ui_wrap '  ' 'These limits are independent. Raise gradually on hosts with sufficient CPU and memory.'
    ui_section 'Change settings'
    ui_option 1 'Worker command slots (0=auto, 1..64)'
    ui_option 2 'Persistent task slots (1..64)'
    ui_option 3 'Other runtime setting (advanced)'
    ui_option 4 'Reset a runtime setting' caution
    ui_option 5 'Show all settings and ranges'
    ui_option 6 'Persistent service slots (1..64)'
    ui_option 7 'Shared process sessions (1..64)'
    ui_option 8 'Managed Browser concurrent slots (1..64)'
    ui_option 0 'Back' navigation
    if ! ui_read_choice choice 'Choose: '; then
      [ "${UI_SIGINT_CAUGHT:-0}" = 1 ] && continue
      return 0
    fi
    case "$choice" in
      1|2|6|7|8)
        case "$choice" in
          1) key=worker_command_slots ;;
          2) key=persistent_task_slots ;;
          6) key=persistent_service_slots ;;
          7) key=stdio_session_slots ;;
          8) key=browser_concurrent_slots ;;
        esac
        if ! ui_read_choice value 'New value (b=cancel): '; then
          [ "${UI_SIGINT_CAUGHT:-0}" = 1 ] && continue
          return 0
        fi
        if ui_cancel_requested "$value"; then continue; fi
        if confirm "Apply $key=$value? The Agent and Executor services will restart and local health will be checked." no; then
          ui_menu_action runtime_apply set "$key" "$value"
        else
          ui_notice info 'Cancelled; runtime settings unchanged.'
        fi
        pause ;;
      3|4)
        if ! ui_read_choice key 'Setting key (b=cancel): '; then
          [ "${UI_SIGINT_CAUGHT:-0}" = 1 ] && continue
          return 0
        fi
        if ui_cancel_requested "$key"; then continue; fi
        if [ "$choice" = 3 ]; then
          if ! ui_read_choice value 'New integer value (b=cancel): '; then
            [ "${UI_SIGINT_CAUGHT:-0}" = 1 ] && continue
            return 0
          fi
          if ui_cancel_requested "$value"; then continue; fi
          if confirm "Apply $key=$value? Agent and Executor services will restart." no; then
            ui_menu_action runtime_apply set "$key" "$value"
          else
            ui_notice info 'Cancelled; runtime settings unchanged.'
          fi
        else
          if confirm "Reset $key to its default? Agent and Executor services will restart." no; then
            ui_menu_action runtime_apply reset "$key"
          else
            ui_notice info 'Cancelled; runtime settings unchanged.'
          fi
        fi
        pause ;;
      5) ui_menu_action runtime_show; pause ;;
      0|b|B) return ;;
      *) ui_notice warning 'Choose a listed number or 0 to return.'; pause ;;
    esac
  done
}

runtime_apply(){
  local operation="$1" key="$2" value="${3:-}" staged backup restore_stage restored=false
  runtime_setting_allowed "$key" || die "Unknown runtime setting: $key. See runtime-show."
  if [ "$operation" = set ]; then
    [[ "$value" =~ ^(0|[1-9][0-9]*)$ ]] || die "Runtime values must be decimal integers."
  elif [ "$operation" != reset ]; then
    die "Unknown runtime operation."
  fi
  acquire_management_lock
  tunnel_pending && die "Reconcile the unfinished Tunnel transaction with Repair before changing protected connection settings."
  runtime_config_safe
  runtime_binary_safe
  [ ! -e "$CF_TXN_STATE" ] && [ ! -L "$CF_TXN_STATE" ] || die "Recover the existing Cloudflare transaction before editing runtime settings."
  [ -z "$(runtime_pending_backup)" ] || die "A previous runtime update has an unresolved rollback snapshot. Inspect the protected .runtime-old.* file and reconcile service state before another edit."
  [ -z "$(profile_pending_backup)" ] || die "A previous environment update has an unresolved rollback snapshot; reconcile it before any runtime edit."
  staged="$(mktemp "$CONFIG_DIR/.runtime-new.XXXXXXXX")" || die "Cannot stage runtime config."
  backup="$(mktemp "$CONFIG_DIR/.runtime-old.XXXXXXXX")" || { rm -f -- "$staged"; die "Cannot stage rollback."; }
  if [ "$operation" = set ]; then
    if ! jq --arg key "$key" --arg value "$value" '.runtime = ((.runtime // {}) + {($key): ($value | tonumber)})' "$CONFIG_FILE" > "$staged"; then
      rm -f -- "$staged" "$backup"; die "Cannot prepare runtime edit."
    fi
  else
    if ! jq --arg key "$key" '.runtime = ((.runtime // {}) | del(.[$key]))' "$CONFIG_FILE" > "$staged"; then
      rm -f -- "$staged" "$backup"; die "Cannot prepare runtime reset."
    fi
  fi
  if ! "$RUNTIME_BINARY" -config "$staged" validate-config >/dev/null; then
    rm -f -- "$staged" "$backup"; die "Invalid runtime value. Original config/services unchanged; see runtime-show for supported ranges."
  fi
  if ! cp -p -- "$CONFIG_FILE" "$backup"; then
    rm -f -- "$staged" "$backup"; die "Cannot preserve old runtime configuration."
  fi
  if ! chown root:"$AGENT_USER" "$staged" || ! chmod 0640 "$staged"; then
    rm -f -- "$staged" "$backup"; die "Could not secure staged configuration."
  fi
  if ! mv -f -- "$staged" "$CONFIG_FILE"; then
    rm -f -- "$staged" "$backup"; die "Could not commit runtime configuration."
  fi
  if restart_and_verify_local; then
    rm -f -- "$backup"
    log "Runtime $key: $operation applied; both services restarted and local health verified. No binary update was needed."
    return 0
  fi
  warn "New runtime configuration failed health/restart. Restoring old config and recovering services."
  # A failed rollback restart must NEVER consume the only persisted snapshot:
  # keep $backup until the old config is back AND the services are healthy.
  # Otherwise a subsequent runtime-set/reset could incorrectly proceed while
  # the running service state remains uncertain.
  if restore_stage="$(mktemp "$CONFIG_DIR/.runtime-restore.XXXXXXXX")"; then
    if cp -p -- "$backup" "$restore_stage" &&
       mv -f -- "$restore_stage" "$CONFIG_FILE" &&
       restart_and_verify_local; then
      restored=true
    fi
    rm -f -- "$restore_stage"
  fi
  if [ "$restored" = true ]; then
    rm -f -- "$backup"
    die "Runtime update failed; old config and local service health restored."
  fi
  die "Runtime update failed and recovery is NOT verified. Protected rollback snapshot preserved at $backup; inspect the services/config manually. Further runtime changes are blocked until reconciled."
}

# Purpose profiles guide AI host selection; they never change MCP tool access,
# root approval, credentials, optional adapters or connection topology.
profile_pending_backup(){
  find "$CONFIG_DIR" -maxdepth 1 -name '.profile-old.*' -print -quit
}
profile_show(){
  runtime_config_safe
  runtime_binary_safe
  "$RUNTIME_BINARY" -config "$CONFIG_FILE" validate-config >/dev/null || die "Installed Agent rejected current config."
  printf '%sEnvironment purpose%s\n' "$BOLD" "$RESET"
  local label profile purpose
  profile="$(config_get environment_profile)"
  printf '  Profile: %s\n' "$profile"
  label="$(config_get server_label)"
  printf '  Label:   %s\n' "${label:-(not set)}"
  case "$profile" in
    production) purpose='Production: inspect read-only first. Ask for fresh, action-specific consent before every change; never reuse earlier approval.' ;;
    validation) purpose='Validation: candidate testing, diagnostics and acceptance.' ;;
    *) purpose='Development: source editing, builds and debugging.' ;;
  esac
  if [ "${UI_COMPACT:-0}" = 1 ]; then
    # A 40x24 terminal must still show the purpose choices and input prompt.
    case "$profile" in
      production) ui_wrap '  ' 'Production: read-only first; ask again before each change. Advisory only.' ;;
      *) ui_wrap '  ' "$purpose" ;;
    esac
  else
    ui_wrap '  ' "$purpose"
    ui_wrap '  ' 'Purpose is AI guidance, not enforced per-action consent or an access-control tier. All authorized tools and Root approval rules remain unchanged. Updating purpose restarts only the Agent; MCP clients may reconnect.'
  fi
  if [ -n "$(profile_pending_backup)" ]; then
    warn "An earlier profile update left a protected rollback snapshot. Reconcile Agent health and config before another change."
  fi
}
restart_agent_and_verify_profile(){
  # Role metadata/instructions are owned only by the Agent process. Avoid
  # restarting the Executor (and disturbing its recoverable sessions).
  systemctl restart ai-server-agent.service || return 1
  sleep 1
  systemctl is-active --quiet ai-server-agent.service || return 1
  systemctl is-active --quiet ai-server-agent-executor.service || return 1
  local port
  port="$(current_port)"
  if [ -n "$(config_get tls_cert_file)" ]; then
    curl -kfsS "https://127.0.0.1:$port/healthz" >/dev/null || return 1
  else
    curl -fsS "http://127.0.0.1:$port/healthz" >/dev/null || return 1
  fi
  # A healthy OLD process or stale manifest is not evidence of the new role.
  jq -e --arg role "$(config_get environment_profile)" --arg server_name "$(config_get server_label)" \
    '.environment_profile==$role and (.server_label // "")==$server_name' \
    "$STATE_DIR/AI_ENVIRONMENT.json" >/dev/null 2>&1
}
profile_apply(){
  local key="$1" value="$2" staged backup restore_stage restored=false
  case "$key" in
    environment_profile)
      case "$value" in development|validation|production) ;; *) die "Profile must be development, validation or production." ;; esac ;;
    server_label) ;;
    *) die "Unsupported purpose setting: $key" ;;
  esac
  acquire_management_lock
  tunnel_pending && die "Reconcile the unfinished Tunnel transaction with Repair before changing protected connection settings."
  runtime_config_safe
  runtime_binary_safe
  [ ! -e "$CF_TXN_STATE" ] && [ ! -L "$CF_TXN_STATE" ] || die "Resolve the Cloudflare transaction before changing environment purpose."
  [ -z "$(runtime_pending_backup)" ] || die "An unresolved runtime rollback exists; reconcile it first."
  [ -z "$(profile_pending_backup)" ] || die "An unresolved profile rollback exists; reconcile the protected .profile-old.* snapshot and service state first."
  staged="$(mktemp "$CONFIG_DIR/.profile-new.XXXXXXXX")" || die "Could not stage profile config."
  backup="$(mktemp "$CONFIG_DIR/.profile-old.XXXXXXXX")" || { rm -f -- "$staged"; die "Could not stage profile rollback."; }
  if ! jq --arg key "$key" --arg value "$value" \
    'if $key=="server_label" and $value=="" then del(.server_label) else .[$key]=$value end' \
    "$CONFIG_FILE" > "$staged"; then
    rm -f -- "$staged" "$backup"; die "Could not create purpose configuration."
  fi
  if ! "$RUNTIME_BINARY" -config "$staged" validate-config >/dev/null; then
    rm -f -- "$staged" "$backup"; die "Invalid purpose/label. Choose a valid role or printable label (max 80 characters); existing configuration unchanged."
  fi
  if ! cp -p -- "$CONFIG_FILE" "$backup"; then
    rm -f -- "$staged" "$backup"; die "Could not preserve old profile config."
  fi
  if ! chown root:"$AGENT_USER" "$staged" || ! chmod 0640 "$staged"; then
    rm -f -- "$staged" "$backup"; die "Could not secure staged profile config."
  fi
  if ! mv -f -- "$staged" "$CONFIG_FILE"; then
    rm -f -- "$staged" "$backup"; die "Could not commit profile configuration."
  fi
  if restart_agent_and_verify_profile; then
    rm -f -- "$backup"
    log "Environment $key updated; Agent restarted and effective manifest and health verified. Executor was not restarted."
    return 0
  fi
  warn "Purpose update failed to activate. Restoring the old config and Agent service."
  if restore_stage="$(mktemp "$CONFIG_DIR/.profile-restore.XXXXXXXX")"; then
    if cp -p -- "$backup" "$restore_stage" &&
       mv -f -- "$restore_stage" "$CONFIG_FILE" &&
       restart_agent_and_verify_profile; then
      restored=true
    fi
    rm -f -- "$restore_stage"
  fi
  if [ "$restored" = true ]; then
    rm -f -- "$backup"
    die "Environment update failed; previous configuration and Agent health were restored."
  fi
  die "Environment update failed and recovery is NOT verified. Rollback snapshot preserved at $backup; reconcile installed config and services manually before another change."
}

profile_menu(){
  ui_has_interactive_tty || die "Interactive purpose management requires a terminal."
  while true; do
    header
    ui_section 'Current environment'
    ui_menu_action profile_show
    ui_section 'Change server purpose / label'
    ui_option 1 'Development - build and debug'
    ui_option 2 'Validation - test and accept'
    ui_option 3 'Production - ask before changes'
    ui_option 4 'Set server label'
    ui_option 5 'Clear server label' caution
    ui_option 0 'Back' navigation
    local choice label
    if ! ui_read_choice choice 'Choose: '; then
      [ "${UI_SIGINT_CAUGHT:-0}" = 1 ] && continue
      return 0
    fi
    case "$choice" in
      1|2|3)
        local new_profile=development
        case "$choice" in
          2) new_profile=validation ;;
          3) new_profile=production ;;
        esac
        if [ "$new_profile" = production ]; then
          ui_notice warning 'Production requests fresh user consent before each change as AI guidance only; the Agent does not verify consent or disable tools.'
        fi
        if confirm "Set purpose to $new_profile? The Agent service will restart; authorized tools stay unchanged." no; then
          ui_menu_action profile_apply environment_profile "$new_profile"
        else
          ui_notice info 'Cancelled; environment purpose unchanged.'
        fi
        pause ;;
      4)
        if ! ui_read_choice label 'Server label (b=cancel, max 80 characters): '; then
          [ "${UI_SIGINT_CAUGHT:-0}" = 1 ] && continue
          return 0
        fi
        if ui_cancel_requested "$label"; then continue; fi
        if confirm "Set server label? The Agent service will restart." no; then
          ui_menu_action profile_apply server_label "$label"
        else
          ui_notice info 'Cancelled; server label unchanged.'
        fi
        pause ;;
      5)
        if confirm "Clear the server label? The Agent service will restart." no; then
          ui_menu_action profile_apply server_label ""
        else
          ui_notice info 'Cancelled; server label unchanged.'
        fi
        pause ;;
      0|b|B) return ;;
      *) ui_notice warning 'Select a number, or 0 to go back.'; pause ;;
    esac
  done
}

ui_state_value(){
  local state="$1" color=""
  case "$state" in
    active|ok) color="$GREEN" ;;
    failed|inactive|deactivating|unknown) color="$RED" ;;
    activating|reloading) color="$YELLOW" ;;
  esac
  printf '%s%s%s' "$color" "$state" "$RESET"
}

status(){
  need_cmd jq
  local identity channel version ref mode port cert host provider health service executor endpoint
  identity="$(installed_identity)"; IFS='|' read -r channel version ref <<<"$identity"
  mode="$(current_mode)"; port="$(current_port)"; cert="$(config_get tls_cert_file)"
  host="$(managed_get '.hostname')"; provider="$(managed_get '.active_provider')"
  service="$(systemctl is-active ai-server-agent.service 2>/dev/null || true)"
  executor="$(systemctl is-active ai-server-agent-executor.service 2>/dev/null || true)"
  health="failed"
  if [ -n "$cert" ]; then curl -kfsS "https://127.0.0.1:$port/healthz" >/dev/null 2>&1 && health=ok || true
  else curl -fsS "http://127.0.0.1:$port/healthz" >/dev/null 2>&1 && health=ok || true
  fi
  if [ "$mode" = "public" ] && [ -n "$host" ]; then endpoint="https://$host/mcp"; else endpoint="http://127.0.0.1:$port/mcp"; fi
  ui_section 'Service status'
  ui_detail 'Version' "$version ($channel)"
  [ -n "$ref" ] && ui_detail 'Ref' "$ref"
  printf '  %-12s %s\n' 'Agent' "$(ui_state_value "$service")"
  printf '  %-12s %s\n' 'Executor' "$(ui_state_value "$executor")"
  printf '  %-12s %s\n' 'Local health' "$(ui_state_value "$health")"
  ui_section 'Connection and purpose'
  ui_detail 'Mode' "$mode"
  ui_detail 'Purpose' "$(config_get environment_profile)"
  [ -n "$(config_get server_label)" ] && ui_detail 'Server label' "$(config_get server_label)"
  ui_detail 'Port' "$port"
  [ -n "$provider" ] && ui_detail 'Provider' "$provider"
  if [ "$mode" = public ] && [ -n "$host" ]; then ui_detail 'Domain' "$host"; fi
  ui_detail 'MCP endpoint' "$endpoint"
  tunnel_status
}

random_mcp_token(){ od -An -N32 -tx1 /dev/urandom | tr -d ' \n'; printf '\n'; }

credential_principal_fields(){
  local suffix
  case "${1:-}" in
    direct-*)
      suffix="${1#direct-}"
      [[ "$suffix" =~ ^[a-z0-9][a-z0-9_-]*$ ]] || return 1
      printf 'direct|direct/%s\n' "$suffix" ;;
    *) return 1 ;;
  esac
}

validate_credential_store_file(){
  local meta
  [ -f "$CREDENTIAL_STORE" ] && [ ! -L "$CREDENTIAL_STORE" ] || die "Named MCP credential store is missing or unsafe: $CREDENTIAL_STORE"
  meta="$(stat -c '%u:%G:%a' "$CREDENTIAL_STORE" 2>/dev/null || true)"
  [ "$meta" = "0:$AGENT_USER:640" ] || die "Named MCP credential store must be root:$AGENT_USER with mode 0640; found ${meta:-unknown}."
  jq -e 'type=="object" and .version==1 and (.credentials|type)=="array" and (.credentials|length)>0' "$CREDENTIAL_STORE" >/dev/null 2>&1 || die "Named MCP credential store is malformed."
}

verify_mcp_token_local(){
  local token="$1" port scheme url code response
  port="$(current_port)"
  scheme=http
  [ -n "$(config_get tls_cert_file)" ] && scheme=https
  url="$scheme://127.0.0.1:$port/agent-environment.json"
  response="$(mktemp)"
  if [ "$scheme" = https ]; then
    code="$(printf 'header = "Authorization: Bearer %s"\n' "$token" | curl -ksS --max-time 5 --config - -o "$response" -w '%{http_code}' "$url")" || { rm -f "$response"; return 1; }
  else
    code="$(printf 'header = "Authorization: Bearer %s"\n' "$token" | curl -sS --max-time 5 --config - -o "$response" -w '%{http_code}' "$url")" || { rm -f "$response"; return 1; }
  fi
  if [ "$code" = 200 ] && jq -e '.schema_version == 1 and (.critical_components | type == "array") and (.purpose | type == "string")' "$response" >/dev/null 2>&1; then
    rm -f "$response"
    return 0
  fi
  rm -f "$response"
  return 1
}

credential_health(){
  local port scheme
  port="$(current_port)"
  scheme=http
  [ -n "$(config_get tls_cert_file)" ] && scheme=https
  if [ "$scheme" = https ]; then curl -kfsS "https://127.0.0.1:$port/healthz" >/dev/null
  else curl -fsS "http://127.0.0.1:$port/healthz" >/dev/null
  fi
}

credential_restart_and_wait(){
  local attempt=0
  systemctl restart ai-server-agent.service || return 1
  while [ "$attempt" -lt 20 ]; do
    if systemctl is-active --quiet ai-server-agent.service && credential_health >/dev/null 2>&1; then
      return 0
    fi
    attempt=$((attempt + 1))
    sleep 0.25
  done
  return 1
}

credential_status(){
  need_cmd jq
  validate_credential_store_file
  printf '%sMCP credentials%s\n\n' "$BOLD" "$RESET"
  jq -r '.credentials[] |
    ([
      "  \(.principal.name)",
      "    ID:      \(.principal.id)",
      "    Class:   \(.principal.class)",
      "    State:   \(if .principal.id=="mcp-gateway" then "retired (authentication disabled)" elif .enabled then "active" else "revoked" end)",
      "    Created: \(.created_at)"
    ]
    + (if (.rotated_at // "") != "" then ["    Rotated: \(.rotated_at)"] else [] end)
    + (if (.revoked_at // "") != "" then ["    Revoked: \(.revoked_at)"] else [] end)
    + [""]) | .[]' "$CREDENTIAL_STORE"
  ui_wrap '  ' 'Stored secrets: verifier digests only; existing bearer plaintext is not re-displayable.'
}

credential_stage_record(){
  local principal="$1" verifier="$2" now="$3" candidate="$4" fields class name existed created
  fields="$(credential_principal_fields "$principal")" || return 1
  IFS='|' read -r class name <<<"$fields"
  existed=false
  created="$now"
  if jq -e --arg id "$principal" '.credentials[] | select(.principal.id==$id)' "$CREDENTIAL_STORE" >/dev/null; then
    existed=true
    created="$(jq -r --arg id "$principal" '.credentials[] | select(.principal.id==$id) | .created_at' "$CREDENTIAL_STORE")"
  fi
  jq --arg id "$principal" --arg class "$class" --arg name "$name" --arg verifier "$verifier" --arg created "$created" --arg now "$now" --argjson existed "$existed" '
    # Preserve the historical Gateway bearer while rotating direct/default
    # on an OLD installed binary: both clients must keep access until the
    # new Agent is installed and safely retires the gateway identity.
    .credentials = ([.credentials[] | select(.principal.id != $id and ($id == "direct-default" or .principal.id != "mcp-gateway"))] + [{
      principal:{id:$id,class:$class,name:$name},
      verifier_algorithm:"sha256-v1",
      verifier:$verifier,
      created_at:$created,
      rotated_at:(if $existed then $now else "" end),
      enabled:true
    }])
  ' "$CREDENTIAL_STORE" > "$candidate"
}

credential_issue(){ (
  acquire_management_lock
  tunnel_pending && die "Reconcile the unfinished Tunnel transaction with Repair before changing protected connection settings."
  need_cmd jq; need_cmd sha256sum; need_cmd curl
  [ -t 0 ] && [ -t 1 ] || die "Credential issuance/rotation requires an interactive local terminal so the newly issued secret can be revealed exactly once."
  local principal="$1" fields class name token verifier now candidate backup restore
  fields="$(credential_principal_fields "$principal")" || die "Unknown MCP principal: $principal"
  IFS='|' read -r class name <<<"$fields"
  validate_credential_store_file
  token="$(random_mcp_token)"
  [[ "$token" =~ ^[0-9a-f]{64}$ ]] || die "Could not generate a valid MCP bearer credential."
  verifier="$(printf '%s' "$token" | sha256sum | awk '{print $1}')"
  now="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  candidate="$(mktemp "$CONFIG_DIR/.mcp-credentials.candidate.XXXXXX")"
  backup="$(mktemp "$CONTROL_DIR/.mcp-credentials.backup.XXXXXX")"
  cp -a "$CREDENTIAL_STORE" "$backup"
  credential_stage_record "$principal" "$verifier" "$now" "$candidate" || { rm -f "$candidate" "$backup"; die "Could not construct credential update."; }
  chown root:"$AGENT_USER" "$candidate"; chmod 0640 "$candidate"
  mv -f "$candidate" "$CREDENTIAL_STORE"
  if ! credential_restart_and_wait || ! verify_mcp_token_local "$token"; then
    restore="$(mktemp "$CONFIG_DIR/.mcp-credentials.restore.XXXXXX")"
    cp -a "$backup" "$restore"; chown root:"$AGENT_USER" "$restore"; chmod 0640 "$restore"
    mv -f "$restore" "$CREDENTIAL_STORE"
    if ! credential_restart_and_wait; then
      rm -f "$backup"
      token=""
      die "Credential activation could not be verified; the previous credential store was restored on disk but service recovery could not be verified."
    fi
    rm -f "$backup"
    token=""
    die "Credential activation could not be verified; the previous credential store was restored and service health was reverified."
  fi
  rm -f "$backup"
  rm -f -- "$AUTH_HEADER_FILE" "$CONFIG_DIR/mcp.token"
  log "Credential cutover verified. The previous credential for $name is no longer accepted by the active store."
  warn "This newly issued bearer is shown only now. Do not copy it into chat, logs, tickets, screenshots, shell history, or Git."
  printf 'Authorization: Bearer %s\n' "$token" >/dev/tty
  token=""
) }

credential_revoke(){ (
  acquire_management_lock
  tunnel_pending && die "Reconcile the unfinished Tunnel transaction with Repair before changing protected connection settings."
  need_cmd jq
  local principal="$1" now active candidate backup restore
  credential_principal_fields "$principal" >/dev/null || die "Unknown MCP principal: $principal"
  validate_credential_store_file
  jq -e --arg id "$principal" '.credentials[] | select(.principal.id==$id and .enabled==true)' "$CREDENTIAL_STORE" >/dev/null || die "Credential $principal is not active."
  active="$(jq '[.credentials[] | select(.enabled==true and .principal.id!="mcp-gateway")] | length' "$CREDENTIAL_STORE")"
  [ "$active" -gt 1 ] || die "Refusing to revoke the last usable MCP credential."
  now="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  candidate="$(mktemp "$CONFIG_DIR/.mcp-credentials.candidate.XXXXXX")"
  backup="$(mktemp "$CONTROL_DIR/.mcp-credentials.backup.XXXXXX")"
  cp -a "$CREDENTIAL_STORE" "$backup"
  jq --arg id "$principal" --arg now "$now" '(.credentials[] | select(.principal.id==$id)) |= (.enabled=false | .revoked_at=$now)' "$CREDENTIAL_STORE" > "$candidate"
  chown root:"$AGENT_USER" "$candidate"; chmod 0640 "$candidate"
  mv -f "$candidate" "$CREDENTIAL_STORE"
  if ! credential_restart_and_wait; then
    restore="$(mktemp "$CONFIG_DIR/.mcp-credentials.restore.XXXXXX")"
    cp -a "$backup" "$restore"; chown root:"$AGENT_USER" "$restore"; chmod 0640 "$restore"
    mv -f "$restore" "$CREDENTIAL_STORE"
    if ! credential_restart_and_wait; then
      rm -f "$backup"
      die "Credential revocation activation could not be verified; the previous credential store was restored on disk but service recovery could not be verified."
    fi
    rm -f "$backup"
    die "Credential revocation activation could not be verified; the previous credential store was restored and service health was reverified."
  fi
  rm -f "$backup"
  ui_notice success "Credential revoked: $principal. Affected clients must use another active credential."
) }


# Explicit opt-in for rollback to an older named-credential release that does
# not recognize direct/secondary. Never delete direct/default or silently
# activate a retired Gateway bearer. This is intentionally NOT an installer
# migration: the operator must first verify a known, working direct bearer.
credential_prepare_rollback(){ (
  acquire_management_lock
  tunnel_pending && die "Reconcile the unfinished Tunnel transaction with Repair before changing protected connection settings."
  need_cmd jq
  ui_has_interactive_tty || die "Credential rollback preparation requires an interactive terminal and explicit confirmation."
  validate_credential_store_file
  if ! "$RUNTIME_BINARY" -config "$CONFIG_FILE" validate-credential-store >/dev/null; then
    die "The installed Agent could not validate its credential store. Recover the existing installation before attempting rollback."
  fi
  jq -e '
    [.credentials[] | select(.principal.id=="direct-default" and
      .principal.class=="direct" and .principal.name=="direct/default" and
      .enabled==true and (.revoked_at // "")=="")] | length == 1
  ' "$CREDENTIAL_STORE" >/dev/null || die "Direct/default must be active before preparing a rollback. Rotate direct-default with the installed manager and verify its connection first."
  if jq -e '[.credentials[] | select(.principal.id!="direct-default")] | length == 0' "$CREDENTIAL_STORE" >/dev/null; then
    log "Only direct/default is stored. No optional credential removal is needed."
    return 0
  fi
  warn "Rollback preparation removes ALL non-default credential records. Other named clients immediately lose access; a retired Gateway record cannot be reactivated by the older binary. This operation preserves direct/default, but cannot prove that you still possess its bearer. Test your direct/default connection before continuing."
  if ! confirm "Permanently remove optional MCP credentials and restart the Agent?" no; then
    ui_notice info "Cancelled; credentials unchanged."
    return 20
  fi
  local candidate backup restore
  candidate="$(mktemp "$CONFIG_DIR/.mcp-rollback-candidate.XXXXXX")"
  backup="$(mktemp "$CONTROL_DIR/.mcp-rollback-backup.XXXXXX")"
  cp -a "$CREDENTIAL_STORE" "$backup"
  if ! jq '.credentials = [.credentials[] | select(.principal.id=="direct-default")]' "$CREDENTIAL_STORE" > "$candidate"; then
    rm -f -- "$candidate" "$backup"
    die "Could not construct the protected rollback credential candidate."
  fi
  chown root:"$AGENT_USER" "$candidate"; chmod 0640 "$candidate"
  if ! "$RUNTIME_BINARY" -config "$CONFIG_FILE" validate-credential-store "$candidate" >/dev/null; then
    rm -f -- "$candidate" "$backup"
    die "The staged rollback credential store was rejected; installed credentials remain unchanged."
  fi
  mv -f "$candidate" "$CREDENTIAL_STORE"
  if ! credential_restart_and_wait; then
    restore="$(mktemp "$CONFIG_DIR/.mcp-rollback-restore.XXXXXX")"
    cp -a "$backup" "$restore"
    chown root:"$AGENT_USER" "$restore"; chmod 0640 "$restore"
    mv -f "$restore" "$CREDENTIAL_STORE"
    if ! credential_restart_and_wait; then
      die "Rollback credential cleanup failed; the prior store was restored on disk but service recovery is unverified. Protected backup remains at $backup; reconcile before further changes."
    fi
    rm -f -- "$backup"
    die "Rollback credential cleanup failed; the previous credential store and Agent health were restored."
  fi
  rm -f -- "$backup"
  ui_notice success "Optional credentials removed. Direct/default verifier is unchanged. Confirm direct-client connectivity before installing an older compatible release."
) }


credential_menu(){
  ui_has_interactive_tty || die "Interactive credential management requires a terminal."
  while true; do
    header
    ui_section 'Current MCP credentials'
    ui_menu_action credential_status
    ui_section 'Manage credentials'
    ui_option 1 'Issue/rotate direct credential' caution
    ui_option 2 'Issue/rotate secondary client credential' caution
    ui_option 3 'Revoke direct credential' destructive
    ui_option 4 'Revoke secondary client credential' destructive
    ui_option 5 'Issue/rotate additional named client credential' caution
    ui_option 6 'Revoke additional named client credential' destructive
    ui_option 0 'Back' navigation
    local choice principal action
    if ! ui_read_choice choice 'Choose: '; then
      [ "${UI_SIGINT_CAUGHT:-0}" = 1 ] && continue
      return 0
    fi
    case "$choice" in
      1|2|3|4|5|6)
        case "$choice" in
          1) principal=direct-default; action=credential_issue ;;
          2) principal=direct-secondary; action=credential_issue ;;
          3) principal=direct-default; action=credential_revoke ;;
          4) principal=direct-secondary; action=credential_revoke ;;
          5|6)
            if ! ui_read_choice principal 'Client ID (direct-<name>): '; then continue; fi
            if ! credential_principal_fields "$principal" >/dev/null; then
              ui_notice warning 'Use a valid ID such as direct-chatgpt (lowercase letters, digits, underscores and hyphens).'
              pause; continue
            fi
            if [ "$choice" = 5 ]; then action=credential_issue; else action=credential_revoke; fi ;;
        esac
        local effect
        if [ "$action" = credential_revoke ]; then
          effect="Revoke $principal? Existing connections using this credential will stop authenticating."
        else
          effect="Issue/rotate $principal? The previous credential will stop working and affected clients must reconnect."
        fi
        if confirm "$effect" no; then
          ui_menu_action "$action" "$principal"
        else
          ui_notice info 'Cancelled; credentials unchanged.'
        fi
        pause ;;
      0|b|B) return ;;
      *) ui_notice warning 'Choose 1, 2, 3, 4 or 0.'; pause ;;
    esac
  done
}

reveal_auth(){
  die "Existing MCP bearer plaintext is not retained for re-display. Use 'sudo ai-server-agent-manage credential-rotate direct-default' to issue and reveal a fresh direct/default credential once."
}

chatgpt_setup(){
  local mode port host endpoint
  mode="$(current_mode)"; port="$(current_port)"; host="$(ui_safe_value "$(managed_get '.hostname')")"
  ui_section 'MCP client connection'
  if tunnel_active; then
    ui_detail 'Tunnel ID' "$(managed_get '.openai_tunnel.id')"
    ui_detail 'Local MCP' "http://127.0.0.1:$port/mcp"
    ui_wrap '  ' 'In ChatGPT Plugins, add a custom MCP server, choose Tunnel, and select this Tunnel ID in the associated workspace.'
    ui_wrap '  ' 'Select No authentication for this managed binding. OpenAI access grants govern remote access; Agent authenticates the local hop with its dedicated shared named credential.'
    ui_wrap '  ' 'Verify agent_environment and a safe operation. Do not paste either secret into ChatGPT. For long operations use start_job and recover large output with job_output.'
  elif [ "$mode" = "public" ] && [ -n "$host" ]; then
    endpoint="https://$host/mcp"
    ui_notice info 'A public endpoint is configured. Verify service health and authenticated MCP initialize before treating client setup as complete.'
    ui_detail 'MCP URL' "$endpoint"
    ui_section 'Client setup'
    ui_wrap '  ' '1. Open your AI client MCP/connector settings. The exact labels and permissions depend on the client and workspace.'
    ui_wrap '  ' '2. Add a custom MCP endpoint using the URL above, with bearer authentication only in the trusted client credential UI.'
    ui_wrap '  ' '3. If the client requests it, use an active direct/default Authorization credential. Do not paste a bearer into chat.'
    ui_wrap '  ' '4. Refresh tools and verify agent_environment and a safe run_command. If access is denied, inspect client permissions and Agent credentials.'
    ui_wrap '  ' 'Existing bearer plaintext cannot be re-displayed. Rotate it locally with: sudo ai-server-agent-manage credential-rotate direct-default'
  else
    ui_detail 'Private MCP' "http://127.0.0.1:$port/mcp"
    ui_notice info 'The Agent is local/private. A remote client needs an authorized private tunnel or a correctly configured public HTTPS endpoint.'
    ui_wrap '  ' 'Use Connection / TLS setup from the management menu when public access is required.'
  fi
}

validate_hostname(){
  local host="$1"
  [[ "$host" =~ ^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?$ ]] || die "Invalid hostname: $host"
  [[ "$host" == *.* ]] || die "Use a fully qualified hostname such as mcp.example.com."
}

print_cf_token_guidance(){
  local host="$1"
  cat <<EOF_GUIDANCE

Cloudflare API token requirements for $host:
  Zone resource: Include -> Specific zone -> the zone containing this hostname
  Account resource: Include -> Specific account -> the account owning that zone
  Permissions:
    Zone > Zone > Read
    Zone > DNS > Edit
    Zone > SSL and Certificates > Edit
    Zone > Origin Rules > Edit
    Zone > Config Rules > Edit
    Account > Account Rulesets > Read

Create or edit the token in Cloudflare, then enter it only in the hidden terminal prompt below.
Do not paste the token into ChatGPT, chat, logs, tickets, screenshots, or source control.
AI Server Agent uses the token only for this command and does not store it.
EOF_GUIDANCE
}

load_cf_token(){
  if [ -n "${AI_SERVER_AGENT_CLOUDFLARE_API_TOKEN_FILE:-}" ]; then
    [ -r "$AI_SERVER_AGENT_CLOUDFLARE_API_TOKEN_FILE" ] || die "Cloudflare token file is not readable."
    CF_TOKEN="$(tr -d '\r\n' < "$AI_SERVER_AGENT_CLOUDFLARE_API_TOKEN_FILE")"
  elif [ -n "${AI_SERVER_AGENT_CLOUDFLARE_API_TOKEN:-}" ]; then
    CF_TOKEN="$AI_SERVER_AGENT_CLOUDFLARE_API_TOKEN"
  else
    ui_has_interactive_tty || die "Set AI_SERVER_AGENT_CLOUDFLARE_API_TOKEN_FILE for noninteractive Cloudflare setup."
    printf 'Cloudflare API token (input hidden; not stored) (b=cancel): ' >/dev/tty
    read -r -s CF_TOKEN </dev/tty || { CF_TOKEN=""; return 20; }
    printf '\n' >/dev/tty
    if ui_cancel_requested "$CF_TOKEN"; then
      CF_TOKEN=""
      ui_notice info 'Cloudflare token input cancelled before any remote change.'
      return 20
    fi
  fi
  [ -n "$CF_TOKEN" ] || die "Cloudflare API token is empty."
}

# Externally owned Cloudflare resources are never deleted/adopted automatically.
cf_conflict_guidance(){
  local host="$1" area="$2" location
  case "$area" in
    dns) location="DNS > Records" ;;
    origin) location="Rules > Origin Rules" ;;
    ssl) location="Rules > Configuration Rules" ;;
    *) return 1 ;;
  esac
  printf ' Open Cloudflare Dashboard for this domain > %s and inspect the entry for %s. If it belongs to you and is no longer needed, remove or adjust only that conflicting record/rule; otherwise choose another unused domain or subdomain and retry setup. AI Server Agent will not delete or adopt unowned Cloudflare resources automatically.' "$location" "$host"
}

cf_report_provider_conflict(){
  local path="$1" payload="$2" area="${3:-}" location
  # Rulesets endpoints are shared by multiple phases; the reconciliation
  # caller must identify the Rule type rather than guessing from the URL.
  case "$area" in
    dns)
      [[ "$path" == */dns_records ]] || return 0
      location="DNS > Records" ;;
    origin|ssl)
      case "$path" in */rulesets|*/rulesets/*) ;; *) return 0 ;; esac
      if [ "$area" = origin ]; then
        location="Rules > Origin Rules"
      else
        location="Rules > Configuration Rules"
      fi ;;
    *) return 0 ;;
  esac
  jq -e '[.errors[]? | (.message // "" | ascii_downcase) | test("already exists|already in use|duplicate")] | any' >/dev/null 2>&1 <<<"$payload" || return 0
  warn "Cloudflare reported an existing resource. Check Cloudflare Dashboard > $location for the selected hostname. If safe, remove or adjust only your conflicting DNS record or hostname-specific Rule, or retry with another unused domain/subdomain. Existing external resources were not automatically deleted or adopted."
}

cf_report_api_errors(){
  local payload="$1"
  jq -r '.errors[]? | if .code != null then "Cloudflare API error \(.code): \(.message)" else .message end' <<<"$payload" >&2 2>/dev/null || true
}

cf_api(){
  local method="$1" path="$2" body="${3:-}" area="${4:-}" cfg out
  local -a retry_args=()
  cfg="$(mktemp)"; chmod 0600 "$cfg"
  printf 'header = "Authorization: Bearer %s"\n' "$CF_TOKEN" > "$cfg"
  case "$method" in GET|PATCH|DELETE) retry_args=(--retry 2) ;; esac
  if [ -n "$body" ]; then
    if ! out="$(curl -sS --fail-with-body "${retry_args[@]}" --request "$method" --config "$cfg" -H 'Content-Type: application/json' --data-binary "$body" "$CF_API$path")"; then
      cf_report_api_errors "$out"
      cf_report_provider_conflict "$path" "$out" "$area"
      rm -f "$cfg"
      return 1
    fi
  else
    if ! out="$(curl -sS --fail-with-body "${retry_args[@]}" --request "$method" --config "$cfg" -H 'Content-Type: application/json' "$CF_API$path")"; then
      cf_report_api_errors "$out"
      cf_report_provider_conflict "$path" "$out" "$area"
      rm -f "$cfg"
      return 1
    fi
  fi
  rm -f "$cfg"
  if ! jq -e '.success == true' >/dev/null 2>&1 <<<"$out"; then
    cf_report_api_errors "$out"
    cf_report_provider_conflict "$path" "$out" "$area"
    return 1
  fi
  printf '%s' "$out"
}



cf_delete_owned(){
  local path="$1" cfg response status body
  cfg="$(mktemp)"; chmod 0600 "$cfg"
  printf 'header = "Authorization: Bearer %s"\n' "$CF_TOKEN" > "$cfg"
  response="$(curl -sS --retry 2 --request DELETE --config "$cfg" -H 'Content-Type: application/json' -w '\n%{http_code}' "$CF_API$path")" || { rm -f "$cfg"; return 1; }
  rm -f "$cfg"
  status="${response##*$'\n'}"; body="${response%$'\n'*}"
  [ "$status" = "404" ] && return 0
  [[ "$status" =~ ^2[0-9][0-9]$ ]] || { jq -r '.errors[]?.message // empty' <<<"$body" >&2 || true; return 1; }
  jq -e '.success == true' >/dev/null 2>&1 <<<"$body" || { jq -r '.errors[]?.message // empty' <<<"$body" >&2 || true; return 1; }
}

cf_get_optional(){
  local path="$1" cfg response status body
  cfg="$(mktemp)"; chmod 0600 "$cfg"
  printf 'header = "Authorization: Bearer %s"\n' "$CF_TOKEN" > "$cfg"
  response="$(curl -sS --retry 2 --request GET --config "$cfg" -H 'Content-Type: application/json' -w '\n%{http_code}' "$CF_API$path")" || { rm -f "$cfg"; return 2; }
  rm -f "$cfg"
  status="${response##*$'\n'}"; body="${response%$'\n'*}"
  [ "$status" = "404" ] && return 3
  [[ "$status" =~ ^2[0-9][0-9]$ ]] || { cf_report_api_errors "$body"; return 2; }
  jq -e '.success == true' >/dev/null 2>&1 <<<"$body" || { cf_report_api_errors "$body"; return 2; }
  printf '%s' "$body"
}

cf_ruleset_diag(){
  local phase="${1:-unknown}" stage="${2:-unknown}" ruleset_id="${3:-unknown}" version="${4:-unknown}" message="${5:-Cloudflare Rulesets response could not be trusted.}"
  [ -n "$phase" ] || phase=unknown
  [ -n "$ruleset_id" ] || ruleset_id=unknown
  [ -n "$version" ] || version=unknown
  warn "Cloudflare Rulesets diagnostic: phase=$phase stage=$stage ruleset=$ruleset_id version=$version: $message"
}

cf_validate_zone_ruleset_identity(){
  local payload="$1" ruleset_id="$2" phase="${3:-}" version="${4:-}"
  jq -ce --arg ruleset_id "$ruleset_id" --arg phase "$phase" --arg version "$version" '
    .result
    | select(
        type=="object" and
        (.id|type)=="string" and .id==$ruleset_id and
        .kind=="zone" and
        ((has("phase")|not) or ((.phase|type)=="string" and (.phase|length)>0)) and
        ($phase=="" or ((.phase|type)=="string" and .phase==$phase)) and
        ((has("version")|not) or ((.version|type)=="string" and (.version|length)>0)) and
        ($version=="" or ((.version|type)=="string" and .version==$version))
      )
  ' <<<"$payload"
}

cf_normalize_zone_ruleset(){
  local payload="$1" ruleset_id="$2" phase="${3:-}" version="${4:-}" result
  result="$(cf_validate_zone_ruleset_identity "$payload" "$ruleset_id" "$phase" "$version")" || return 2
  jq -ce '
    select(
      has("rules") and
      (
        .rules==null or
        (
          (.rules|type)=="array" and
          (([.rules[].id] | length) == ([.rules[].id] | unique | length)) and
          all(.rules[];
            type=="object" and
            (.id|type)=="string" and (.id|length)>0 and
            ((has("ref")|not) or .ref==null or ((.ref|type)=="string" and (.ref|length)>0)) and
            ((has("description")|not) or .description==null or (.description|type)=="string")
          )
        )
      )
    )
    | if .rules==null then . + {rules:[]} else . end
  ' <<<"$result"
}

cf_resolve_exact_zone_ruleset(){
  local zone_id="$1" ruleset_id="$2" phase="${3:-}" expected_version="${4:-}"
  local exact rc current rules_type current_version current_phase version_payload version_result version_rules_type normalized

  if exact="$(cf_get_optional "/zones/$zone_id/rulesets/$ruleset_id")"; then
    :
  else
    rc=$?
    if [ "$rc" -eq 3 ]; then return 3; fi
    cf_ruleset_diag "$phase" exact-current "$ruleset_id" "$expected_version" "Cloudflare API read failed."
    return 2
  fi

  if ! current="$(cf_validate_zone_ruleset_identity "$exact" "$ruleset_id" "$phase" "$expected_version")"; then
    cf_ruleset_diag "$phase" exact-current "$ruleset_id" "$expected_version" "response identity did not match the expected zone Ruleset."
    return 2
  fi

  current_version="$(jq -r 'if (.version|type)=="string" then .version else "" end' <<<"$current")"
  current_phase="$(jq -r 'if (.phase|type)=="string" then .phase else "" end' <<<"$current")"
  rules_type="$(jq -r 'if has("rules") then (.rules|type) else "missing" end' <<<"$current")" || {
    cf_ruleset_diag "$phase" exact-current "$ruleset_id" "$current_version" "could not determine the rules representation."
    return 2
  }

  case "$rules_type" in
    array|null)
      if normalized="$(cf_normalize_zone_ruleset "$exact" "$ruleset_id" "$phase" "$expected_version")"; then
        printf '%s\n' "$normalized"
        return 0
      fi
      cf_ruleset_diag "$phase" exact-current "$ruleset_id" "$current_version" "rules were present but structurally invalid."
      return 2
      ;;
    missing)
      [ -n "$current_version" ] || {
        cf_ruleset_diag "$phase" exact-current "$ruleset_id" unknown "rules were omitted and the current Ruleset version was missing or invalid."
        return 2
      }
      [ -n "$current_phase" ] || {
        cf_ruleset_diag "$phase" exact-current "$ruleset_id" "$current_version" "rules were omitted and the current Ruleset phase was missing or invalid."
        return 2
      }
      if version_payload="$(cf_get_optional "/zones/$zone_id/rulesets/$ruleset_id/versions/$current_version")"; then
        :
      else
        rc=$?
        if [ "$rc" -eq 3 ]; then
          cf_ruleset_diag "$current_phase" current-version "$ruleset_id" "$current_version" "the exact current Ruleset exists but its current version read returned not found."
        else
          cf_ruleset_diag "$current_phase" current-version "$ruleset_id" "$current_version" "Cloudflare API read failed."
        fi
        return 2
      fi

      if ! version_result="$(cf_validate_zone_ruleset_identity "$version_payload" "$ruleset_id" "$current_phase" "$current_version")"; then
        cf_ruleset_diag "$current_phase" current-version "$ruleset_id" "$current_version" "response identity/version did not match the exact current Ruleset."
        return 2
      fi
      version_rules_type="$(jq -r 'if has("rules") then (.rules|type) else "missing" end' <<<"$version_result")" || {
        cf_ruleset_diag "$current_phase" current-version "$ruleset_id" "$current_version" "could not determine the rules representation."
        return 2
      }
      case "$version_rules_type" in
        array|null)
          if normalized="$(cf_normalize_zone_ruleset "$version_payload" "$ruleset_id" "$current_phase" "$current_version")"; then
            printf '%s\n' "$normalized"
            return 0
          fi
          cf_ruleset_diag "$current_phase" current-version "$ruleset_id" "$current_version" "rules were present but structurally invalid."
          return 2
          ;;
        missing)
          jq -ce '. + {rules:[]}' <<<"$version_result"
          return
          ;;
        *)
          cf_ruleset_diag "$current_phase" current-version "$ruleset_id" "$current_version" "rules had unsupported type '$version_rules_type'."
          return 2
          ;;
      esac
      ;;
    *)
      cf_ruleset_diag "$phase" exact-current "$ruleset_id" "$current_version" "rules had unsupported type '$rules_type'."
      return 2
      ;;
  esac
}

cf_get_phase_entrypoint(){
  local zone_id="$1" phase="$2" res rc result ruleset_id rules_type exact phase_identity phase_version
  [ -n "$zone_id" ] || return 2
  case "$phase" in
    http_request_origin|http_config_settings) ;;
    *) return 2 ;;
  esac

  if res="$(cf_get_optional "/zones/$zone_id/rulesets/phases/$phase/entrypoint")"; then
    if ! ruleset_id="$(jq -er --arg phase "$phase" '
      .result
      | select(
          type=="object" and
          (.id|type)=="string" and (.id|length)>0 and
          .kind=="zone" and
          .phase==$phase
        )
      | .id
    ' <<<"$res")"; then
      cf_ruleset_diag "$phase" phase-entrypoint unknown unknown "response identity was malformed or did not match the requested phase."
      return 2
    fi

    if ! phase_identity="$(cf_validate_zone_ruleset_identity "$res" "$ruleset_id" "$phase")"; then
      cf_ruleset_diag "$phase" phase-entrypoint "$ruleset_id" unknown "response identity did not match the expected zone Ruleset."
      return 2
    fi
    phase_version="$(jq -r 'if (.version|type)=="string" then .version else "" end' <<<"$phase_identity")"
    rules_type="$(jq -r 'if has("rules") then (.rules|type) else "missing" end' <<<"$phase_identity")" || {
      cf_ruleset_diag "$phase" phase-entrypoint "$ruleset_id" "$phase_version" "could not determine the rules representation."
      return 2
    }

    case "$rules_type" in
      array)
        if result="$(cf_normalize_zone_ruleset "$res" "$ruleset_id" "$phase" "$phase_version")"; then
          :
        else
          cf_ruleset_diag "$phase" phase-entrypoint "$ruleset_id" "$phase_version" "rules were present but structurally invalid."
          return 2
        fi
        ;;
      null|missing)
        if result="$(cf_resolve_exact_zone_ruleset "$zone_id" "$ruleset_id" "$phase" "$phase_version")"; then
          :
        else
          rc=$?
          if [ "$rc" -eq 3 ]; then
            cf_ruleset_diag "$phase" exact-current "$ruleset_id" "$phase_version" "phase entrypoint exists but the exact current Ruleset returned not found."
          fi
          return 2
        fi
        ;;
      *)
        cf_ruleset_diag "$phase" phase-entrypoint "$ruleset_id" "$phase_version" "rules had unsupported type '$rules_type'."
        return 2
        ;;
    esac

    printf '%s\n' "$result"
    return 0
  else
    rc=$?
    [ "$rc" -eq 3 ] && return 3
    cf_ruleset_diag "$phase" phase-entrypoint unknown unknown "Cloudflare API read failed."
    return 2
  fi
}

cf_dns_fingerprint(){
  jq -cS '{id:(.id // ""),type:(.type // ""),name:(.name // ""),content:(.content // ""),ttl:(.ttl // 0),proxied:(.proxied // false),comment:(.comment // "")}' | sha256sum | awk '{print $1}'
}

cf_rule_fingerprint(){
  jq -cS '{id:(.id // ""),ref:(.ref // ""),description:(.description // ""),expression:(.expression // ""),action:(.action // ""),action_parameters:(.action_parameters // {}),enabled:(.enabled // false)}' | sha256sum | awk '{print $1}'
}

cf_dns_intent_fingerprint(){
  jq -cS '{type:(.type // ""),name:(.name // ""),content:(.content // ""),ttl:(.ttl // 0),proxied:(.proxied // false),comment:(.comment // "")}' | sha256sum | awk '{print $1}'
}

cf_rule_intent_fingerprint(){
  jq -cS '{ref:(.ref // ""),description:(.description // ""),expression:(.expression // ""),action:(.action // ""),action_parameters:(.action_parameters // {}),enabled:(.enabled // false)}' | sha256sum | awk '{print $1}'
}

cf_origin_cert_intent_fingerprint(){
  jq -cS '{csr:(.csr // ""),hostnames:((.hostnames // []) | sort),request_type:(.request_type // ""),requested_validity:(.requested_validity // 0)}' | sha256sum | awk '{print $1}'
}

cf_get_dns_record(){
  local zone_id="$1" dns_id="$2" res rc
  if res="$(cf_get_optional "/zones/$zone_id/dns_records/$dns_id")"; then
    jq -ce '.result | select(type=="object")' <<<"$res" || return 2
    return 0
  else
    rc=$?; [ "$rc" -eq 3 ] && return 3; return 2
  fi
}

cf_get_rule(){
  local zone_id="$1" ruleset_id="$2" rule_id="$3" phase="${4:-}" rc count ruleset
  if ruleset="$(cf_resolve_exact_zone_ruleset "$zone_id" "$ruleset_id" "$phase")"; then
    :
  else
    rc=$?
    [ "$rc" -eq 3 ] && return 3
    return 2
  fi
  count="$(jq --arg id "$rule_id" '[.rules[] | select(.id==$id)] | length' <<<"$ruleset")"
  [ "$count" -eq 0 ] && return 3
  [ "$count" -eq 1 ] || return 2
  jq -c --arg id "$rule_id" '.rules[] | select(.id==$id)' <<<"$ruleset"
}

cf_get_origin_cert(){
  local cert_id="$1" res rc
  if res="$(cf_get_optional "/certificates/$cert_id")"; then
    jq -ce '.result | select(type=="object")' <<<"$res" || return 2
    return 0
  else
    rc=$?; [ "$rc" -eq 3 ] && return 3; return 2
  fi
}

cf_delete_dns_if_expected(){
  local zone_id="$1" dns_id="$2" expected="$3" current rc actual
  [ -n "$zone_id" ] && [ -n "$dns_id" ] && [ -n "$expected" ] || return 1
  if current="$(cf_get_dns_record "$zone_id" "$dns_id")"; then
    actual="$(cf_dns_fingerprint <<<"$current")"
  else
    rc=$?; [ "$rc" -eq 3 ] && return 0; return 1
  fi
  [ "$actual" = "$expected" ] || { warn "Recorded DNS $dns_id changed since Agent ownership was checkpointed; refusing automatic deletion."; return 1; }
  cf_delete_owned "/zones/$zone_id/dns_records/$dns_id"
}

cf_delete_rule_if_expected(){
  local zone_id="$1" ruleset_id="$2" rule_id="$3" expected="$4" phase="${5:-}" current rc actual
  [ -n "$zone_id" ] && [ -n "$ruleset_id" ] && [ -n "$rule_id" ] && [ -n "$expected" ] || return 1
  if current="$(cf_get_rule "$zone_id" "$ruleset_id" "$rule_id" "$phase")"; then
    actual="$(cf_rule_fingerprint <<<"$current")"
  else
    rc=$?; [ "$rc" -eq 3 ] && return 0; return 1
  fi
  [ "$actual" = "$expected" ] || { warn "Recorded Cloudflare rule $rule_id changed since Agent ownership was checkpointed; refusing automatic deletion."; return 1; }
  cf_delete_owned "/zones/$zone_id/rulesets/$ruleset_id/rules/$rule_id"
}

cf_delete_pending_dns_if_expected(){
  local zone_id="$1" dns_id="$2" expected="$3" current rc actual
  [ -n "$zone_id" ] && [ -n "$dns_id" ] && [ -n "$expected" ] || return 1
  if current="$(cf_get_dns_record "$zone_id" "$dns_id")"; then
    actual="$(cf_dns_intent_fingerprint <<<"$current")"
  else
    rc=$?; [ "$rc" -eq 3 ] && return 0; return 1
  fi
  [ "$actual" = "$expected" ] || { warn "Response-lost DNS $dns_id no longer matches the durable create representation; refusing automatic deletion."; return 1; }
  cf_delete_owned "/zones/$zone_id/dns_records/$dns_id"
}

cf_delete_pending_rule_if_expected(){
  local zone_id="$1" ruleset_id="$2" rule_id="$3" expected="$4" phase="${5:-}" current rc actual
  [ -n "$zone_id" ] && [ -n "$ruleset_id" ] && [ -n "$rule_id" ] && [ -n "$expected" ] || return 1
  if current="$(cf_get_rule "$zone_id" "$ruleset_id" "$rule_id" "$phase")"; then
    actual="$(cf_rule_intent_fingerprint <<<"$current")"
  else
    rc=$?; [ "$rc" -eq 3 ] && return 0; return 1
  fi
  [ "$actual" = "$expected" ] || { warn "Response-lost Cloudflare rule $rule_id no longer matches the durable create representation; refusing automatic deletion."; return 1; }
  cf_delete_owned "/zones/$zone_id/rulesets/$ruleset_id/rules/$rule_id"
}

cf_delete_pending_origin_cert_if_expected(){
  local cert_id="$1" expected="$2" current rc actual
  [ -n "$cert_id" ] && [ -n "$expected" ] || return 1
  if current="$(cf_get_origin_cert "$cert_id")"; then
    actual="$(cf_origin_cert_intent_fingerprint <<<"$current")"
  else
    rc=$?; [ "$rc" -eq 3 ] && return 0; return 1
  fi
  [ "$actual" = "$expected" ] || { warn "Response-lost Origin CA certificate $cert_id no longer matches the durable create representation; refusing automatic revocation."; return 1; }
  cf_delete_owned "/certificates/$cert_id"
}

cf_clear_pending_write(){
  CF_PENDING_KIND=""; CF_PENDING_ZONE=""; CF_PENDING_HOST=""; CF_PENDING_VALUE=""; CF_PENDING_PHASE=""; CF_PENDING_MARKER=""; CF_PENDING_FINGERPRINT=""
}

cf_clear_commit_intent(){
  CF_COMMIT_HOST=""; CF_COMMIT_PORT=""; CF_COMMIT_ZONE_ID=""; CF_COMMIT_ZONE_NAME=""; CF_COMMIT_DNS_ID=""; CF_COMMIT_DNS_OWNED=false
  CF_COMMIT_ORIGIN_RULESET_ID=""; CF_COMMIT_ORIGIN_RULE_ID=""; CF_COMMIT_SSL_RULESET_ID=""; CF_COMMIT_SSL_RULE_ID=""; CF_COMMIT_CERT_ID=""
  CF_COMMIT_DNS_FINGERPRINT=""; CF_COMMIT_ORIGIN_FINGERPRINT=""; CF_COMMIT_SSL_FINGERPRINT=""
}

cf_new_ownership_marker(){ openssl rand -hex 16; }

save_current_cloudflare_transaction_state(){
  save_cloudflare_transaction_state \
    "${host:-${CF_PENDING_HOST:-}}" "${zone_id:-${CF_PENDING_ZONE:-}}" \
    "${dns_id:-${CF_RESULT_DNS_ID:-}}" "${dns_action:-${CF_RESULT_DNS_ACTION:-}}" \
    "${origin_ruleset_id:-${CF_RESULT_ORIGIN_RULESET_ID:-}}" "${origin_rule_id:-${CF_RESULT_ORIGIN_RULE_ID:-}}" "${origin_action:-${CF_RESULT_ORIGIN_ACTION:-}}" \
    "${ssl_ruleset_id:-${CF_RESULT_SSL_RULESET_ID:-}}" "${ssl_rule_id:-${CF_RESULT_SSL_RULE_ID:-}}" "${ssl_action:-${CF_RESULT_SSL_ACTION:-}}" \
    "${cert_id:-${CF_RESULT_CERT_ID:-}}" \
    "${dns_fingerprint:-${CF_RESULT_DNS_FINGERPRINT:-}}" "${origin_fingerprint:-${CF_RESULT_ORIGIN_FINGERPRINT:-}}" "${ssl_fingerprint:-${CF_RESULT_SSL_FINGERPRINT:-}}"
}

cf_checkpoint_transaction(){
  save_current_cloudflare_transaction_state || die "Could not durably checkpoint the Cloudflare transaction before continuing."
}

cf_set_pending_write(){
  CF_PENDING_KIND="$1"; CF_PENDING_ZONE="$2"; CF_PENDING_HOST="$3"; CF_PENDING_VALUE="$4"; CF_PENDING_PHASE="${5:-}"; CF_PENDING_MARKER="${6:-}"; CF_PENDING_FINGERPRINT="${7:-}"
  save_current_cloudflare_transaction_state || die "Could not durably journal the Cloudflare create intent before remote mutation. No create request was sent."
}

cf_commit_pending_write(){
  local old_kind="$CF_PENDING_KIND" old_zone="$CF_PENDING_ZONE" old_host="$CF_PENDING_HOST" old_value="$CF_PENDING_VALUE" old_phase="$CF_PENDING_PHASE" old_marker="$CF_PENDING_MARKER" old_fingerprint="$CF_PENDING_FINGERPRINT"
  cf_clear_pending_write
  if save_current_cloudflare_transaction_state; then return 0; fi
  CF_PENDING_KIND="$old_kind"; CF_PENDING_ZONE="$old_zone"; CF_PENDING_HOST="$old_host"; CF_PENDING_VALUE="$old_value"; CF_PENDING_PHASE="$old_phase"; CF_PENDING_MARKER="$old_marker"; CF_PENDING_FINGERPRINT="$old_fingerprint"
  die "Cloudflare create succeeded but the confirmed result could not be durably checkpointed. Recovery intent remains active."
}

cf_finish_transaction_step(){
  if [ -n "$CF_PENDING_KIND" ]; then cf_commit_pending_write; else cf_checkpoint_transaction; fi
}

cf_set_commit_intent(){
  CF_COMMIT_HOST="$1"; CF_COMMIT_PORT="$2"; CF_COMMIT_ZONE_ID="$3"; CF_COMMIT_ZONE_NAME="$4"; CF_COMMIT_DNS_ID="$5"; CF_COMMIT_DNS_OWNED="$6"
  CF_COMMIT_ORIGIN_RULESET_ID="$7"; CF_COMMIT_ORIGIN_RULE_ID="$8"; CF_COMMIT_SSL_RULESET_ID="$9"; CF_COMMIT_SSL_RULE_ID="${10}"; CF_COMMIT_CERT_ID="${11}"
  CF_COMMIT_DNS_FINGERPRINT="${12}"; CF_COMMIT_ORIGIN_FINGERPRINT="${13}"; CF_COMMIT_SSL_FINGERPRINT="${14}"
  CF_TXN_PHASE=committing
  cf_checkpoint_transaction
}

cf_find_origin_cert_by_csr(){
  local zone_id="$1" csr="$2" page=1 total_pages=1 res ids count=0 found="" id
  while [ "$page" -le "$total_pages" ]; do
    res="$(cf_api GET "/certificates?zone_id=$zone_id&per_page=50&page=$page")" || return 2
    ids="$(jq -r --arg csr "$csr" '.result[]? | select((.csr // "") == $csr) | .id // empty' <<<"$res")"
    while IFS= read -r id; do
      [ -n "$id" ] || continue
      found="$id"; count=$((count + 1))
    done <<<"$ids"
    total_pages="$(jq -r '.result_info.total_pages // 1' <<<"$res")"
    [[ "$total_pages" =~ ^[0-9]+$ ]] || total_pages=1
    page=$((page + 1))
  done
  [ "$count" -eq 1 ] || { [ "$count" -eq 0 ] && return 1; return 2; }
  printf '%s\n' "$found"
}

cf_find_dns_by_marker(){
  local zone_id="$1" host="$2" ip="$3" marker="$4" res ids exact_count total
  res="$(cf_api GET "/zones/$zone_id/dns_records?name=$host&per_page=100")" || return 2
  ids="$(jq -r --arg ip "$ip" --arg marker "$marker" '.result[]? | select(.type=="A" and .content==$ip and .proxied==true and (.comment // "")==("Managed by AI Server Agent txn:"+$marker)) | .id // empty' <<<"$res")"
  exact_count="$(grep -cve '^$' <<<"$ids" || true)"
  if [ "$exact_count" -eq 1 ]; then grep -v '^$' <<<"$ids" | head -n1; return 0; fi
  [ "$exact_count" -eq 0 ] || return 2
  total="$(jq '.result | length' <<<"$res")"
  [ "$total" -eq 0 ] && return 1
  return 2
}


cf_find_rule_by_marker(){
  local zone_id="$1" phase="$2" ref="$3" marker="$4" entry rc ruleset_id marker_ids ref_ids id marker_count=0 ref_count=0 found=""
  if entry="$(cf_get_phase_entrypoint "$zone_id" "$phase")"; then
    ruleset_id="$(jq -r '.id' <<<"$entry")"
  else
    rc=$?
    [ "$rc" -eq 3 ] && return 1
    return 2
  fi
  marker_ids="$(jq -r --arg marker "$marker" '.rules[] | select(((.description // "") | endswith(" txn:"+$marker))) | .id' <<<"$entry")"
  ref_ids="$(jq -r --arg ref "$ref" '.rules[] | select((.ref // "")==$ref) | .id' <<<"$entry")"
  while IFS= read -r id; do [ -n "$id" ] || continue; found="$ruleset_id|$id"; marker_count=$((marker_count + 1)); done <<<"$marker_ids"
  while IFS= read -r id; do [ -n "$id" ] || continue; ref_count=$((ref_count + 1)); done <<<"$ref_ids"
  [ "$marker_count" -eq 1 ] && { printf '%s\n' "$found"; return 0; }
  [ "$marker_count" -eq 0 ] || return 2
  [ "$ref_count" -eq 0 ] && return 1
  return 2
}

cf_recover_pending_write(){
  local found rc ruleset_id rule_id
  [ -n "$CF_PENDING_KIND" ] || return 0
  case "$CF_PENDING_KIND" in
    origin-cert-create)
      if found="$(cf_find_origin_cert_by_csr "$CF_PENDING_ZONE" "$CF_PENDING_VALUE")"; then
        cf_delete_pending_origin_cert_if_expected "$found" "$CF_PENDING_FINGERPRINT" || return 1
      else
        rc=$?; [ "$rc" -eq 1 ] || return 1
      fi
      ;;
    dns-create)
      if found="$(cf_find_dns_by_marker "$CF_PENDING_ZONE" "$CF_PENDING_HOST" "$CF_PENDING_VALUE" "$CF_PENDING_MARKER")"; then
        cf_delete_pending_dns_if_expected "$CF_PENDING_ZONE" "$found" "$CF_PENDING_FINGERPRINT" || return 1
      else
        rc=$?; [ "$rc" -eq 1 ] || return 1
      fi
      ;;
    origin-rule-create|ssl-rule-create)
      if found="$(cf_find_rule_by_marker "$CF_PENDING_ZONE" "$CF_PENDING_PHASE" "$CF_PENDING_VALUE" "$CF_PENDING_MARKER")"; then
        IFS='|' read -r ruleset_id rule_id <<<"$found"
        cf_delete_pending_rule_if_expected "$CF_PENDING_ZONE" "$ruleset_id" "$rule_id" "$CF_PENDING_FINGERPRINT" "$CF_PENDING_PHASE" || return 1
      else
        rc=$?; [ "$rc" -eq 1 ] || return 1
      fi
      ;;
    *) return 1 ;;
  esac
  cf_clear_pending_write
}

delete_recorded_cloudflare_resources(){
  local zone_id="$1" dns_id="$2" dns_owned="$3" origin_ruleset="$4" origin_rule="$5" ssl_ruleset="$6" ssl_rule="$7" cert_id="$8" dns_fingerprint="${9:-}" origin_fingerprint="${10:-}" ssl_fingerprint="${11:-}" failed=0
  if [ "$dns_owned" = "true" ] && [ -n "$dns_id" ] && ! cf_delete_dns_if_expected "$zone_id" "$dns_id" "$dns_fingerprint"; then warn "Could not safely delete recorded Agent-owned DNS record $dns_id; ownership representation was preserved for manual resolution."; failed=1; fi
  if [ -n "$origin_rule" ] && [ -n "$origin_ruleset" ] && ! cf_delete_rule_if_expected "$zone_id" "$origin_ruleset" "$origin_rule" "$origin_fingerprint" http_request_origin; then warn "Could not safely delete recorded Agent-owned Origin Rule $origin_rule; ownership representation was preserved for manual resolution."; failed=1; fi
  if [ -n "$ssl_rule" ] && [ -n "$ssl_ruleset" ] && ! cf_delete_rule_if_expected "$zone_id" "$ssl_ruleset" "$ssl_rule" "$ssl_fingerprint" http_config_settings; then warn "Could not safely delete recorded Agent-owned Configuration Rule $ssl_rule; ownership representation was preserved for manual resolution."; failed=1; fi
  if [ -n "$cert_id" ] && ! cf_delete_owned "/certificates/$cert_id"; then warn "Could not revoke recorded Origin CA certificate $cert_id."; failed=1; fi
  [ "$failed" -eq 0 ]
}

cf_find_zone(){
  local host="$1" candidate res id
  candidate="$host"
  while [[ "$candidate" == *.* ]]; do
    res="$(cf_api GET "/zones?name=$candidate&status=active&per_page=1")" || die "Cloudflare zone lookup failed. Check token access."
    id="$(jq -r '.result[0].id // empty' <<<"$res")"
    if [ -n "$id" ]; then printf '%s|%s\n' "$id" "$candidate"; return 0; fi
    candidate="${candidate#*.}"
  done
  die "No active Cloudflare zone was found for $host using this token."
}

cf_public_ipv4(){
  local ip
  ip="${AI_SERVER_AGENT_PUBLIC_IPV4:-}"
  if [ -z "$ip" ]; then ip="$(curl -4fsS https://www.cloudflare.com/cdn-cgi/trace 2>/dev/null | sed -n 's/^ip=//p' | head -n1 || true)"; fi
  if [[ ! "$ip" =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}$ ]] && ui_has_interactive_tty; then ip="$(prompt_value 'Public IPv4 address for this server')"; fi
  [[ "$ip" =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}$ ]] || die "Could not determine a public IPv4 address. Set AI_SERVER_AGENT_PUBLIC_IPV4."
  printf '%s\n' "$ip"
}

cf_issue_origin_cert(){
  local zone_id="$1" host="$2" stage="$3" key="$stage/new.key" csr="$stage/new.csr" crt="$stage/new.crt" csr_value body res key_pub cert_pub pending_fingerprint cert_record
  CF_RESULT_CERT_ID=""
  umask 077
  openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048 -out "$key" >/dev/null 2>&1
  openssl req -new -sha256 -key "$key" -out "$csr" -subj "/CN=$host" -addext "subjectAltName=DNS:$host"
  csr_value="$(cat "$csr")"
  body="$(jq -n --arg csr "$csr_value" --arg host "$host" '{hostnames:[$host],request_type:"origin-rsa",requested_validity:1095,csr:$csr}')"
  pending_fingerprint="$(cf_origin_cert_intent_fingerprint <<<"$body")"
  cf_set_pending_write origin-cert-create "$zone_id" "$host" "$csr_value" "" "" "$pending_fingerprint"
  res="$(cf_api POST '/certificates' "$body")" || die "Cloudflare Origin CA certificate issuance response was not confirmed. Durable transaction recovery will verify the exact create representation before any cleanup."
  cert_record="$(jq -ce '.result | select(type=="object")' <<<"$res")" || die "Cloudflare returned an invalid Origin CA certificate response."
  [ "$(cf_origin_cert_intent_fingerprint <<<"$cert_record")" = "$pending_fingerprint" ] || die "Cloudflare returned Origin CA certificate metadata that does not match the durable create representation."
  jq -r '.certificate // empty' <<<"$cert_record" > "$crt"
  CF_RESULT_CERT_ID="$(jq -r '.id // empty' <<<"$cert_record")"
  [ -s "$crt" ] && [ -n "$CF_RESULT_CERT_ID" ] || die "Cloudflare returned an incomplete Origin CA certificate response."
  openssl pkey -in "$key" -check -noout >/dev/null 2>&1 || die "Generated private key failed validation."
  openssl x509 -in "$crt" -noout -checkhost "$host" >/dev/null || die "Issued certificate does not match $host."
  key_pub="$(openssl pkey -in "$key" -pubout -outform DER 2>/dev/null | sha256sum | awk '{print $1}')"
  cert_pub="$(openssl x509 -in "$crt" -pubkey -noout 2>/dev/null | openssl pkey -pubin -outform DER 2>/dev/null | sha256sum | awk '{print $1}')"
  [ "$key_pub" = "$cert_pub" ] || die "Issued certificate does not match the generated private key."
}

cf_reconcile_dns(){
  local zone_id="$1" host="$2" ip="$3" owned_dns_id="${4:-}" owned_fingerprint="${5:-}" res count id type content proxied record current_fingerprint comment body marker pending_fingerprint
  CF_RESULT_DNS_ID=""; CF_RESULT_DNS_OWNED=false; CF_RESULT_DNS_ACTION=""; CF_RESULT_DNS_FINGERPRINT=""
  res="$(cf_api GET "/zones/$zone_id/dns_records?name=$host&per_page=100")" || die "Cloudflare DNS lookup failed."
  count="$(jq '.result | length' <<<"$res")"
  if [ "$count" -eq 0 ]; then
    marker="$(cf_new_ownership_marker)"; comment="Managed by AI Server Agent txn:$marker"
    body="$(jq -n --arg name "$host" --arg ip "$ip" --arg comment "$comment" '{type:"A",name:$name,content:$ip,ttl:1,proxied:true,comment:$comment}')"
    pending_fingerprint="$(cf_dns_intent_fingerprint <<<"$body")"
    cf_set_pending_write dns-create "$zone_id" "$host" "$ip" "" "$marker" "$pending_fingerprint"
    res="$(cf_api POST "/zones/$zone_id/dns_records" "$body" dns)" || die "Cloudflare DNS create response was not confirmed. Durable transaction recovery will verify the exact create representation before any cleanup."
    id="$(jq -r '.result.id // empty' <<<"$res")"; [ -n "$id" ] || die "Cloudflare did not return the created DNS record ID."
    record="$(jq -ce '.result | select(type=="object")' <<<"$res")" || die "Cloudflare returned an invalid created DNS record."
    CF_RESULT_DNS_ID="$id"; CF_RESULT_DNS_OWNED=true; CF_RESULT_DNS_ACTION=created; CF_RESULT_DNS_FINGERPRINT="$(cf_dns_fingerprint <<<"$record")"
    return
  fi
  [ "$count" -eq 1 ] || die "Multiple DNS records already exist for $host. Refusing ambiguous replacement.$(cf_conflict_guidance "$host" dns)"
  record="$(jq -ce '.result[0] | select(type=="object")' <<<"$res")" || die "Cloudflare DNS response was invalid."
  id="$(jq -r '.id' <<<"$record")"; type="$(jq -r '.type' <<<"$record")"; content="$(jq -r '.content' <<<"$record")"; proxied="$(jq -r '.proxied' <<<"$record")"
  [ "$type" = "A" ] || die "$host already has a $type record. Use another hostname or resolve the DNS conflict manually.$(cf_conflict_guidance "$host" dns)"
  current_fingerprint="$(cf_dns_fingerprint <<<"$record")"
  CF_RESULT_DNS_ID="$id"; CF_RESULT_DNS_FINGERPRINT="$current_fingerprint"
  if [ -n "$owned_dns_id" ]; then
    [ "$id" = "$owned_dns_id" ] || die "The DNS record ID for $host no longer matches recorded Agent ownership. Refusing to adopt or modify the replacement record.$(cf_conflict_guidance "$host" dns)"
    [ -z "$owned_fingerprint" ] || [ "$owned_fingerprint" = "$current_fingerprint" ] || die "The recorded Agent-owned DNS representation changed outside this transaction. Refusing automatic mutation; resolve the Cloudflare drift explicitly."
    CF_RESULT_DNS_OWNED=true
    [ "$content" = "$ip" ] && [ "$proxied" = "true" ] || die "The Agent-owned DNS record needs an in-place update, but Cloudflare DNS mutation has no conditional compare-and-swap used by this manager. Refusing to overwrite concurrent state; clean up or reconcile the record explicitly, then rerun setup."
    return
  fi
  [ "$content" = "$ip" ] && [ "$proxied" = "true" ] || die "Existing A record for $host is not recorded as Agent-owned and does not match this server. Refusing to modify or adopt it automatically. Use another hostname or update/remove that record manually, then rerun setup.$(cf_conflict_guidance "$host" dns)"
  CF_RESULT_DNS_OWNED=false
}

cf_reconcile_origin_rule(){
  local zone_id="$1" host="$2" port="$3" owned_ruleset="${4:-}" owned_rule="${5:-}" owned_fingerprint="${6:-}"
  local phase_entry rc ruleset_id rule_ref ref_match id_count rule_body create_body res ruleset marker pending_rule_body ruleset_desc verify_id rule current_fingerprint pending_fingerprint semantic_ids semantic_count
  CF_RESULT_ORIGIN_RULESET_ID=""; CF_RESULT_ORIGIN_RULE_ID=""; CF_RESULT_ORIGIN_ACTION=""; CF_RESULT_ORIGIN_FINGERPRINT=""
  rule_ref="ai_server_agent_$(printf '%s' "$host" | sha256sum | cut -c1-16)"
  rule_body="$(jq -n --arg ref "$rule_ref" --arg host "$host" --argjson port "$port" '{ref:$ref,description:"AI Server Agent origin port",expression:("http.host eq \""+$host+"\""),action:"route",action_parameters:{origin:{port:$port}},enabled:true}')"
  if phase_entry="$(cf_get_phase_entrypoint "$zone_id" http_request_origin)"; then
    ruleset_id="$(jq -r '.id' <<<"$phase_entry")"
    ruleset="$(jq -cn --argjson result "$phase_entry" '{success:true,result:$result}')"
  else
    rc=$?
    [ "$rc" -eq 3 ] || die "Cloudflare Origin Rules reconciliation could not obtain a trustworthy phase Ruleset. See the Cloudflare Rulesets diagnostic above; no Rule mutation was attempted."
    ruleset_id=""
  fi
  if [ -z "$ruleset_id" ]; then
    marker="$(cf_new_ownership_marker)"; ruleset_desc="Hostname-scoped origin routing managed by AI Server Agent"
    pending_rule_body="$(jq -n --arg ref "$rule_ref" --arg host "$host" --argjson port "$port" --arg desc "AI Server Agent origin port txn:$marker" '{ref:$ref,description:$desc,expression:("http.host eq \""+$host+"\""),action:"route",action_parameters:{origin:{port:$port}},enabled:true}')"
    pending_fingerprint="$(cf_rule_intent_fingerprint <<<"$pending_rule_body")"
    create_body="$(jq -n --argjson rule "$pending_rule_body" --arg desc "$ruleset_desc" '{name:"AI Server Agent Origin Rules",description:$desc,kind:"zone",phase:"http_request_origin",rules:[$rule]}')"
    cf_set_pending_write origin-rule-create "$zone_id" "$host" "$rule_ref" http_request_origin "$marker" "$pending_fingerprint"
    res="$(cf_api POST "/zones/$zone_id/rulesets" "$create_body" origin)" || die "Cloudflare Origin Rules create response was not confirmed. Durable recovery will verify the exact marked rule representation before any cleanup."
    CF_RESULT_ORIGIN_RULESET_ID="$(jq -r '.result.id // empty' <<<"$res")"; CF_RESULT_ORIGIN_RULE_ID="$(jq -r '.result.rules[0].id // empty' <<<"$res")"; CF_RESULT_ORIGIN_ACTION=created
    [ -n "$CF_RESULT_ORIGIN_RULESET_ID" ] && [ -n "$CF_RESULT_ORIGIN_RULE_ID" ] || die "Cloudflare did not return the created Origin Rules IDs."
    rule="$(jq -ce '.result.rules[0] | select(type=="object")' <<<"$res")" || die "Cloudflare returned an invalid created Origin Rule."
    [ "$(cf_rule_intent_fingerprint <<<"$rule")" = "$pending_fingerprint" ] || die "Cloudflare returned an Origin Rule that does not match the requested transaction intent."
    CF_RESULT_ORIGIN_FINGERPRINT="$(cf_rule_fingerprint <<<"$rule")"
    ruleset_id="$CF_RESULT_ORIGIN_RULESET_ID"
  else
    ref_match="$(jq -r --arg ref "$rule_ref" '.result.rules[]? | select(.ref==$ref) | .id' <<<"$ruleset" | head -n1)"
    semantic_ids="$(jq -r --arg host "$host" --argjson port "$port" '
      .result.rules[]?
      | ((.expression // "") | gsub("\\s+";"")) as $expr
      | select(.enabled == true and .action == "route" and (.action_parameters.origin.port // null) == $port and ($expr == ("http.hosteq\"" + $host + "\"") or $expr == ("(http.hosteq\"" + $host + "\")")))
      | .id // empty
    ' <<<"$ruleset")"
    semantic_count="$(grep -cve '^$' <<<"$semantic_ids" || true)"
    if [ -n "$owned_rule" ]; then
      [ "$owned_ruleset" = "$ruleset_id" ] || die "The recorded Agent-owned Origin Rule ruleset no longer matches the current phase entrypoint. Refusing to create or adopt a replacement automatically."
      id_count="$(jq --arg id "$owned_rule" '[.result.rules[] | select(.id==$id)] | length' <<<"$ruleset")"
      [ "$id_count" -le 1 ] || die "Cloudflare returned duplicate entries for the recorded Agent-owned Origin Rule ID. Refusing ambiguous reconciliation."
      rule="$(jq -c --arg id "$owned_rule" '.result.rules[] | select(.id==$id)' <<<"$ruleset")"
      if [ -n "$rule" ]; then
        current_fingerprint="$(cf_rule_fingerprint <<<"$rule")"
        [ -z "$owned_fingerprint" ] || [ "$owned_fingerprint" = "$current_fingerprint" ] || die "The recorded Agent-owned Origin Rule changed outside this transaction. Refusing automatic mutation; resolve the Cloudflare drift explicitly."
        jq -e --argjson expected "$rule_body" '.ref==$expected.ref and .expression==$expected.expression and .action==$expected.action and .action_parameters==$expected.action_parameters and .enabled==$expected.enabled' >/dev/null <<<"$rule" || die "The Agent-owned Origin Rule no longer matches the requested canonical state. Refusing an unconditional in-place update; clean up or reconcile it explicitly, then rerun setup."
        if [ "$semantic_count" -gt 1 ]; then
          warn "Cloudflare diagnostic: found $semantic_count equivalent Origin Rules in ruleset $ruleset_id for $host:$port; continuing with recorded Agent-owned rule $owned_rule and preserving external equivalents."
        fi
        CF_RESULT_ORIGIN_RULESET_ID="$ruleset_id"; CF_RESULT_ORIGIN_RULE_ID="$owned_rule"; CF_RESULT_ORIGIN_FINGERPRINT="$current_fingerprint"
      elif [ -n "$ref_match" ]; then
        die "An Origin Rule uses the Agent ref but is not the rule recorded as Agent-owned. Refusing to adopt or overwrite it.$(cf_conflict_guidance "$host" origin)"
      else
        [ "$semantic_count" -eq 0 ] || die "The recorded Agent-owned Origin Rule is absent, but Cloudflare already has $semantic_count equivalent external Origin Rule(s) in ruleset $ruleset_id for $host:$port. Refusing to recreate a duplicate or adopt external rules automatically.$(cf_conflict_guidance "$host" origin)"
        marker="$(cf_new_ownership_marker)"
        pending_rule_body="$(jq -n --arg ref "$rule_ref" --arg host "$host" --argjson port "$port" --arg desc "AI Server Agent origin port txn:$marker" '{ref:$ref,description:$desc,expression:("http.host eq \""+$host+"\""),action:"route",action_parameters:{origin:{port:$port}},enabled:true}')"
        pending_fingerprint="$(cf_rule_intent_fingerprint <<<"$pending_rule_body")"
        cf_set_pending_write origin-rule-create "$zone_id" "$host" "$rule_ref" http_request_origin "$marker" "$pending_fingerprint"
        res="$(cf_api POST "/zones/$zone_id/rulesets/$ruleset_id/rules" "$pending_rule_body" origin)" || die "Cloudflare Origin Rule recreate response was not confirmed. Durable recovery will verify the exact marked rule representation before any cleanup."
        [ "$(jq -r '.result.id // empty' <<<"$res")" = "$ruleset_id" ] || die "Cloudflare returned an unexpected Origin Ruleset ID after rule creation."
        rule="$(jq -ce --arg ref "$rule_ref" --arg marker "$marker" '[.result.rules[]? | select(.ref==$ref and ((.description // "") | endswith(" txn:"+$marker)))] | select(length==1) | .[0]' <<<"$res")" || die "Cloudflare returned an invalid or ambiguous recreated Origin Rule."
        [ "$(cf_rule_intent_fingerprint <<<"$rule")" = "$pending_fingerprint" ] || die "Cloudflare returned a recreated Origin Rule that does not match the requested transaction intent."
        CF_RESULT_ORIGIN_RULESET_ID="$ruleset_id"; CF_RESULT_ORIGIN_RULE_ID="$(jq -r '.id // empty' <<<"$rule")"; CF_RESULT_ORIGIN_ACTION=created
        [ -n "$CF_RESULT_ORIGIN_RULE_ID" ] || die "Cloudflare did not return the recreated Origin Rule ID."
        CF_RESULT_ORIGIN_FINGERPRINT="$(cf_rule_fingerprint <<<"$rule")"
        log "Cloudflare diagnostic: Origin rule create response matched rule $CF_RESULT_ORIGIN_RULE_ID in ruleset $ruleset_id."
      fi
    else
      [ -z "$ref_match" ] || die "An unowned Origin Rule already uses the Agent ref. Refusing to adopt or overwrite it.$(cf_conflict_guidance "$host" origin)"
      [ "$semantic_count" -eq 0 ] || die "Cloudflare already has $semantic_count equivalent external Origin Rule(s) in ruleset $ruleset_id for $host:$port. Refusing to create a duplicate or adopt external rules automatically.$(cf_conflict_guidance "$host" origin)"
      marker="$(cf_new_ownership_marker)"
      pending_rule_body="$(jq -n --arg ref "$rule_ref" --arg host "$host" --argjson port "$port" --arg desc "AI Server Agent origin port txn:$marker" '{ref:$ref,description:$desc,expression:("http.host eq \""+$host+"\""),action:"route",action_parameters:{origin:{port:$port}},enabled:true}')"
      pending_fingerprint="$(cf_rule_intent_fingerprint <<<"$pending_rule_body")"
      cf_set_pending_write origin-rule-create "$zone_id" "$host" "$rule_ref" http_request_origin "$marker" "$pending_fingerprint"
      res="$(cf_api POST "/zones/$zone_id/rulesets/$ruleset_id/rules" "$pending_rule_body" origin)" || die "Cloudflare Origin Rule create response was not confirmed. Durable recovery will verify the exact marked rule representation before any cleanup."
      [ "$(jq -r '.result.id // empty' <<<"$res")" = "$ruleset_id" ] || die "Cloudflare returned an unexpected Origin Ruleset ID after rule creation."
      rule="$(jq -ce --arg ref "$rule_ref" --arg marker "$marker" '[.result.rules[]? | select(.ref==$ref and ((.description // "") | endswith(" txn:"+$marker)))] | select(length==1) | .[0]' <<<"$res")" || die "Cloudflare returned an invalid or ambiguous created Origin Rule."
      [ "$(cf_rule_intent_fingerprint <<<"$rule")" = "$pending_fingerprint" ] || die "Cloudflare returned an Origin Rule that does not match the requested transaction intent."
      CF_RESULT_ORIGIN_RULESET_ID="$ruleset_id"; CF_RESULT_ORIGIN_RULE_ID="$(jq -r '.id // empty' <<<"$rule")"; CF_RESULT_ORIGIN_ACTION=created
      [ -n "$CF_RESULT_ORIGIN_RULE_ID" ] || die "Cloudflare did not return the created Origin Rule ID."
      CF_RESULT_ORIGIN_FINGERPRINT="$(cf_rule_fingerprint <<<"$rule")"
      log "Cloudflare diagnostic: Origin rule create response matched rule $CF_RESULT_ORIGIN_RULE_ID in ruleset $ruleset_id."
    fi
  fi
  ruleset="$(cf_resolve_exact_zone_ruleset "$zone_id" "$ruleset_id" http_request_origin)" || die "Could not verify Cloudflare Origin Rule from a trustworthy Ruleset response. See the Cloudflare Rulesets diagnostic above."
  if [ -n "$CF_PENDING_MARKER" ]; then
    rule="$(jq -c --arg ref "$rule_ref" --arg marker "$CF_PENDING_MARKER" '.rules[]? | select(.ref==$ref and ((.description // "") | endswith(" txn:"+$marker)))' <<<"$ruleset" | head -n1)"
  else
    rule="$(jq -c --arg id "$CF_RESULT_ORIGIN_RULE_ID" --arg ref "$rule_ref" '.rules[]? | select(.id==$id and .ref==$ref)' <<<"$ruleset" | head -n1)"
  fi
  [ -n "$rule" ] || die "Cloudflare Origin Rule was not reconciled cleanly."
  verify_id="$(jq -r '.id // empty' <<<"$rule")"
  [ -z "$CF_RESULT_ORIGIN_RULE_ID" ] || [ "$CF_RESULT_ORIGIN_RULE_ID" = "$verify_id" ] || die "Cloudflare Origin Rule verification returned an unexpected rule ID."
  current_fingerprint="$(cf_rule_fingerprint <<<"$rule")"
  [ -z "$CF_RESULT_ORIGIN_FINGERPRINT" ] || [ "$CF_RESULT_ORIGIN_FINGERPRINT" = "$current_fingerprint" ] || die "Cloudflare Origin Rule changed during reconciliation. Refusing to checkpoint ambiguous ownership."
  CF_RESULT_ORIGIN_RULESET_ID="$ruleset_id"; CF_RESULT_ORIGIN_RULE_ID="$verify_id"; CF_RESULT_ORIGIN_FINGERPRINT="$current_fingerprint"
}

cf_reconcile_ssl_config_rule(){
  local zone_id="$1" host="$2" owned_ruleset="${3:-}" owned_rule="${4:-}" owned_fingerprint="${5:-}"
  local phase_entry rc ruleset_id rule_ref ref_match id_count rule_body create_body res ruleset marker pending_rule_body ruleset_desc verify_id rule current_fingerprint pending_fingerprint semantic_ids semantic_count
  CF_RESULT_SSL_RULESET_ID=""; CF_RESULT_SSL_RULE_ID=""; CF_RESULT_SSL_ACTION=""; CF_RESULT_SSL_FINGERPRINT=""
  rule_ref="ai_server_agent_ssl_$(printf '%s' "$host" | sha256sum | cut -c1-16)"
  rule_body="$(jq -n --arg ref "$rule_ref" --arg host "$host" '{ref:$ref,description:"AI Server Agent strict SSL",expression:("http.host eq \""+$host+"\""),action:"set_config",action_parameters:{ssl:"strict"},enabled:true}')"
  if phase_entry="$(cf_get_phase_entrypoint "$zone_id" http_config_settings)"; then
    ruleset_id="$(jq -r '.id' <<<"$phase_entry")"
    ruleset="$(jq -cn --argjson result "$phase_entry" '{success:true,result:$result}')"
  else
    rc=$?
    [ "$rc" -eq 3 ] || die "Cloudflare Configuration Rules reconciliation could not obtain a trustworthy phase Ruleset. See the Cloudflare Rulesets diagnostic above; no Rule mutation was attempted."
    ruleset_id=""
  fi
  if [ -z "$ruleset_id" ]; then
    marker="$(cf_new_ownership_marker)"; ruleset_desc="Hostname-scoped configuration managed by AI Server Agent"
    pending_rule_body="$(jq -n --arg ref "$rule_ref" --arg host "$host" --arg desc "AI Server Agent strict SSL txn:$marker" '{ref:$ref,description:$desc,expression:("http.host eq \""+$host+"\""),action:"set_config",action_parameters:{ssl:"strict"},enabled:true}')"
    pending_fingerprint="$(cf_rule_intent_fingerprint <<<"$pending_rule_body")"
    create_body="$(jq -n --argjson rule "$pending_rule_body" --arg desc "$ruleset_desc" '{name:"AI Server Agent Configuration Rules",description:$desc,kind:"zone",phase:"http_config_settings",rules:[$rule]}')"
    cf_set_pending_write ssl-rule-create "$zone_id" "$host" "$rule_ref" http_config_settings "$marker" "$pending_fingerprint"
    res="$(cf_api POST "/zones/$zone_id/rulesets" "$create_body" ssl)" || die "Cloudflare Configuration Rules create response was not confirmed. Durable recovery will verify the exact marked rule representation before any cleanup."
    CF_RESULT_SSL_RULESET_ID="$(jq -r '.result.id // empty' <<<"$res")"; CF_RESULT_SSL_RULE_ID="$(jq -r '.result.rules[0].id // empty' <<<"$res")"; CF_RESULT_SSL_ACTION=created
    [ -n "$CF_RESULT_SSL_RULESET_ID" ] && [ -n "$CF_RESULT_SSL_RULE_ID" ] || die "Cloudflare did not return the created Configuration Rules IDs."
    rule="$(jq -ce '.result.rules[0] | select(type=="object")' <<<"$res")" || die "Cloudflare returned an invalid created Configuration Rule."
    [ "$(cf_rule_intent_fingerprint <<<"$rule")" = "$pending_fingerprint" ] || die "Cloudflare returned a Configuration Rule that does not match the requested transaction intent."
    CF_RESULT_SSL_FINGERPRINT="$(cf_rule_fingerprint <<<"$rule")"
    ruleset_id="$CF_RESULT_SSL_RULESET_ID"
  else
    ref_match="$(jq -r --arg ref "$rule_ref" '.result.rules[]? | select(.ref==$ref) | .id' <<<"$ruleset" | head -n1)"
    semantic_ids="$(jq -r --arg host "$host" '
      .result.rules[]?
      | ((.expression // "") | gsub("\\s+";"")) as $expr
      | select(.enabled == true and .action == "set_config" and (.action_parameters.ssl // "") == "strict" and ($expr == ("http.hosteq\"" + $host + "\"") or $expr == ("(http.hosteq\"" + $host + "\")")))
      | .id // empty
    ' <<<"$ruleset")"
    semantic_count="$(grep -cve '^$' <<<"$semantic_ids" || true)"
    if [ -n "$owned_rule" ]; then
      [ "$owned_ruleset" = "$ruleset_id" ] || die "The recorded Agent-owned Configuration Rule ruleset no longer matches the current phase entrypoint. Refusing to create or adopt a replacement automatically."
      id_count="$(jq --arg id "$owned_rule" '[.result.rules[] | select(.id==$id)] | length' <<<"$ruleset")"
      [ "$id_count" -le 1 ] || die "Cloudflare returned duplicate entries for the recorded Agent-owned Configuration Rule ID. Refusing ambiguous reconciliation."
      rule="$(jq -c --arg id "$owned_rule" '.result.rules[] | select(.id==$id)' <<<"$ruleset")"
      if [ -n "$rule" ]; then
        current_fingerprint="$(cf_rule_fingerprint <<<"$rule")"
        [ -z "$owned_fingerprint" ] || [ "$owned_fingerprint" = "$current_fingerprint" ] || die "The recorded Agent-owned Configuration Rule changed outside this transaction. Refusing automatic mutation; resolve the Cloudflare drift explicitly."
        jq -e --argjson expected "$rule_body" '.ref==$expected.ref and .expression==$expected.expression and .action==$expected.action and .action_parameters==$expected.action_parameters and .enabled==$expected.enabled' >/dev/null <<<"$rule" || die "The Agent-owned Configuration Rule no longer matches strict hostname-scoped canonical state. Refusing an unconditional in-place update; clean up or reconcile it explicitly, then rerun setup."
        if [ "$semantic_count" -gt 1 ]; then
          warn "Cloudflare diagnostic: found $semantic_count equivalent strict SSL Configuration Rules in ruleset $ruleset_id for $host; continuing with recorded Agent-owned rule $owned_rule and preserving external equivalents."
        fi
        CF_RESULT_SSL_RULESET_ID="$ruleset_id"; CF_RESULT_SSL_RULE_ID="$owned_rule"; CF_RESULT_SSL_FINGERPRINT="$current_fingerprint"
      elif [ -n "$ref_match" ]; then
        die "A Configuration Rule uses the Agent SSL ref but is not the rule recorded as Agent-owned. Refusing to adopt or overwrite it.$(cf_conflict_guidance "$host" ssl)"
      else
        [ "$semantic_count" -eq 0 ] || die "The recorded Agent-owned Configuration Rule is absent, but Cloudflare already has $semantic_count equivalent external strict SSL Configuration Rule(s) in ruleset $ruleset_id for $host. Refusing to recreate a duplicate or adopt external rules automatically.$(cf_conflict_guidance "$host" ssl)"
        marker="$(cf_new_ownership_marker)"
        pending_rule_body="$(jq -n --arg ref "$rule_ref" --arg host "$host" --arg desc "AI Server Agent strict SSL txn:$marker" '{ref:$ref,description:$desc,expression:("http.host eq \""+$host+"\""),action:"set_config",action_parameters:{ssl:"strict"},enabled:true}')"
        pending_fingerprint="$(cf_rule_intent_fingerprint <<<"$pending_rule_body")"
        cf_set_pending_write ssl-rule-create "$zone_id" "$host" "$rule_ref" http_config_settings "$marker" "$pending_fingerprint"
        res="$(cf_api POST "/zones/$zone_id/rulesets/$ruleset_id/rules" "$pending_rule_body" ssl)" || die "Cloudflare Configuration Rule recreate response was not confirmed. Durable recovery will verify the exact marked rule representation before any cleanup."
        [ "$(jq -r '.result.id // empty' <<<"$res")" = "$ruleset_id" ] || die "Cloudflare returned an unexpected Configuration Ruleset ID after rule creation."
        rule="$(jq -ce --arg ref "$rule_ref" --arg marker "$marker" '[.result.rules[]? | select(.ref==$ref and .action=="set_config" and .action_parameters.ssl=="strict" and ((.description // "") | endswith(" txn:"+$marker)))] | select(length==1) | .[0]' <<<"$res")" || die "Cloudflare returned an invalid or ambiguous recreated Configuration Rule."
        [ "$(cf_rule_intent_fingerprint <<<"$rule")" = "$pending_fingerprint" ] || die "Cloudflare returned a recreated Configuration Rule that does not match the requested transaction intent."
        CF_RESULT_SSL_RULESET_ID="$ruleset_id"; CF_RESULT_SSL_RULE_ID="$(jq -r '.id // empty' <<<"$rule")"; CF_RESULT_SSL_ACTION=created
        [ -n "$CF_RESULT_SSL_RULE_ID" ] || die "Cloudflare did not return the recreated Configuration Rule ID."
        CF_RESULT_SSL_FINGERPRINT="$(cf_rule_fingerprint <<<"$rule")"
        log "Cloudflare diagnostic: Configuration rule create response matched rule $CF_RESULT_SSL_RULE_ID in ruleset $ruleset_id."
      fi
    else
      [ -z "$ref_match" ] || die "An unowned Configuration Rule already uses the Agent SSL ref. Refusing to adopt or overwrite it.$(cf_conflict_guidance "$host" ssl)"
      [ "$semantic_count" -eq 0 ] || die "Cloudflare already has $semantic_count equivalent external strict SSL Configuration Rule(s) in ruleset $ruleset_id for $host. Refusing to create a duplicate or adopt external rules automatically.$(cf_conflict_guidance "$host" ssl)"
      marker="$(cf_new_ownership_marker)"
      pending_rule_body="$(jq -n --arg ref "$rule_ref" --arg host "$host" --arg desc "AI Server Agent strict SSL txn:$marker" '{ref:$ref,description:$desc,expression:("http.host eq \""+$host+"\""),action:"set_config",action_parameters:{ssl:"strict"},enabled:true}')"
      pending_fingerprint="$(cf_rule_intent_fingerprint <<<"$pending_rule_body")"
      cf_set_pending_write ssl-rule-create "$zone_id" "$host" "$rule_ref" http_config_settings "$marker" "$pending_fingerprint"
      res="$(cf_api POST "/zones/$zone_id/rulesets/$ruleset_id/rules" "$pending_rule_body" ssl)" || die "Cloudflare Configuration Rule create response was not confirmed. Durable recovery will verify the exact marked rule representation before any cleanup."
      [ "$(jq -r '.result.id // empty' <<<"$res")" = "$ruleset_id" ] || die "Cloudflare returned an unexpected Configuration Ruleset ID after rule creation."
      rule="$(jq -ce --arg ref "$rule_ref" --arg marker "$marker" '[.result.rules[]? | select(.ref==$ref and .action=="set_config" and .action_parameters.ssl=="strict" and ((.description // "") | endswith(" txn:"+$marker)))] | select(length==1) | .[0]' <<<"$res")" || die "Cloudflare returned an invalid or ambiguous created Configuration Rule."
      [ "$(cf_rule_intent_fingerprint <<<"$rule")" = "$pending_fingerprint" ] || die "Cloudflare returned a Configuration Rule that does not match the requested transaction intent."
      CF_RESULT_SSL_RULESET_ID="$ruleset_id"; CF_RESULT_SSL_RULE_ID="$(jq -r '.id // empty' <<<"$rule")"; CF_RESULT_SSL_ACTION=created
      [ -n "$CF_RESULT_SSL_RULE_ID" ] || die "Cloudflare did not return the created Configuration Rule ID."
      CF_RESULT_SSL_FINGERPRINT="$(cf_rule_fingerprint <<<"$rule")"
      log "Cloudflare diagnostic: Configuration rule create response matched rule $CF_RESULT_SSL_RULE_ID in ruleset $ruleset_id."
    fi
  fi
  ruleset="$(cf_resolve_exact_zone_ruleset "$zone_id" "$ruleset_id" http_config_settings)" || die "Could not verify Cloudflare strict SSL Configuration Rule from a trustworthy Ruleset response. See the Cloudflare Rulesets diagnostic above."
  if [ -n "$CF_PENDING_MARKER" ]; then
    rule="$(jq -c --arg ref "$rule_ref" --arg marker "$CF_PENDING_MARKER" '.rules[]? | select(.ref==$ref and .action=="set_config" and .action_parameters.ssl=="strict" and ((.description // "") | endswith(" txn:"+$marker)))' <<<"$ruleset" | head -n1)"
  else
    rule="$(jq -c --arg id "$CF_RESULT_SSL_RULE_ID" --arg ref "$rule_ref" '.rules[]? | select(.id==$id and .ref==$ref and .action=="set_config" and .action_parameters.ssl=="strict")' <<<"$ruleset" | head -n1)"
  fi
  [ -n "$rule" ] || die "Cloudflare strict SSL Configuration Rule was not reconciled cleanly."
  verify_id="$(jq -r '.id // empty' <<<"$rule")"
  [ -z "$CF_RESULT_SSL_RULE_ID" ] || [ "$CF_RESULT_SSL_RULE_ID" = "$verify_id" ] || die "Cloudflare Configuration Rule verification returned an unexpected rule ID."
  current_fingerprint="$(cf_rule_fingerprint <<<"$rule")"
  [ -z "$CF_RESULT_SSL_FINGERPRINT" ] || [ "$CF_RESULT_SSL_FINGERPRINT" = "$current_fingerprint" ] || die "Cloudflare Configuration Rule changed during reconciliation. Refusing to checkpoint ambiguous ownership."
  CF_RESULT_SSL_RULESET_ID="$ruleset_id"; CF_RESULT_SSL_RULE_ID="$verify_id"; CF_RESULT_SSL_FINGERPRINT="$current_fingerprint"
}

save_cloudflare_state(){
  local host="$1" port="$2" zone_id="$3" zone_name="$4" dns_id="$5" dns_owned="$6" origin_ruleset_id="$7" origin_rule_id="$8" ssl_ruleset_id="$9" ssl_rule_id="${10}" cert_id="${11}" dns_fingerprint="${12}" origin_fingerprint="${13}" ssl_fingerprint="${14}" tmp old
  tmp="$(mktemp)"
  if [ -s "$MANAGED_STATE" ]; then old="$(cat "$MANAGED_STATE")"; else old='{}'; fi
  jq --arg host "$host" --argjson port "$port" --arg zone_id "$zone_id" --arg zone_name "$zone_name" --arg dns_id "$dns_id" --argjson dns_owned "$dns_owned" --arg dns_fingerprint "$dns_fingerprint" --arg origin_ruleset_id "$origin_ruleset_id" --arg origin_rule_id "$origin_rule_id" --arg origin_fingerprint "$origin_fingerprint" --arg ssl_ruleset_id "$ssl_ruleset_id" --arg ssl_rule_id "$ssl_rule_id" --arg ssl_fingerprint "$ssl_fingerprint" --arg cert_id "$cert_id" \
    '.active_provider="cloudflare" | .hostname=$host | .port=$port | .cloudflare={zone_id:$zone_id,zone_name:$zone_name,dns_record_id:$dns_id,dns_record_owned:$dns_owned,dns_record_fingerprint:$dns_fingerprint,origin_ruleset_id:$origin_ruleset_id,origin_rule_id:$origin_rule_id,origin_rule_fingerprint:$origin_fingerprint,ssl_config_ruleset_id:$ssl_ruleset_id,ssl_config_rule_id:$ssl_rule_id,ssl_config_rule_fingerprint:$ssl_fingerprint,origin_certificate_id:$cert_id}' <<<"$old" > "$tmp"
  atomic_install_file "$tmp" "$MANAGED_STATE" root "$AGENT_USER" 0640 || { rm -f "$tmp"; return 1; }; rm -f "$tmp"
}

save_previous_cloudflare_state(){
  local host="$1" zone_id="$2" dns_id="$3" dns_owned="$4" origin_ruleset_id="$5" origin_rule_id="$6" ssl_ruleset_id="$7" ssl_rule_id="$8" cert_id="$9" dns_fingerprint="${10:-}" origin_fingerprint="${11:-}" ssl_fingerprint="${12:-}" tmp old
  [ -n "$zone_id" ] || return 0
  tmp="$(mktemp)"
  if [ -s "$MANAGED_STATE" ]; then old="$(cat "$MANAGED_STATE")"; else old='{}'; fi
  jq --arg host "$host" --arg zone_id "$zone_id" --arg dns_id "$dns_id" --argjson dns_owned "$dns_owned" --arg dns_fingerprint "$dns_fingerprint" --arg origin_ruleset_id "$origin_ruleset_id" --arg origin_rule_id "$origin_rule_id" --arg origin_fingerprint "$origin_fingerprint" --arg ssl_ruleset_id "$ssl_ruleset_id" --arg ssl_rule_id "$ssl_rule_id" --arg ssl_fingerprint "$ssl_fingerprint" --arg cert_id "$cert_id" \
    '.cloudflare_previous={hostname:$host,zone_id:$zone_id,dns_record_id:$dns_id,dns_record_owned:$dns_owned,dns_record_fingerprint:$dns_fingerprint,origin_ruleset_id:$origin_ruleset_id,origin_rule_id:$origin_rule_id,origin_rule_fingerprint:$origin_fingerprint,ssl_config_ruleset_id:$ssl_ruleset_id,ssl_config_rule_id:$ssl_rule_id,ssl_config_rule_fingerprint:$ssl_fingerprint,origin_certificate_id:$cert_id}' <<<"$old" > "$tmp"
  atomic_install_file "$tmp" "$MANAGED_STATE" root "$AGENT_USER" 0640 || { rm -f "$tmp"; return 1; }; rm -f "$tmp"
}

clear_previous_cloudflare_state(){
  local tmp old
  [ -s "$MANAGED_STATE" ] || return 0
  tmp="$(mktemp)"; old="$(cat "$MANAGED_STATE")"
  jq 'del(.cloudflare_previous)' <<<"$old" > "$tmp"
  atomic_install_file "$tmp" "$MANAGED_STATE" root "$AGENT_USER" 0640 || { rm -f "$tmp"; return 1; }; rm -f "$tmp"
}

save_previous_cloudflare_certificate(){
  local host="$1" cert_id="$2" tmp old
  [ -n "$cert_id" ] || return 0
  tmp="$(mktemp)"; if [ -s "$MANAGED_STATE" ]; then old="$(cat "$MANAGED_STATE")"; else old='{}'; fi
  jq --arg host "$host" --arg cert_id "$cert_id" '.cloudflare_previous_certificate={hostname:$host,origin_certificate_id:$cert_id}' <<<"$old" > "$tmp"
  atomic_install_file "$tmp" "$MANAGED_STATE" root "$AGENT_USER" 0640 || { rm -f "$tmp"; return 1; }; rm -f "$tmp"
}

clear_previous_cloudflare_certificate(){
  local tmp old
  [ -s "$MANAGED_STATE" ] || return 0
  tmp="$(mktemp)"; old="$(cat "$MANAGED_STATE")"
  jq 'del(.cloudflare_previous_certificate)' <<<"$old" > "$tmp"
  atomic_install_file "$tmp" "$MANAGED_STATE" root "$AGENT_USER" 0640 || { rm -f "$tmp"; return 1; }; rm -f "$tmp"
}

atomic_install_file(){
  local src="$1" dest="$2" owner="$3" group="$4" mode="$5" dir tmp
  dir="$(dirname "$dest")"
  tmp="$(mktemp "$dir/.ai-server-agent-atomic.XXXXXX")" || return 1
  install -o "$owner" -g "$group" -m "$mode" "$src" "$tmp" || { rm -f "$tmp"; return 1; }
  mv -f "$tmp" "$dest" || { rm -f "$tmp"; return 1; }
}

prepare_cloudflare_local_backup(){
  acquire_management_lock
  local tmp managed_existed=false key_existed=false csr_existed=false crt_existed=false f
  install -d -o root -g root -m 0700 "$CONTROL_DIR" || return 1
  [ ! -L "$CONFIG_FILE" ] && [ -f "$CONFIG_FILE" ] || return 1
  [ ! -L "$CF_TXN_BACKUP_DIR" ] || return 1
  rm -rf -- "$CF_TXN_BACKUP_DIR"
  tmp="$(mktemp -d "$CONTROL_DIR/.cloudflare-backup.XXXXXX")" || return 1
  chmod 0700 "$tmp" || { rm -rf "$tmp"; return 1; }
  cp -p -- "$CONFIG_FILE" "$tmp/config.before" || { rm -rf "$tmp"; return 1; }
  if [ -e "$MANAGED_STATE" ]; then
    [ ! -L "$MANAGED_STATE" ] && [ -f "$MANAGED_STATE" ] || { rm -rf "$tmp"; return 1; }
    cp -p -- "$MANAGED_STATE" "$tmp/managed.before" || { rm -rf "$tmp"; return 1; }
    managed_existed=true
  fi
  for f in origin.key origin.csr origin.crt; do
    if [ -e "$TLS_DIR/$f" ]; then
      [ ! -L "$TLS_DIR/$f" ] && [ -f "$TLS_DIR/$f" ] || { rm -rf "$tmp"; return 1; }
      cp -p -- "$TLS_DIR/$f" "$tmp/$f.before" || { rm -rf "$tmp"; return 1; }
      case "$f" in origin.key) key_existed=true ;; origin.csr) csr_existed=true ;; origin.crt) crt_existed=true ;; esac
    fi
  done
  jq -n --argjson managed "$managed_existed" --argjson key "$key_existed" --argjson csr "$csr_existed" --argjson crt "$crt_existed" \
    '{version:1,managed_existed:$managed,tls_key_existed:$key,tls_csr_existed:$csr,tls_crt_existed:$crt}' > "$tmp/manifest.json" || { rm -rf "$tmp"; return 1; }
  chown -R root:root "$tmp" || { rm -rf "$tmp"; return 1; }
  chmod 0700 "$tmp" || { rm -rf "$tmp"; return 1; }
  find "$tmp" -maxdepth 1 -type f -exec chmod 0600 {} + || { rm -rf "$tmp"; return 1; }
  find "$tmp" -maxdepth 1 -type f -exec sync -f {} \; || { rm -rf "$tmp"; return 1; }
  mv "$tmp" "$CF_TXN_BACKUP_DIR" || { rm -rf "$tmp"; return 1; }
  sync -f "$CONTROL_DIR" || return 1
  CF_TXN_BACKUP_READY=true
}

validate_cloudflare_local_backup(){
  local meta
  [ -d "$CF_TXN_BACKUP_DIR" ] && [ ! -L "$CF_TXN_BACKUP_DIR" ] || return 1
  [ "$(stat -c '%u:%g:%a' "$CF_TXN_BACKUP_DIR" 2>/dev/null)" = "0:0:700" ] || return 1
  meta="$CF_TXN_BACKUP_DIR/manifest.json"
  [ -f "$meta" ] && [ ! -L "$meta" ] || return 1
  jq -e 'type=="object" and .version==1 and (keys|sort)==(["managed_existed","tls_crt_existed","tls_csr_existed","tls_key_existed","version"]|sort) and (.managed_existed|type)=="boolean" and (.tls_key_existed|type)=="boolean" and (.tls_csr_existed|type)=="boolean" and (.tls_crt_existed|type)=="boolean"' "$meta" >/dev/null 2>&1 || return 1
  [ -f "$CF_TXN_BACKUP_DIR/config.before" ] && [ ! -L "$CF_TXN_BACKUP_DIR/config.before" ] || return 1
}

restore_cloudflare_local_backup(){
  local managed_existed key_existed csr_existed crt_existed
  validate_cloudflare_local_backup || return 1
  managed_existed="$(jq -r '.managed_existed' "$CF_TXN_BACKUP_DIR/manifest.json")"
  key_existed="$(jq -r '.tls_key_existed' "$CF_TXN_BACKUP_DIR/manifest.json")"
  csr_existed="$(jq -r '.tls_csr_existed' "$CF_TXN_BACKUP_DIR/manifest.json")"
  crt_existed="$(jq -r '.tls_crt_existed' "$CF_TXN_BACKUP_DIR/manifest.json")"
  atomic_install_file "$CF_TXN_BACKUP_DIR/config.before" "$CONFIG_FILE" root "$AGENT_USER" 0640 || return 1
  if [ "$managed_existed" = true ]; then
    [ -f "$CF_TXN_BACKUP_DIR/managed.before" ] && [ ! -L "$CF_TXN_BACKUP_DIR/managed.before" ] || return 1
    atomic_install_file "$CF_TXN_BACKUP_DIR/managed.before" "$MANAGED_STATE" root "$AGENT_USER" 0640 || return 1
  else
    rm -f -- "$MANAGED_STATE" || return 1
  fi
  install -d -o root -g "$AGENT_USER" -m 0750 "$TLS_DIR" || return 1
  if [ "$key_existed" = true ]; then atomic_install_file "$CF_TXN_BACKUP_DIR/origin.key.before" "$TLS_DIR/origin.key" root "$AGENT_USER" 0640 || return 1; else rm -f -- "$TLS_DIR/origin.key" || return 1; fi
  if [ "$csr_existed" = true ]; then atomic_install_file "$CF_TXN_BACKUP_DIR/origin.csr.before" "$TLS_DIR/origin.csr" root root 0644 || return 1; else rm -f -- "$TLS_DIR/origin.csr" || return 1; fi
  if [ "$crt_existed" = true ]; then atomic_install_file "$CF_TXN_BACKUP_DIR/origin.crt.before" "$TLS_DIR/origin.crt" root "$AGENT_USER" 0644 || return 1; else rm -f -- "$TLS_DIR/origin.crt" || return 1; fi
  systemctl restart ai-server-agent-executor.service ai-server-agent.service >/dev/null 2>&1 || return 1
}

save_cloudflare_transaction_state(){
  local host="$1" zone_id="$2" dns_id="$3" dns_action="$4" origin_ruleset="$5" origin_rule="$6" origin_action="$7" ssl_ruleset="$8" ssl_rule="$9" ssl_action="${10}" cert_id="${11}" dns_fingerprint="${12:-}" origin_fingerprint="${13:-}" ssl_fingerprint="${14:-}" tmp
  install -d -o root -g root -m 0700 "$CONTROL_DIR" || return 1
  tmp="$(mktemp "$CONTROL_DIR/.cloudflare-transaction.XXXXXX")" || return 1
  chmod 0600 "$tmp"
  jq -n \
    --arg phase "$CF_TXN_PHASE" --argjson backup_ready "$CF_TXN_BACKUP_READY" \
    --arg host "$host" --arg zone_id "$zone_id" --arg dns_id "$dns_id" --arg dns_action "$dns_action" --arg dns_fingerprint "$dns_fingerprint" \
    --arg origin_ruleset "$origin_ruleset" --arg origin_rule "$origin_rule" --arg origin_action "$origin_action" --arg origin_fingerprint "$origin_fingerprint" \
    --arg ssl_ruleset "$ssl_ruleset" --arg ssl_rule "$ssl_rule" --arg ssl_action "$ssl_action" --arg ssl_fingerprint "$ssl_fingerprint" --arg cert_id "$cert_id" \
    --arg pending_kind "$CF_PENDING_KIND" --arg pending_zone "$CF_PENDING_ZONE" --arg pending_host "$CF_PENDING_HOST" --arg pending_value "$CF_PENDING_VALUE" --arg pending_phase "$CF_PENDING_PHASE" --arg pending_marker "$CF_PENDING_MARKER" --arg pending_fingerprint "$CF_PENDING_FINGERPRINT" \
    --arg commit_host "$CF_COMMIT_HOST" --arg commit_port "$CF_COMMIT_PORT" --arg commit_zone_id "$CF_COMMIT_ZONE_ID" --arg commit_zone_name "$CF_COMMIT_ZONE_NAME" --arg commit_dns_id "$CF_COMMIT_DNS_ID" --argjson commit_dns_owned "$CF_COMMIT_DNS_OWNED" \
    --arg commit_origin_ruleset "$CF_COMMIT_ORIGIN_RULESET_ID" --arg commit_origin_rule "$CF_COMMIT_ORIGIN_RULE_ID" --arg commit_ssl_ruleset "$CF_COMMIT_SSL_RULESET_ID" --arg commit_ssl_rule "$CF_COMMIT_SSL_RULE_ID" --arg commit_cert "$CF_COMMIT_CERT_ID" \
    --arg commit_dns_fingerprint "$CF_COMMIT_DNS_FINGERPRINT" --arg commit_origin_fingerprint "$CF_COMMIT_ORIGIN_FINGERPRINT" --arg commit_ssl_fingerprint "$CF_COMMIT_SSL_FINGERPRINT" \
    '{version:3,phase:$phase,backup_ready:$backup_ready,hostname:$host,zone_id:$zone_id,dns:{id:$dns_id,action:$dns_action,fingerprint:$dns_fingerprint},origin:{ruleset_id:$origin_ruleset,rule_id:$origin_rule,action:$origin_action,fingerprint:$origin_fingerprint},ssl:{ruleset_id:$ssl_ruleset,rule_id:$ssl_rule,action:$ssl_action,fingerprint:$ssl_fingerprint},certificate_id:$cert_id,pending:{kind:$pending_kind,zone_id:$pending_zone,hostname:$pending_host,value:$pending_value,phase:$pending_phase,marker:$pending_marker,fingerprint:$pending_fingerprint},commit:{hostname:$commit_host,port:$commit_port,zone_id:$commit_zone_id,zone_name:$commit_zone_name,dns_id:$commit_dns_id,dns_owned:$commit_dns_owned,dns_fingerprint:$commit_dns_fingerprint,origin_ruleset_id:$commit_origin_ruleset,origin_rule_id:$commit_origin_rule,origin_rule_fingerprint:$commit_origin_fingerprint,ssl_ruleset_id:$commit_ssl_ruleset,ssl_rule_id:$commit_ssl_rule,ssl_rule_fingerprint:$commit_ssl_fingerprint,certificate_id:$commit_cert}}' > "$tmp" || { rm -f "$tmp"; return 1; }
  chown root:root "$tmp" || { rm -f "$tmp"; return 1; }
  chmod 0600 "$tmp" || { rm -f "$tmp"; return 1; }
  sync -f "$tmp" || { rm -f "$tmp"; return 1; }
  mv -f "$tmp" "$CF_TXN_STATE" || { rm -f "$tmp"; return 1; }
  sync -f "$CONTROL_DIR" || return 1
}

validate_cloudflare_transaction_state(){
  local f="${1:-$CF_TXN_STATE}" size
  [ -f "$f" ] && [ ! -L "$f" ] || return 1
  [ "$(stat -c '%u:%g:%a' "$f" 2>/dev/null)" = "0:0:600" ] || return 1
  size="$(stat -c '%s' "$f" 2>/dev/null || printf 999999)"; [ "$size" -gt 0 ] && [ "$size" -le 131072 ] || return 1
  jq -e '
    def hex64: type=="string" and test("^[0-9a-f]{64}$");
    def marker: type=="string" and test("^[0-9a-fA-F]{16,128}$");
    def empty_commit:
      .dns_owned==false and .hostname=="" and .port=="" and .zone_id=="" and .zone_name=="" and
      .dns_id=="" and .dns_fingerprint=="" and .origin_ruleset_id=="" and .origin_rule_id=="" and
      .origin_rule_fingerprint=="" and .ssl_ruleset_id=="" and .ssl_rule_id=="" and
      .ssl_rule_fingerprint=="" and .certificate_id=="";
    type=="object" and .version==3 and
    (keys|sort)==(["backup_ready","certificate_id","commit","dns","hostname","origin","pending","phase","ssl","version","zone_id"]|sort) and
    (.phase=="prepared" or .phase=="applying" or .phase=="committing" or .phase=="committed" or .phase=="rolling_back" or .phase=="rolled_back") and
    .backup_ready==true and (.hostname|type)=="string" and (.hostname|length)>0 and (.zone_id|type)=="string" and (.zone_id|length)>0 and (.certificate_id|type)=="string" and
    (.dns|type)=="object" and (.dns|keys|sort)==(["action","fingerprint","id"]|sort) and
    (.dns.id|type)=="string" and (.dns.action|type)=="string" and (.dns.fingerprint|type)=="string" and (.dns.action=="" or .dns.action=="created") and
    (if .dns.id=="" then .dns.fingerprint=="" else (.dns.fingerprint|hex64) end) and
    (if .dns.action=="created" then (.dns.id|length)>0 else true end) and
    (.origin|type)=="object" and (.origin|keys|sort)==(["action","fingerprint","rule_id","ruleset_id"]|sort) and
    (.origin.ruleset_id|type)=="string" and (.origin.rule_id|type)=="string" and (.origin.action|type)=="string" and (.origin.fingerprint|type)=="string" and (.origin.action=="" or .origin.action=="created") and
    (if .origin.rule_id=="" then .origin.fingerprint=="" else ((.origin.ruleset_id|length)>0 and (.origin.fingerprint|hex64)) end) and
    (if .origin.action=="created" then ((.origin.ruleset_id|length)>0 and (.origin.rule_id|length)>0) else true end) and
    (.ssl|type)=="object" and (.ssl|keys|sort)==(["action","fingerprint","rule_id","ruleset_id"]|sort) and
    (.ssl.ruleset_id|type)=="string" and (.ssl.rule_id|type)=="string" and (.ssl.action|type)=="string" and (.ssl.fingerprint|type)=="string" and (.ssl.action=="" or .ssl.action=="created") and
    (if .ssl.rule_id=="" then .ssl.fingerprint=="" else ((.ssl.ruleset_id|length)>0 and (.ssl.fingerprint|hex64)) end) and
    (if .ssl.action=="created" then ((.ssl.ruleset_id|length)>0 and (.ssl.rule_id|length)>0) else true end) and
    (.pending|type)=="object" and (.pending|keys|sort)==(["fingerprint","hostname","kind","marker","phase","value","zone_id"]|sort) and
    (.pending.kind|type)=="string" and (.pending.zone_id|type)=="string" and (.pending.hostname|type)=="string" and (.pending.value|type)=="string" and (.pending.phase|type)=="string" and (.pending.marker|type)=="string" and (.pending.fingerprint|type)=="string" and
    (.pending.kind=="" or .pending.kind=="origin-cert-create" or .pending.kind=="dns-create" or .pending.kind=="origin-rule-create" or .pending.kind=="ssl-rule-create") and
    (if .pending.kind=="" then
       (.pending.zone_id=="" and .pending.hostname=="" and .pending.value=="" and .pending.phase=="" and .pending.marker=="" and .pending.fingerprint=="")
     else
       ((.phase=="prepared" or .phase=="rolling_back") and .pending.zone_id==.zone_id and .pending.hostname==.hostname and (.pending.value|length)>0 and
        (if .pending.kind=="origin-cert-create" then
           (.pending.phase=="" and .pending.marker=="" and (.pending.fingerprint|hex64))
         elif .pending.kind=="dns-create" then
           (.pending.phase=="" and (.pending.marker|marker) and (.pending.fingerprint|hex64))
         elif .pending.kind=="origin-rule-create" then
           (.pending.phase=="http_request_origin" and (.pending.marker|marker) and (.pending.fingerprint|hex64))
         else
           (.pending.phase=="http_config_settings" and (.pending.marker|marker) and (.pending.fingerprint|hex64))
         end))
     end) and
    (.commit|type)=="object" and (.commit|keys|sort)==(["certificate_id","dns_fingerprint","dns_id","dns_owned","hostname","origin_rule_fingerprint","origin_rule_id","origin_ruleset_id","port","ssl_rule_fingerprint","ssl_rule_id","ssl_ruleset_id","zone_id","zone_name"]|sort) and
    (.commit.hostname|type)=="string" and (.commit.port|type)=="string" and (.commit.zone_id|type)=="string" and (.commit.zone_name|type)=="string" and (.commit.dns_id|type)=="string" and (.commit.dns_owned|type)=="boolean" and (.commit.dns_fingerprint|type)=="string" and (.commit.origin_ruleset_id|type)=="string" and (.commit.origin_rule_id|type)=="string" and (.commit.origin_rule_fingerprint|type)=="string" and (.commit.ssl_ruleset_id|type)=="string" and (.commit.ssl_rule_id|type)=="string" and (.commit.ssl_rule_fingerprint|type)=="string" and (.commit.certificate_id|type)=="string" and
    (if (.phase=="committing" or .phase=="committed") then
       (.pending.kind=="" and .commit.hostname==.hostname and .commit.zone_id==.zone_id and (.commit.port|test("^[0-9]+$")) and (.commit.zone_name|length)>0 and
        .commit.dns_id==.dns.id and .commit.dns_fingerprint==.dns.fingerprint and (.commit.dns_fingerprint|hex64) and
        .commit.origin_ruleset_id==.origin.ruleset_id and .commit.origin_rule_id==.origin.rule_id and .commit.origin_rule_fingerprint==.origin.fingerprint and (.commit.origin_rule_fingerprint|hex64) and
        .commit.ssl_ruleset_id==.ssl.ruleset_id and .commit.ssl_rule_id==.ssl.rule_id and .commit.ssl_rule_fingerprint==.ssl.fingerprint and (.commit.ssl_rule_fingerprint|hex64) and
        .commit.certificate_id==.certificate_id and (.commit.certificate_id|length)>0)
     else
       (.commit|empty_commit)
     end) and
    (if .phase=="applying" then .pending.kind=="" else true end) and
    (if .phase=="rolled_back" then
       (.pending.kind=="" and .dns.id=="" and .dns.action=="" and .dns.fingerprint=="" and
        .origin.ruleset_id=="" and .origin.rule_id=="" and .origin.action=="" and .origin.fingerprint=="" and
        .ssl.ruleset_id=="" and .ssl.rule_id=="" and .ssl.action=="" and .ssl.fingerprint=="" and .certificate_id=="")
     else true end)
  ' "$f" >/dev/null 2>&1
}

load_cloudflare_transaction_globals(){
  CF_TXN_PHASE="$(jq -r '.phase' "$CF_TXN_STATE")"; CF_TXN_BACKUP_READY="$(jq -r '.backup_ready' "$CF_TXN_STATE")"
  CF_PENDING_KIND="$(jq -r '.pending.kind' "$CF_TXN_STATE")"; CF_PENDING_ZONE="$(jq -r '.pending.zone_id' "$CF_TXN_STATE")"; CF_PENDING_HOST="$(jq -r '.pending.hostname' "$CF_TXN_STATE")"; CF_PENDING_VALUE="$(jq -r '.pending.value' "$CF_TXN_STATE")"; CF_PENDING_PHASE="$(jq -r '.pending.phase' "$CF_TXN_STATE")"; CF_PENDING_MARKER="$(jq -r '.pending.marker' "$CF_TXN_STATE")"; CF_PENDING_FINGERPRINT="$(jq -r '.pending.fingerprint' "$CF_TXN_STATE")"
  CF_COMMIT_HOST="$(jq -r '.commit.hostname' "$CF_TXN_STATE")"; CF_COMMIT_PORT="$(jq -r '.commit.port' "$CF_TXN_STATE")"; CF_COMMIT_ZONE_ID="$(jq -r '.commit.zone_id' "$CF_TXN_STATE")"; CF_COMMIT_ZONE_NAME="$(jq -r '.commit.zone_name' "$CF_TXN_STATE")"; CF_COMMIT_DNS_ID="$(jq -r '.commit.dns_id' "$CF_TXN_STATE")"; CF_COMMIT_DNS_OWNED="$(jq -r '.commit.dns_owned' "$CF_TXN_STATE")"
  CF_COMMIT_ORIGIN_RULESET_ID="$(jq -r '.commit.origin_ruleset_id' "$CF_TXN_STATE")"; CF_COMMIT_ORIGIN_RULE_ID="$(jq -r '.commit.origin_rule_id' "$CF_TXN_STATE")"; CF_COMMIT_SSL_RULESET_ID="$(jq -r '.commit.ssl_ruleset_id' "$CF_TXN_STATE")"; CF_COMMIT_SSL_RULE_ID="$(jq -r '.commit.ssl_rule_id' "$CF_TXN_STATE")"; CF_COMMIT_CERT_ID="$(jq -r '.commit.certificate_id' "$CF_TXN_STATE")"
  CF_COMMIT_DNS_FINGERPRINT="$(jq -r '.commit.dns_fingerprint' "$CF_TXN_STATE")"; CF_COMMIT_ORIGIN_FINGERPRINT="$(jq -r '.commit.origin_rule_fingerprint' "$CF_TXN_STATE")"; CF_COMMIT_SSL_FINGERPRINT="$(jq -r '.commit.ssl_rule_fingerprint' "$CF_TXN_STATE")"
}

managed_state_matches_transaction_commit(){
  local expected_gid size
  [ -f "$MANAGED_STATE" ] && [ ! -L "$MANAGED_STATE" ] || return 1
  expected_gid="$(id -g "$AGENT_USER" 2>/dev/null)" || return 1
  [ "$(stat -c '%u:%g:%a' "$MANAGED_STATE" 2>/dev/null)" = "0:${expected_gid}:640" ] || return 1
  size="$(stat -c '%s' "$MANAGED_STATE" 2>/dev/null || printf 999999)"; [ "$size" -gt 0 ] && [ "$size" -le 131072 ] || return 1
  jq -e --arg host "$CF_COMMIT_HOST" --argjson port "$CF_COMMIT_PORT" --arg zone_id "$CF_COMMIT_ZONE_ID" --arg zone_name "$CF_COMMIT_ZONE_NAME" --arg dns_id "$CF_COMMIT_DNS_ID" --argjson dns_owned "$CF_COMMIT_DNS_OWNED" --arg dns_fingerprint "$CF_COMMIT_DNS_FINGERPRINT" --arg origin_ruleset "$CF_COMMIT_ORIGIN_RULESET_ID" --arg origin_rule "$CF_COMMIT_ORIGIN_RULE_ID" --arg origin_fingerprint "$CF_COMMIT_ORIGIN_FINGERPRINT" --arg ssl_ruleset "$CF_COMMIT_SSL_RULESET_ID" --arg ssl_rule "$CF_COMMIT_SSL_RULE_ID" --arg ssl_fingerprint "$CF_COMMIT_SSL_FINGERPRINT" --arg cert "$CF_COMMIT_CERT_ID" '
    .active_provider=="cloudflare" and .hostname==$host and .port==$port and .cloudflare.zone_id==$zone_id and .cloudflare.zone_name==$zone_name and .cloudflare.dns_record_id==$dns_id and .cloudflare.dns_record_owned==$dns_owned and .cloudflare.dns_record_fingerprint==$dns_fingerprint and .cloudflare.origin_ruleset_id==$origin_ruleset and .cloudflare.origin_rule_id==$origin_rule and .cloudflare.origin_rule_fingerprint==$origin_fingerprint and .cloudflare.ssl_config_ruleset_id==$ssl_ruleset and .cloudflare.ssl_config_rule_id==$ssl_rule and .cloudflare.ssl_config_rule_fingerprint==$ssl_fingerprint and .cloudflare.origin_certificate_id==$cert
  ' "$MANAGED_STATE" >/dev/null 2>&1
}

cf_reset_transaction_globals(){
  CF_TXN_PHASE=prepared
  CF_TXN_BACKUP_READY=false
  cf_clear_pending_write
  cf_clear_commit_intent
}

finalize_cloudflare_transaction_state(){
  [ ! -L "$CF_TXN_BACKUP_DIR" ] || return 1
  rm -rf -- "$CF_TXN_BACKUP_DIR" || return 1
  rm -f -- "$CF_TXN_STATE" || return 1
  sync -f "$CONTROL_DIR" || return 1
  cf_reset_transaction_globals
}

clear_cloudflare_transaction_state(){ finalize_cloudflare_transaction_state; }

save_local_state(){
  local port="$1" tmp old
  tmp="$(mktemp)"; if [ -s "$MANAGED_STATE" ]; then old="$(cat "$MANAGED_STATE")"; else old='{}'; fi
  jq --argjson port "$port" '.active_provider="local" | .port=$port' <<<"$old" > "$tmp"
  atomic_install_file "$tmp" "$MANAGED_STATE" root "$AGENT_USER" 0640 || { rm -f "$tmp"; return 1; }; rm -f "$tmp"
}

save_manual_state(){
  local host="$1" port="$2" tmp old
  tmp="$(mktemp)"; if [ -s "$MANAGED_STATE" ]; then old="$(cat "$MANAGED_STATE")"; else old='{}'; fi
  jq --arg host "$host" --argjson port "$port" '.active_provider="manual" | .hostname=$host | .port=$port' <<<"$old" > "$tmp"
  atomic_install_file "$tmp" "$MANAGED_STATE" root "$AGENT_USER" 0640 || { rm -f "$tmp"; return 1; }; rm -f "$tmp"
}

acquire_cloudflare_mcp_bearer(){
  local supplied="" token="" fd="${AI_SERVER_AGENT_MCP_AUTH_FD:-}"
  if [ -n "$fd" ]; then
    [ "$fd" = 3 ] || die "Invalid MCP bearer handoff descriptor; only descriptor 3 is supported."
    # Bash read returns nonzero at EOF even when it received a valid final
    # token without a newline. Validate those bytes normally; reject empty FD.
    if ! IFS= read -r -u 3 supplied && [ -z "$supplied" ]; then
      exec 3<&-
      die "Could not read the one-use MCP bearer from the installer handoff descriptor."
    fi
    exec 3<&-
  else
    ui_has_interactive_tty || die "Cloudflare setup requires the current MCP bearer. Run the manager in an interactive terminal or pass the one-use descriptor 3; no bearer plaintext is stored on disk."
    printf 'Current MCP bearer (input hidden; b=cancel): ' >/dev/tty
    IFS= read -r -s supplied </dev/tty || return 20
    printf '\n' >/dev/tty
    if ui_cancel_requested "$supplied"; then
      supplied=""
      ui_notice info 'MCP bearer input cancelled before Cloudflare changes.'
      return 20
    fi
  fi
  token="${supplied#Authorization: }"
  token="${token#Bearer }"
  supplied=""
  [[ "$token" =~ ^[0-9a-f]{64}$ ]] || die "Invalid MCP bearer format. Use the active 64-character hexadecimal token, without putting it into shell history."
  verify_mcp_token_local "$token" || die "MCP bearer verification failed against the local Agent. No Cloudflare resources have been changed. Use credential-rotate direct-default if the original token is unavailable."
  log "Named MCP bearer verified against the local Agent; Cloudflare resources not yet modified."
  CF_MCP_AUTH_TOKEN="$token"
  token=""
}

verify_public(){
  local host="$1" bearer="${2:-}" payload unauth_code auth_code out i ok=1
  [[ "$bearer" =~ ^[0-9a-f]{64}$ ]] || return 1
  payload='{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"ai-server-agent-manager","version":"1"}}}'
  for i in $(seq 1 20); do
    if curl -fsS --connect-timeout 5 "https://$host/healthz" >/dev/null 2>&1; then ok=0; break; fi
    sleep 3
  done
  [ "$ok" -eq 0 ] || return 1
  unauth_code="$(curl -sS -o /dev/null -w '%{http_code}' -X POST -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' --data "$payload" "https://$host/mcp" || true)"
  [ "$unauth_code" = "401" ] || return 1
  out="$(mktemp)"
  auth_code="$(printf 'header = "Authorization: Bearer %s"\n' "$bearer" | curl --config - -sS -o "$out" -w '%{http_code}' -X POST -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' --data "$payload" "https://$host/mcp" || true)"
  if [ "$auth_code" = "200" ] && grep -q '"name":"ai-server-agent"' "$out"; then ok=0; else ok=1; fi
  rm -f "$out"
  return "$ok"
}

restore_tls_backup(){
  local backup="$1"
  [ -e "$backup/origin.key" ] && install -o root -g "$AGENT_USER" -m 0640 "$backup/origin.key" "$TLS_DIR/origin.key" || rm -f "$TLS_DIR/origin.key"
  [ -e "$backup/origin.csr" ] && install -o root -g root -m 0644 "$backup/origin.csr" "$TLS_DIR/origin.csr" || rm -f "$TLS_DIR/origin.csr"
  [ -e "$backup/origin.crt" ] && install -o root -g "$AGENT_USER" -m 0644 "$backup/origin.crt" "$TLS_DIR/origin.crt" || rm -f "$TLS_DIR/origin.crt"
}

rollback_new_cf_resources(){
  local host="$1" zone_id="$2" dns_id="$3" dns_action="$4" origin_ruleset="$5" origin_rule="$6" origin_action="$7" ssl_ruleset="$8" ssl_rule="$9" ssl_action="${10}" cert_id="${11}" dns_fingerprint="${12:-}" origin_fingerprint="${13:-}" ssl_fingerprint="${14:-}"
  local keep_dns_id="" keep_dns_action="" keep_dns_fingerprint="" keep_origin_ruleset="" keep_origin_rule="" keep_origin_action="" keep_origin_fingerprint="" keep_ssl_ruleset="" keep_ssl_rule="" keep_ssl_action="" keep_ssl_fingerprint="" keep_cert_id="" failed=0
  if ! cf_recover_pending_write; then failed=1; fi
  case "$dns_action" in
    created) if [ -n "$dns_id" ] && ! cf_delete_dns_if_expected "$zone_id" "$dns_id" "$dns_fingerprint"; then keep_dns_id="$dns_id"; keep_dns_action=created; keep_dns_fingerprint="$dns_fingerprint"; failed=1; fi ;;
  esac
  case "$origin_action" in
    created) if [ -n "$origin_rule" ] && [ -n "$origin_ruleset" ] && ! cf_delete_rule_if_expected "$zone_id" "$origin_ruleset" "$origin_rule" "$origin_fingerprint" http_request_origin; then keep_origin_ruleset="$origin_ruleset"; keep_origin_rule="$origin_rule"; keep_origin_action=created; keep_origin_fingerprint="$origin_fingerprint"; failed=1; fi ;;
  esac
  case "$ssl_action" in
    created) if [ -n "$ssl_rule" ] && [ -n "$ssl_ruleset" ] && ! cf_delete_rule_if_expected "$zone_id" "$ssl_ruleset" "$ssl_rule" "$ssl_fingerprint" http_config_settings; then keep_ssl_ruleset="$ssl_ruleset"; keep_ssl_rule="$ssl_rule"; keep_ssl_action=created; keep_ssl_fingerprint="$ssl_fingerprint"; failed=1; fi ;;
  esac
  if [ -n "$cert_id" ] && ! cf_delete_owned "/certificates/$cert_id"; then keep_cert_id="$cert_id"; failed=1; fi
  if [ "$failed" -eq 0 ]; then return 0; fi
  if save_cloudflare_transaction_state "$host" "$zone_id" "$keep_dns_id" "$keep_dns_action" "$keep_origin_ruleset" "$keep_origin_rule" "$keep_origin_action" "$keep_ssl_ruleset" "$keep_ssl_rule" "$keep_ssl_action" "$keep_cert_id" "$keep_dns_fingerprint" "$keep_origin_fingerprint" "$keep_ssl_fingerprint"; then
    warn "Cloudflare rollback was incomplete. Exact remaining ownership/recovery state was preserved in $CF_TXN_STATE."
  else
    warn "CRITICAL: Cloudflare rollback was incomplete and the recovery journal could not be written to $CF_TXN_STATE. Do not continue Cloudflare setup until the host filesystem issue is repaired."
  fi
  return 1
}

recover_cloudflare_transaction(){
  acquire_management_lock
  { [ -e "$CF_TXN_STATE" ] || [ -L "$CF_TXN_STATE" ]; } || return 0
  validate_cloudflare_transaction_state "$CF_TXN_STATE" || { warn "Cloudflare recovery journal is malformed or has unsafe ownership/mode. It was left untouched."; return 1; }
  local host zone_id dns_id dns_action dns_fingerprint origin_ruleset origin_rule origin_action origin_fingerprint ssl_ruleset ssl_rule ssl_action ssl_fingerprint cert_id
  load_cloudflare_transaction_globals
  host="$(jq -r '.hostname' "$CF_TXN_STATE")"; zone_id="$(jq -r '.zone_id' "$CF_TXN_STATE")"
  dns_id="$(jq -r '.dns.id' "$CF_TXN_STATE")"; dns_action="$(jq -r '.dns.action' "$CF_TXN_STATE")"; dns_fingerprint="$(jq -r '.dns.fingerprint' "$CF_TXN_STATE")"
  origin_ruleset="$(jq -r '.origin.ruleset_id' "$CF_TXN_STATE")"; origin_rule="$(jq -r '.origin.rule_id' "$CF_TXN_STATE")"; origin_action="$(jq -r '.origin.action' "$CF_TXN_STATE")"; origin_fingerprint="$(jq -r '.origin.fingerprint' "$CF_TXN_STATE")"
  ssl_ruleset="$(jq -r '.ssl.ruleset_id' "$CF_TXN_STATE")"; ssl_rule="$(jq -r '.ssl.rule_id' "$CF_TXN_STATE")"; ssl_action="$(jq -r '.ssl.action' "$CF_TXN_STATE")"; ssl_fingerprint="$(jq -r '.ssl.fingerprint' "$CF_TXN_STATE")"; cert_id="$(jq -r '.certificate_id' "$CF_TXN_STATE")"

  case "$CF_TXN_PHASE" in
    committed)
      managed_state_matches_transaction_commit || { warn "Committed Cloudflare journal does not match the current trusted managed state. Journal and backup were left untouched."; return 1; }
      finalize_cloudflare_transaction_state
      return
      ;;
    rolled_back)
      finalize_cloudflare_transaction_state
      return
      ;;
    committing)
      if managed_state_matches_transaction_commit; then
        CF_TXN_PHASE=committed
        save_cloudflare_transaction_state "$host" "$zone_id" "$dns_id" "$dns_action" "$origin_ruleset" "$origin_rule" "$origin_action" "$ssl_ruleset" "$ssl_rule" "$ssl_action" "$cert_id" "$dns_fingerprint" "$origin_fingerprint" "$ssl_fingerprint" || return 1
        finalize_cloudflare_transaction_state
        return
      fi
      restore_cloudflare_local_backup || { warn "Could not restore the durable pre-transaction local state. Cloudflare resources were not mutated."; return 1; }
      ;;
    applying)
      restore_cloudflare_local_backup || { warn "Could not restore the durable pre-transaction local state. Cloudflare resources were not mutated."; return 1; }
      ;;
    prepared|rolling_back) ;;
    *) return 1 ;;
  esac

  if [ "$CF_TXN_PHASE" != "rolling_back" ]; then
    cf_clear_commit_intent
    CF_TXN_PHASE=rolling_back
    save_cloudflare_transaction_state "$host" "$zone_id" "$dns_id" "$dns_action" "$origin_ruleset" "$origin_rule" "$origin_action" "$ssl_ruleset" "$ssl_rule" "$ssl_action" "$cert_id" "$dns_fingerprint" "$origin_fingerprint" "$ssl_fingerprint" || return 1
  fi

  rollback_new_cf_resources "$host" "$zone_id" "$dns_id" "$dns_action" "$origin_ruleset" "$origin_rule" "$origin_action" "$ssl_ruleset" "$ssl_rule" "$ssl_action" "$cert_id" "$dns_fingerprint" "$origin_fingerprint" "$ssl_fingerprint" || return 1
  cf_clear_pending_write
  cf_clear_commit_intent
  CF_TXN_PHASE=rolled_back
  save_cloudflare_transaction_state "$host" "$zone_id" "" "" "" "" "" "" "" "" "" "" "" "" || return 1
  finalize_cloudflare_transaction_state
}

cleanup_old_cloudflare(){
  local old_host="$1" old_zone="$2" old_dns="$3" old_dns_owned="$4" old_origin_ruleset="$5" old_origin_rule="$6" old_ssl_ruleset="$7" old_ssl_rule="$8" old_cert="$9" new_host="${10}" new_cert="${11}" new_zone="${12}" old_dns_fingerprint="${13:-}" old_origin_fingerprint="${14:-}" old_ssl_fingerprint="${15:-}"
  [ -n "$old_host" ] || return 0
  if [ "$old_host" = "$new_host" ]; then
    if [ -n "$old_cert" ] && [ "$old_cert" != "$new_cert" ]; then
      if confirm "Revoke the previous Cloudflare Origin CA certificate now that the new certificate is verified?" yes; then
        if cf_delete_owned "/certificates/$old_cert"; then clear_previous_cloudflare_certificate; else warn "Previous Origin CA certificate could not be revoked; its ID remains recorded for later cleanup."; fi
      else
        warn "Previous Origin CA certificate was preserved and remains recorded for later cleanup."
      fi
    fi
    return 0
  fi
  printf '\nOld managed hostname: %s\n' "$old_host"
  if [ "$old_zone" != "$new_zone" ]; then
    warn "The old hostname belongs to a different Cloudflare zone. Its Agent-owned resources remain recorded for later cleanup with a token scoped to that old zone."
    return 0
  fi
  if ! confirm "Remove the old Agent-managed DNS, Origin Rule, strict SSL Configuration Rule, and certificate now?" yes; then
    warn "Old Agent-managed Cloudflare resources were preserved and remain recorded for later cleanup."
    return 0
  fi
  if delete_recorded_cloudflare_resources "$old_zone" "$old_dns" "$old_dns_owned" "$old_origin_ruleset" "$old_origin_rule" "$old_ssl_ruleset" "$old_ssl_rule" "$old_cert" "$old_dns_fingerprint" "$old_origin_fingerprint" "$old_ssl_fingerprint"; then
    clear_previous_cloudflare_state
    log "Old Agent-managed Cloudflare resources were removed or already absent."
  else
    warn "Old Cloudflare cleanup was incomplete. Recorded ownership state was preserved for a safe retry."
  fi
}

configure_cloudflare(){ (
  set -Eeuo pipefail
  acquire_management_lock
  tunnel_pending && die "Reconcile the unfinished Tunnel transaction with Repair before changing connections."
  need_cmd jq; need_cmd openssl; need_cmd curl; need_cmd sha256sum
  CF_MCP_AUTH_TOKEN=""
  old_host=""; old_zone=""; old_dns=""; old_dns_owned=""; old_dns_fingerprint=""; old_origin_ruleset=""; old_origin_rule=""; old_origin_fingerprint=""; old_ssl_ruleset=""; old_ssl_rule=""; old_ssl_fingerprint=""; old_cert=""; old_port=""; previous_zone=""; previous_cert=""
  host=""; port=""; zone_pair=""; zone_id=""; zone_name=""; ip=""; stage=""; cert_id=""; dns_id=""; dns_owned=false; dns_action=""; dns_fingerprint=""
  origin_ruleset_id=""; origin_rule_id=""; origin_action=""; origin_fingerprint=""; ssl_ruleset_id=""; ssl_rule_id=""; ssl_action=""; ssl_fingerprint=""
  owned_dns_id=""; owned_origin_ruleset=""; owned_origin_rule=""; owned_ssl_ruleset=""; owned_ssl_rule=""
  old_host="$(managed_get '.hostname')"; old_zone="$(managed_get '.cloudflare.zone_id')"; old_dns="$(managed_get '.cloudflare.dns_record_id')"; old_dns_owned="$(managed_get '.cloudflare.dns_record_owned')"; old_dns_owned="${old_dns_owned:-false}"; old_dns_fingerprint="$(managed_get '.cloudflare.dns_record_fingerprint')"
  old_origin_ruleset="$(managed_get '.cloudflare.origin_ruleset_id')"; old_origin_rule="$(managed_get '.cloudflare.origin_rule_id')"; old_origin_fingerprint="$(managed_get '.cloudflare.origin_rule_fingerprint')"
  old_ssl_ruleset="$(managed_get '.cloudflare.ssl_config_ruleset_id')"; old_ssl_rule="$(managed_get '.cloudflare.ssl_config_rule_id')"; old_ssl_fingerprint="$(managed_get '.cloudflare.ssl_config_rule_fingerprint')"; old_cert="$(managed_get '.cloudflare.origin_certificate_id')"
  old_port="$(current_port)"; previous_zone="$(managed_get '.cloudflare_previous.zone_id')"; previous_cert="$(managed_get '.cloudflare_previous_certificate.origin_certificate_id')"
  [ ! -e "$CF_TXN_STATE" ] && [ ! -L "$CF_TXN_STATE" ] || die "A Cloudflare transaction/recovery journal exists. Run 'sudo ai-server-agent-manage cloudflare-cleanup' before configuring Cloudflare again."
  [ -z "$previous_zone" ] || die "A previous Cloudflare hostname still has recorded Agent-managed resources. Run 'sudo ai-server-agent-manage cloudflare-cleanup' first."
  [ -z "$previous_cert" ] || die "A previous Cloudflare Origin CA certificate still needs cleanup. Run 'sudo ai-server-agent-manage cloudflare-cleanup' first."
  host="${AI_SERVER_AGENT_HOSTNAME:-}"; [ -n "$host" ] || host="$(prompt_value 'Public MCP hostname' "${old_host:-mcp.example.com}")"; host="${host,,}"; validate_hostname "$host"
  port="${AI_SERVER_AGENT_PORT:-$(current_port)}"; [[ "$port" =~ ^[0-9]+$ ]] && [ "$port" -ge 1024 ] && [ "$port" -le 65535 ] || die "Port must be between 1024 and 65535."
  printf '\n'
  ui_wrap '' 'Cloudflare will manage only this MCP hostname: proxied DNS, an origin-port rule, a hostname-scoped strict SSL Configuration Rule, and an Origin CA certificate.'
  ui_wrap '' 'The whole-zone SSL mode will not be changed.'
  # Validate the active credential before any remote Cloudflare mutation.
  # Fresh installs hand it over via a one-use inherited fd, never a legacy file.
  acquire_cloudflare_mcp_bearer
  print_cf_token_guidance "$host"
  load_cf_token
  zone_pair="$(cf_find_zone "$host")"; IFS='|' read -r zone_id zone_name <<<"$zone_pair"; log "Cloudflare zone: $zone_name"
  if [ "$old_host" = "$host" ] && [ "$old_zone" = "$zone_id" ]; then
    [ "$old_dns_owned" = "true" ] && owned_dns_id="$old_dns" || true
    owned_origin_ruleset="$old_origin_ruleset"; owned_origin_rule="$old_origin_rule"; owned_ssl_ruleset="$old_ssl_ruleset"; owned_ssl_rule="$old_ssl_rule"
  fi
  ip="$(cf_public_ipv4)"; log "Origin IPv4: $ip"
  if ui_has_interactive_tty && ! confirm "Apply Cloudflare HTTPS settings for $host? This will create/modify scoped DNS, rules and certificate, then restart and verify services." no; then
    CF_TOKEN=""; CF_MCP_AUTH_TOKEN=""
    ui_notice info 'Cancelled before Cloudflare changes. No remote write or local TLS/config commit was started.'
    return 20
  fi
  stage="$(mktemp -d)"; chmod 0700 "$stage"

  cloudflare_transaction_exit(){
    local rc=$?
    trap - EXIT
    set +e
    if [ "$rc" -ne 0 ] && { [ -e "$CF_TXN_STATE" ] || [ -L "$CF_TXN_STATE" ]; }; then
      recover_cloudflare_transaction || warn "Cloudflare recovery remains incomplete; the durable journal was preserved."
    fi
    if ! tunnel_switch_recover; then warn "Tunnel switch recovery is unverified."; rc=1; fi
    rm -rf "$stage"
    CF_TOKEN=""
    CF_MCP_AUTH_TOKEN=""
    return "$rc"
  }
  trap cloudflare_transaction_exit EXIT
  tunnel_switch_begin

  cert_id=""; dns_id=""; dns_owned=false; dns_action=""; dns_fingerprint=""; origin_ruleset_id=""; origin_rule_id=""; origin_action=""; origin_fingerprint=""; ssl_ruleset_id=""; ssl_rule_id=""; ssl_action=""; ssl_fingerprint=""
  CF_TXN_PHASE=prepared
  prepare_cloudflare_local_backup || die "Could not create the durable root-only local rollback snapshot. No Cloudflare mutation was started."
  cf_checkpoint_transaction
  cf_issue_origin_cert "$zone_id" "$host" "$stage"; cert_id="$CF_RESULT_CERT_ID"; cf_finish_transaction_step; log "Fresh Origin CA certificate issued and verified."
  cf_reconcile_dns "$zone_id" "$host" "$ip" "$owned_dns_id" "$old_dns_fingerprint"; dns_id="$CF_RESULT_DNS_ID"; dns_owned="$CF_RESULT_DNS_OWNED"; dns_action="$CF_RESULT_DNS_ACTION"; dns_fingerprint="$CF_RESULT_DNS_FINGERPRINT"; cf_finish_transaction_step
  if [ "$dns_owned" = "true" ]; then [ -n "$dns_action" ] && log "Cloudflare proxied DNS reconciled ($dns_action, Agent-owned)." || log "Cloudflare proxied DNS already matches the recorded Agent-owned state."; else log "Existing matching proxied DNS reused without taking ownership."; fi
  cf_reconcile_origin_rule "$zone_id" "$host" "$port" "$owned_origin_ruleset" "$owned_origin_rule" "$old_origin_fingerprint"; origin_ruleset_id="$CF_RESULT_ORIGIN_RULESET_ID"; origin_rule_id="$CF_RESULT_ORIGIN_RULE_ID"; origin_action="$CF_RESULT_ORIGIN_ACTION"; origin_fingerprint="$CF_RESULT_ORIGIN_FINGERPRINT"; cf_finish_transaction_step; log "Cloudflare origin port rule reconciled for port $port."
  cf_reconcile_ssl_config_rule "$zone_id" "$host" "$owned_ssl_ruleset" "$owned_ssl_rule" "$old_ssl_fingerprint"; ssl_ruleset_id="$CF_RESULT_SSL_RULESET_ID"; ssl_rule_id="$CF_RESULT_SSL_RULE_ID"; ssl_action="$CF_RESULT_SSL_ACTION"; ssl_fingerprint="$CF_RESULT_SSL_FINGERPRINT"; cf_finish_transaction_step; log "Cloudflare strict SSL Configuration Rule reconciled for $host only."

  CF_TXN_PHASE=applying
  cf_checkpoint_transaction
  install -d -o root -g "$AGENT_USER" -m 0750 "$TLS_DIR"
  install -o root -g "$AGENT_USER" -m 0640 "$stage/new.key" "$TLS_DIR/origin.key"
  install -o root -g root -m 0644 "$stage/new.csr" "$TLS_DIR/origin.csr"
  install -o root -g "$AGENT_USER" -m 0644 "$stage/new.crt" "$TLS_DIR/origin.crt"
  write_config public "$port" "$TLS_DIR/origin.crt" "$TLS_DIR/origin.key"
  restart_and_verify_local || die "Agent failed after TLS/public reconfiguration; transaction rollback started."
  verify_public "$host" "$CF_MCP_AUTH_TOKEN" || die "Public Cloudflare verification failed; transaction rollback started."
  CF_MCP_AUTH_TOKEN=""

  cf_set_commit_intent "$host" "$port" "$zone_id" "$zone_name" "$dns_id" "$dns_owned" "$origin_ruleset_id" "$origin_rule_id" "$ssl_ruleset_id" "$ssl_rule_id" "$cert_id" "$dns_fingerprint" "$origin_fingerprint" "$ssl_fingerprint"
  if [ -n "$old_host" ] && [ "$old_host" != "$host" ]; then
    save_previous_cloudflare_state "$old_host" "$old_zone" "$old_dns" "$old_dns_owned" "$old_origin_ruleset" "$old_origin_rule" "$old_ssl_ruleset" "$old_ssl_rule" "$old_cert" "$old_dns_fingerprint" "$old_origin_fingerprint" "$old_ssl_fingerprint"
  elif [ "$old_host" = "$host" ] && [ -n "$old_cert" ] && [ "$old_cert" != "$cert_id" ]; then
    save_previous_cloudflare_certificate "$old_host" "$old_cert"
  fi
  save_cloudflare_state "$host" "$port" "$zone_id" "$zone_name" "$dns_id" "$dns_owned" "$origin_ruleset_id" "$origin_rule_id" "$ssl_ruleset_id" "$ssl_rule_id" "$cert_id" "$dns_fingerprint" "$origin_fingerprint" "$ssl_fingerprint"
  CF_TXN_PHASE=committed
  cf_checkpoint_transaction
  clear_cloudflare_transaction_state
  tunnel_switch_finish
  log "Public HTTPS health, unauthenticated rejection, and authenticated MCP initialize all passed."
  cleanup_old_cloudflare "$old_host" "$old_zone" "$old_dns" "$old_dns_owned" "$old_origin_ruleset" "$old_origin_rule" "$old_ssl_ruleset" "$old_ssl_rule" "$old_cert" "$host" "$cert_id" "$zone_id" "$old_dns_fingerprint" "$old_origin_fingerprint" "$old_ssl_fingerprint"
  ui_notice success 'Public HTTPS and authenticated MCP checks passed.'
  printf 'MCP URL: %shttps://%s/mcp%s\n' "$BOLD" "$host" "$RESET"
  printf 'Next: choose ChatGPT Setup from the menu.\n'
) }

configure_local(){ (
  acquire_management_lock
  tunnel_pending && die "Reconcile the unfinished Tunnel transaction with Repair before changing connections."
  [ ! -e "$CF_TXN_STATE" ] && [ ! -L "$CF_TXN_STATE" ] || die "Resolve the pending Cloudflare transaction with cloudflare-cleanup before changing local connection state."
  local port
  port="${AI_SERVER_AGENT_PORT:-$(current_port)}"
  if ui_has_interactive_tty; then
    port="$(prompt_value 'Local MCP port' "$port")"
    if ! confirm "Switch Agent to local/private port $port (restart services if needed)?" no; then
      ui_notice info 'Cancelled before local connection changes.'
      return 20
    fi
  fi
  local unchanged_tunnel=no
  if tunnel_active && [ "$(config_get listen_address)" = "127.0.0.1:$port" ] &&
     [ -z "$(config_get tls_cert_file)" ] && [ -z "$(config_get tls_key_file)" ] &&
     systemctl is-active --quiet ai-server-agent.service &&
     systemctl is-active --quiet ai-server-agent-executor.service && credential_health; then
    unchanged_tunnel=yes
  fi
  tunnel_switch_begin
  trap tunnel_switch_exit EXIT
  if [ "$unchanged_tunnel" = yes ]; then
    systemctl is-active --quiet ai-server-agent.service &&
      systemctl is-active --quiet ai-server-agent-executor.service && credential_health ||
      die "Existing local MCP became unhealthy during Tunnel switch."
  else
    write_config local "$port" "" ""
    restart_and_verify_local || die "Local-mode activation failed. Inspect current config and Agent/Executor health before retrying; no automatic rollback was verified."
  fi
  save_local_state "$port"
  tunnel_switch_finish
  trap - EXIT
  log "Agent is now loopback-only. Existing TLS files and Cloudflare metadata were not deleted."
) }

configure_manual_tls(){ (
  acquire_management_lock
  tunnel_pending && die "Reconcile the unfinished Tunnel transaction with Repair before changing connections."
  [ ! -e "$CF_TXN_STATE" ] && [ ! -L "$CF_TXN_STATE" ] || die "Resolve the pending Cloudflare transaction with cloudflare-cleanup before changing TLS/connection state."
  need_cmd openssl; need_cmd jq
  local host port src_crt src_key key_pub cert_pub config_backup backup
  host="${AI_SERVER_AGENT_HOSTNAME:-}"; [ -n "$host" ] || host="$(prompt_value 'Public MCP hostname')"; host="${host,,}"; validate_hostname "$host"
  port="${AI_SERVER_AGENT_PORT:-$(current_port)}"
  if ui_has_interactive_tty; then port="$(prompt_value 'Public MCP port' "$port")"; fi
  src_crt="${AI_SERVER_AGENT_TLS_CERT_FILE:-}"; [ -n "$src_crt" ] || src_crt="$(prompt_value 'Existing TLS certificate PEM path')"
  src_key="${AI_SERVER_AGENT_TLS_KEY_FILE:-}"; [ -n "$src_key" ] || src_key="$(prompt_value 'Existing TLS private key PEM path')"
  [ -r "$src_crt" ] && [ -r "$src_key" ] || die "Certificate/key path is not readable."
  openssl x509 -in "$src_crt" -noout -checkhost "$host" >/dev/null || die "Certificate does not match $host."
  key_pub="$(openssl pkey -in "$src_key" -pubout -outform DER 2>/dev/null | sha256sum | awk '{print $1}')"; cert_pub="$(openssl x509 -in "$src_crt" -pubkey -noout 2>/dev/null | openssl pkey -pubin -outform DER 2>/dev/null | sha256sum | awk '{print $1}')"; [ "$key_pub" = "$cert_pub" ] || die "Certificate and private key do not match."
  if ui_has_interactive_tty && ! confirm "Apply TLS for $host on port $port and restart services? Existing files will be backed up for recovery." no; then
    ui_notice info 'Cancelled before TLS files or configuration were changed.'
    return 20
  fi
  tunnel_switch_begin
  trap tunnel_switch_exit EXIT
  backup="$(mktemp -d)"; [ -e "$TLS_DIR/origin.key" ] && cp -p "$TLS_DIR/origin.key" "$backup/origin.key" || true; [ -e "$TLS_DIR/origin.crt" ] && cp -p "$TLS_DIR/origin.crt" "$backup/origin.crt" || true
  install -d -o root -g "$AGENT_USER" -m 0750 "$TLS_DIR"; install -o root -g "$AGENT_USER" -m 0640 "$src_key" "$TLS_DIR/origin.key"; install -o root -g "$AGENT_USER" -m 0644 "$src_crt" "$TLS_DIR/origin.crt"
  config_backup="$(mktemp)"; cp -a "$CONFIG_FILE" "$config_backup"; write_config public "$port" "$TLS_DIR/origin.crt" "$TLS_DIR/origin.key"
  if ! restart_and_verify_local; then
    install -o root -g "$AGENT_USER" -m 0640 "$config_backup" "$CONFIG_FILE"
    restore_tls_backup "$backup"
    systemctl restart ai-server-agent-executor.service ai-server-agent.service || true
    rm -rf "$backup"; rm -f "$config_backup"
    die "Manual TLS activation failed. Previous files were restored on disk and service restart was attempted, but recovery health was NOT verified. Inspect current status before retrying."
  fi
  rm -rf "$backup"; rm -f "$config_backup"; save_manual_state "$host" "$port"
  tunnel_switch_finish
  trap - EXIT
  log "Manual TLS/public mode configured. DNS/edge routing remains your responsibility."
) }

cloudflare_cleanup(){ (
  acquire_management_lock
  local source zone_id dns_id dns_owned dns_fingerprint origin_ruleset_id origin_rule_id origin_fingerprint ssl_ruleset_id ssl_rule_id ssl_fingerprint cert_id host tmp old previous_zone previous_cert phase
  if [ -e "$CF_TXN_STATE" ] || [ -L "$CF_TXN_STATE" ]; then
    validate_cloudflare_transaction_state "$CF_TXN_STATE" || die "Cloudflare recovery journal is malformed/unsafe. It was left untouched; repair or inspect it explicitly before any cleanup mutation."
    phase="$(jq -r '.phase' "$CF_TXN_STATE")"; host="$(jq -r '.hostname' "$CF_TXN_STATE")"
    printf 'Incomplete Cloudflare transaction for: %s (phase: %s)\n' "$host" "$phase"
    if [ "$phase" = committed ] || [ "$phase" = rolled_back ]; then
      recover_cloudflare_transaction || die "Could not finalize the completed Cloudflare transaction journal."
      log "Completed Cloudflare transaction journal finalized without remote rollback."
      if tunnel_pending; then tunnel_recover || die "Cloudflare recovery finalized; Tunnel switch recovery remains incomplete."; fi
      return 0
    fi
    confirm "Retry the recorded rollback/recovery now?" no || { ui_notice info 'Cancelled; recovery journal left unchanged.'; return 20; }
    print_cf_token_guidance "$host"; load_cf_token
    if recover_cloudflare_transaction; then
      CF_TOKEN=""; log "Recorded Cloudflare recovery completed."
      if tunnel_pending; then tunnel_recover || die "Cloudflare recovery completed; Tunnel switch recovery remains incomplete."; fi
      return 0
    fi
    CF_TOKEN=""; die "Cloudflare recovery is still incomplete. Recovery state remains in $CF_TXN_STATE."
  fi
  # A retained Tunnel snapshot includes the Cloudflare ownership record.
  # Reconcile it before unrelated remote cleanup can invalidate that record.
  if tunnel_pending; then tunnel_recover || die "Reconcile the unfinished Tunnel transaction before Cloudflare cleanup."; fi
  previous_cert="$(managed_get '.cloudflare_previous_certificate.origin_certificate_id')"
  if [ -n "$previous_cert" ]; then
    host="$(managed_get '.cloudflare_previous_certificate.hostname')"
    printf 'Previous Cloudflare Origin CA certificate for: %s\n' "$host"
    confirm "Revoke this previously replaced certificate now?" no || { ui_notice info 'Cancelled; previous certificate retained.'; return 20; }
    print_cf_token_guidance "$host"; load_cf_token
    if cf_delete_owned "/certificates/$previous_cert"; then CF_TOKEN=""; clear_previous_cloudflare_certificate; log "Previous Origin CA certificate revoked or already absent."; return 0; fi
    CF_TOKEN=""; die "Previous certificate could not be revoked. Its ID remains recorded for a safe retry."
  fi
  previous_zone="$(managed_get '.cloudflare_previous.zone_id')"
  if [ -n "$previous_zone" ]; then
    source=previous
    zone_id="$previous_zone"; host="$(managed_get '.cloudflare_previous.hostname')"
    dns_id="$(managed_get '.cloudflare_previous.dns_record_id')"; dns_owned="$(managed_get '.cloudflare_previous.dns_record_owned')"; dns_owned="${dns_owned:-false}"; dns_fingerprint="$(managed_get '.cloudflare_previous.dns_record_fingerprint')"
    origin_ruleset_id="$(managed_get '.cloudflare_previous.origin_ruleset_id')"; origin_rule_id="$(managed_get '.cloudflare_previous.origin_rule_id')"; origin_fingerprint="$(managed_get '.cloudflare_previous.origin_rule_fingerprint')"
    ssl_ruleset_id="$(managed_get '.cloudflare_previous.ssl_config_ruleset_id')"; ssl_rule_id="$(managed_get '.cloudflare_previous.ssl_config_rule_id')"; ssl_fingerprint="$(managed_get '.cloudflare_previous.ssl_config_rule_fingerprint')"; cert_id="$(managed_get '.cloudflare_previous.origin_certificate_id')"
    printf 'Deferred Cloudflare cleanup hostname: %s\n' "$host"
  else
    source=current
    zone_id="$(managed_get '.cloudflare.zone_id')"; dns_id="$(managed_get '.cloudflare.dns_record_id')"; dns_owned="$(managed_get '.cloudflare.dns_record_owned')"; dns_owned="${dns_owned:-false}"; dns_fingerprint="$(managed_get '.cloudflare.dns_record_fingerprint')"
    origin_ruleset_id="$(managed_get '.cloudflare.origin_ruleset_id')"; origin_rule_id="$(managed_get '.cloudflare.origin_rule_id')"; origin_fingerprint="$(managed_get '.cloudflare.origin_rule_fingerprint')"
    ssl_ruleset_id="$(managed_get '.cloudflare.ssl_config_ruleset_id')"; ssl_rule_id="$(managed_get '.cloudflare.ssl_config_rule_id')"; ssl_fingerprint="$(managed_get '.cloudflare.ssl_config_rule_fingerprint')"; cert_id="$(managed_get '.cloudflare.origin_certificate_id')"; host="$(managed_get '.hostname')"
    [ -n "$zone_id" ] || { log "No recorded Cloudflare-managed resources."; return 0; }
    if [ "$(current_mode)" = "public" ] && [ "$(managed_get '.active_provider')" = "cloudflare" ]; then die "This Cloudflare hostname is currently carrying the MCP connection. Switch to local/manual mode before cleanup."; fi
    printf 'Recorded Cloudflare hostname: %s\n' "$host"
  fi
  if [ "$dns_owned" = "true" ]; then printf 'The DNS record is recorded as Agent-owned and can be removed by this cleanup.\n'; else printf 'The DNS record is external/reused and will be preserved.\n'; fi
  confirm "Delete recorded Agent-owned Cloudflare DNS (if any), Origin Rule, SSL rule and certificate? External/reused DNS is preserved." no || { ui_notice info 'Cancelled; recorded Cloudflare resources left unchanged.'; return 20; }
  print_cf_token_guidance "$host"; load_cf_token
  if ! delete_recorded_cloudflare_resources "$zone_id" "$dns_id" "$dns_owned" "$origin_ruleset_id" "$origin_rule_id" "$ssl_ruleset_id" "$ssl_rule_id" "$cert_id" "$dns_fingerprint" "$origin_fingerprint" "$ssl_fingerprint"; then CF_TOKEN=""; die "Cloudflare cleanup was incomplete or resource drift was detected. Recorded ownership state was preserved for a safe retry/manual resolution."; fi
  CF_TOKEN=""
  if [ "$source" = previous ]; then clear_previous_cloudflare_state; else tmp="$(mktemp)"; old="$(cat "$MANAGED_STATE")"; jq '.cloudflare={}' <<<"$old" > "$tmp"; atomic_install_file "$tmp" "$MANAGED_STATE" root "$AGENT_USER" 0640 || { rm -f "$tmp"; return 1; }; rm -f "$tmp"; fi
  log "Recorded Agent-owned Cloudflare resources were removed or already absent; external DNS and unrecorded rules were preserved."
) }

# Optional host maintenance uses the same worker CLI for preview, manual and
# scheduled cleanup. Never execute cache discovery/deletion as root.
CLEANUP_SERVICE=ai-server-agent-maintenance.service
CLEANUP_TIMER=ai-server-agent-maintenance.timer
CLEANUP_MARKER='# AI Server Agent managed host maintenance v1'
CLEANUP_UNIT_DIR=/etc/systemd/system

cleanup_unit_owned(){
  local file="$CLEANUP_UNIT_DIR/$1"
  [ -f "$file" ] && [ ! -L "$file" ] &&
    [ "$(stat -c '%u:%g:%a:%h' "$file")" = 0:0:644:1 ] &&
    grep -Fxq "$CLEANUP_MARKER" "$file"
}
cleanup_unit_available(){
  local unit="$1" file="$CLEANUP_UNIT_DIR/$1" fragment load active job
  [ -d "$CLEANUP_UNIT_DIR" ] && [ ! -L "$CLEANUP_UNIT_DIR" ] &&
    [ "$(stat -c '%u' "$CLEANUP_UNIT_DIR")" = 0 ] &&
    [ -z "$(find "$CLEANUP_UNIT_DIR" -maxdepth 0 -perm /022 -print)" ] || return 1
  fragment="$(systemctl show -p FragmentPath --value "$unit")" || return 1
  if [ -e "$file" ] || [ -L "$file" ]; then
    cleanup_unit_owned "$unit" || return 1
    [ "$fragment" = "$file" ] && return 0
  fi
  load="$(systemctl show -p LoadState --value "$unit")" || return 1
  active="$(systemctl show -p ActiveState --value "$unit")" || return 1
  job="$(systemctl show -p Job --value "$unit")" || return 1
  [ -z "$fragment" ] && [ "$load" = not-found ] &&
    { [ "$active" = inactive ] || [ "$active" = failed ]; } &&
    { [ -z "$job" ] || [ "$job" = 0 ]; }
}
cleanup_worker(){
  local worker state workspace home uid
  worker="$(config_get worker_user)"
  state="$(config_get state_dir)"
  workspace="$(config_get workspace_dir)"
  [ -n "$worker" ] && uid="$(id -u "$worker")" && [[ "$uid" =~ ^[0-9]+$ ]] && [ "$uid" != 0 ] ||
    die "Invalid maintenance worker identity."
  [[ "$state" = /* && "$workspace" = /* ]] || die "Missing configured state/workspace paths."
  home="$state/worker-home"
  # Match the existing worker runtime environment. In particular, do not
  # source user HOME or run package/cache tooling with root authority.
  runuser -u "$worker" -- /usr/bin/env -i HOME="$home" \
    PATH="/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin:$home/.cargo/bin" \
    LANG=C.UTF-8 LC_ALL=C.UTF-8 AI_SERVER_AGENT=1 \
    /usr/local/bin/ai-server-agent cache maintenance --workspace "$workspace" "$@" 9>&-
}
cleanup_timer_status(){
  local enabled active
  enabled="$(systemctl is-enabled "$CLEANUP_TIMER" 2>/dev/null || true)"
  active="$(systemctl is-active "$CLEANUP_TIMER" 2>/dev/null || true)"
  printf 'maintenance_timer: %s (%s)\n' "${enabled:-not-installed}" "${active:-unknown}" >&2
}
cleanup_enable(){
  acquire_management_lock
  local unit tmp
  for unit in "$CLEANUP_SERVICE" "$CLEANUP_TIMER"; do
    cleanup_unit_available "$unit" || die "Maintenance unit name is occupied or unsafe: $unit"
  done
  # A compatible update preserves these units and the selected policy. An
  # older rollback which lacks the worker maintenance command skips the
  # oneshot rather than executing an unsupported manager action.
  tmp="$(mktemp)" || die "Could not stage maintenance service."
  {
    printf '%s\n' "$CLEANUP_MARKER"
    cat <<'ASA_CLEANUP_SERVICE'
[Unit]
Description=AI Server Agent optional host maintenance
ConditionFileIsExecutable=/usr/local/bin/ai-server-agent
ConditionFileIsExecutable=/usr/local/sbin/ai-server-agent-manage
After=local-fs.target

[Service]
Type=oneshot
Nice=10
IOSchedulingClass=idle
ExecCondition=/usr/local/sbin/ai-server-agent-manage cleanup --supported
ASA_CLEANUP_SERVICE
    printf 'ExecStart=/usr/local/sbin/ai-server-agent-manage cleanup --scheduled'
    # cleanup_dispatch has validated every persisted argument as one numeric
    # flag; no shell/systemd expansion or operator-supplied executable.
    if [ "$#" -gt 0 ]; then printf ' %s' "$@"; fi
    printf '\n'
  } > "$tmp"
  if ! atomic_install_file "$tmp" "$CLEANUP_UNIT_DIR/$CLEANUP_SERVICE" root root 0644; then
    rm -f -- "$tmp"; die "Could not install maintenance service."
  fi
  {
    printf '%s\n' "$CLEANUP_MARKER"
    cat <<'ASA_CLEANUP_TIMER'
[Unit]
Description=Daily optional AI Server Agent host maintenance

[Timer]
OnCalendar=daily
RandomizedDelaySec=30m
Persistent=true

[Install]
WantedBy=timers.target
ASA_CLEANUP_TIMER
  } > "$tmp"
  if ! atomic_install_file "$tmp" "$CLEANUP_UNIT_DIR/$CLEANUP_TIMER" root root 0644; then
    rm -f -- "$tmp"; die "Could not install maintenance timer."
  fi
  rm -f -- "$tmp"
  systemctl daemon-reload
  systemctl enable --now "$CLEANUP_TIMER"
  systemctl is-enabled --quiet "$CLEANUP_TIMER" && systemctl is-active --quiet "$CLEANUP_TIMER" ||
    die "Maintenance timer activation not verified."
  cleanup_timer_status
}
cleanup_disable(){
  acquire_management_lock
  local unit
  for unit in "$CLEANUP_TIMER" "$CLEANUP_SERVICE"; do
    cleanup_unit_available "$unit" || die "Maintenance unit name is occupied or unsafe: $unit"
  done
  if cleanup_unit_owned "$CLEANUP_TIMER"; then
    systemctl disable --now "$CLEANUP_TIMER"
  fi
  # The lifecycle lock excludes an active cleanup manager. Cancel a queued
  # activation too, so disable cannot leave a delayed destructive run behind.
  if cleanup_unit_owned "$CLEANUP_SERVICE"; then
    systemctl stop "$CLEANUP_SERVICE"
    case "$(systemctl show -p ActiveState --value "$CLEANUP_SERVICE")" in
      inactive|failed) ;;
      *) die "Maintenance service shutdown not verified." ;;
    esac
  fi
  cleanup_timer_status
}
cleanup_root_pressure(){
  local available used sample
  if ! sample="$(LC_ALL=C df -Pk -- / | awk 'NR==2 {gsub(/%/,"",$5); print $4,$5}')" ||
     ! read -r available used <<< "$sample" ||
     ! [[ "$available" =~ ^[0-9]+$ && "$used" =~ ^[0-9]+$ ]]; then
    printf 'Root filesystem pressure unavailable; skipped native cleanup.\n' >&2
    return 2
  fi
  (( used >= cleanup_max_used || available < cleanup_min_free*1024 ))
}
cleanup_snap_candidates(){
  local all current
  # snap list --all marks every non-active revision disabled, including
  # an intentionally disabled current revision. The default unfiltered
  # list selects the installed current revision even for disabled snaps.
  if ! all="$(LC_ALL=C snap list --all)"; then
    printf 'Snap full inventory unavailable; skipped.\n' >&2
    return 1
  fi
  if ! current="$(LC_ALL=C snap list)"; then
    printf 'Snap current-revision inventory unavailable; skipped.\n' >&2
    return 1
  fi
  # Require positive evidence of a different current revision for each
  # instance. Empty inventories are valid; a missing current row is not
  # evidence that a disabled revision is historical.
  LC_ALL=C awk '
    FNR==1 { next }
    NF<6 || $1 !~ /^[a-z0-9][a-z0-9_-]*$/ || $3 !~ /^(x)?[0-9]+$/ { next }
    FILENAME==ARGV[1] { current[$1]=$3; next }
    ($1 in current) && current[$1]!=$3 && $NF ~ /(^|,)disabled(,|$)/ { print $1,$3 }
  ' <(printf '%s\n' "$current") <(printf '%s\n' "$all")
}
cleanup_system(){
  local apply="$1" rc=0 rows name rev state pressure
  printf 'root_filesystem:\n' >&2
  LC_ALL=C df -h -- / >&2 || rc=1
  if [ "$apply" = false ]; then
    if command -v snap >/dev/null 2>&1; then
      printf 'inactive_snap_revisions:\n' >&2
      if rows="$(cleanup_snap_candidates)"; then
        if [ -n "$rows" ]; then printf '%s\n' "$rows" >&2; fi
      else rc=1; fi
    fi
    if command -v journalctl >/dev/null 2>&1; then journalctl --disk-usage >&2 || rc=1; fi
    return "$rc"
  fi
  # Native package/log operations only on real root-filesystem pressure,
  # and stop as soon as the configured free-space target is met.
  if cleanup_root_pressure; then
    if command -v apt-get >/dev/null 2>&1; then apt-get clean >&2 || rc=1; fi
  else
    pressure=$?; [ "$pressure" = 1 ] || return "$pressure"
    return "$rc"
  fi
  if cleanup_root_pressure; then
    if command -v snap >/dev/null 2>&1; then
      if rows="$(cleanup_snap_candidates)"; then
        while read -r name rev; do
          [ -n "$name" ] || continue
          [[ "$name" =~ ^[a-z0-9][a-z0-9_-]*$ && "$rev" =~ ^([0-9]+|x[0-9]+)$ ]] || { rc=1; continue; }
          if cleanup_root_pressure; then
            # Apply the same eligibility as preview to fresh native
            # inventories. Missing, newly active or current revisions
            # are normal skips; a failed query is a partial failure.
            if state="$(cleanup_snap_candidates)"; then
              if printf '%s\n' "$state" | awk -v n="$name" -v r="$rev" '$1==n && $2==r { found=1 } END { exit !found }'; then
                snap remove "$name" --revision="$rev" >&2 || rc=1
              fi
            else
              printf 'Snap inventory revalidation failed for %s revision %s; skipped.\n' "$name" "$rev" >&2
              rc=1; break
            fi
          else
            pressure=$?; [ "$pressure" = 1 ] || rc=1; break
          fi
        done <<< "$rows"
      else rc=1; fi
    fi
  else pressure=$?; [ "$pressure" = 1 ] || rc=1; fi
  if cleanup_root_pressure; then
    if (( cleanup_journal_mib > 0 )) && command -v journalctl >/dev/null 2>&1; then
      # Native vacuum only affects archived journals; no global log policy.
      journalctl --vacuum-size="${cleanup_journal_mib}M" >&2 || rc=1
    fi
  else pressure=$?; [ "$pressure" = 1 ] || rc=1; fi
  printf 'root_filesystem_after:\n' >&2
  LC_ALL=C df -h -- / >&2 || rc=1
  return "$rc"
}
cleanup_dispatch(){
  local action="${1:-apply}" arg rc=0
  local cleanup_max_used=80 cleanup_min_free=4096 cleanup_journal_mib=500
  local -a worker_args=() policy_args=()
  if [ "$#" -gt 0 ]; then shift; fi
  case "$action" in
    --supported) [ "$#" = 0 ] || return 2; /usr/local/bin/ai-server-agent cache maintenance --supported; return ;;
    status|--dry-run|preview|apply|--apply|--scheduled|enable|disable) ;;
    *) die "Usage: ai-server-agent-manage cleanup [status|--dry-run|--apply|enable|disable] [policy flags]" ;;
  esac
  for arg in "$@"; do
    # The numeric-only form is also safe to store in a systemd ExecStart.
    [[ "$arg" =~ ^--(max-used-percent|min-free-mib|go-cache-mib|older-days|go-older-hours|journal-mib)=(0|[1-9][0-9]{0,9})$ ]] ||
      die "Invalid cleanup policy flag: $arg"
    policy_args+=("$arg")
    case "$arg" in
      --journal-mib=*) cleanup_journal_mib="${arg#*=}";;
      --max-used-percent=*) cleanup_max_used="${arg#*=}"; worker_args+=("$arg");;
      --min-free-mib=*) cleanup_min_free="${arg#*=}"; worker_args+=("$arg");;
      *) worker_args+=("$arg");;
    esac
  done
  /usr/local/bin/ai-server-agent cache maintenance --check-policy "${worker_args[@]}" ||
    die "Invalid worker cleanup policy."
  (( cleanup_journal_mib <= 1073741824 )) || die "Invalid journal cleanup policy."
  case "$action" in
    enable) cleanup_enable "${policy_args[@]}";;
    disable) [ "${#policy_args[@]}" = 0 ] || die "cleanup disable takes no policy flags"; cleanup_disable;;
    status|--dry-run|preview)
      cleanup_timer_status
      cleanup_worker "${worker_args[@]}" || rc=1
      cleanup_system false || rc=1
      return "$rc";;
    apply|--apply|--scheduled)
      acquire_management_lock
      cleanup_worker --apply "${worker_args[@]}" || rc=1
      cleanup_system true || rc=1
      return "$rc";;
  esac
}

update_agent(){ [ -x "$UPDATE_HELPER" ] || die "Update helper is missing: $UPDATE_HELPER"; "$UPDATE_HELPER"; }

repair(){
  acquire_management_lock
  tunnel_recover || die "Tunnel recovery remains incomplete."
  if tunnel_active; then
    if systemctl is-active --quiet ai-server-agent.service &&
       systemctl is-active --quiet ai-server-agent-executor.service &&
       credential_health; then
      ui_wrap '' 'Core is healthy. Repairing only the OpenAI Tunnel service.'
      tunnel_resume
      log "Local MCP and OpenAI Tunnel verified."
      return 0
    fi
  fi
  ui_wrap '' 'Repair restarts and validates the services. If local health still fails, it runs the channel-aware updater.'
  if restart_and_verify_local; then
    log "Services and local health are healthy."
    if tunnel_active; then tunnel_resume; fi
  else warn "Local health failed; attempting channel-aware reinstall/update."; update_agent; fi
}

run_uninstall(){
  local purge="${1:-0}"
  [ -x "$UNINSTALL_HELPER" ] || die "Uninstall helper is missing: $UNINSTALL_HELPER"
  if [ "$purge" = "1" ]; then
    printf '%sPURGE removes Agent-owned config/state/log/runtime and the aiagent/aibrowser identities.%s\n' "$RED" "$RESET"
    printf 'It still preserves /srv/ai-workspace and the aiworker identity.\n'
    if [ -s "$CF_TXN_STATE" ] || [ -n "$(managed_get '.cloudflare.zone_id')" ] || [ -n "$(managed_get '.cloudflare_previous.zone_id')" ] || [ -n "$(managed_get '.cloudflare_previous_certificate.origin_certificate_id')" ]; then warn "Cloudflare-managed resources or recovery state are still recorded. Use Cloudflare cleanup first if you want them removed too."; fi
    confirm "Purge Agent-owned config/state/logs/runtime and aiagent/aibrowser identities? Workspace and aiworker are preserved." no || { ui_notice info 'Cancelled; purge not started.'; return 20; }
    AI_SERVER_AGENT_YES=1 "$UNINSTALL_HELPER" --purge
  else
    ui_wrap '' 'Safe uninstall removes services, binary, and management command while preserving config/state/users/workspace.'
    confirm "Uninstall Agent services and binaries, preserving config, state, users and workspace?" no || { ui_notice info 'Cancelled; uninstall not started.'; return 20; }
    AI_SERVER_AGENT_YES=1 "$UNINSTALL_HELPER"
  fi
}


connection_menu(){
  ui_enable_menu_interrupt
  ui_has_interactive_tty || die "Interactive connection setup requires a terminal."
  while true; do
    header
    ui_section 'Connection setup'
    ui_option 1 'OpenAI Secure MCP Tunnel'
    ui_option 2 'Cloudflare HTTPS domain'
    ui_option 3 'Local/private (tunnel or SSH)'
    ui_option 4 'Existing TLS certificate (advanced)'
    ui_option 0 'Back' navigation
    local choice
    if ! ui_read_choice choice 'Choose: '; then
      [ "${UI_SIGINT_CAUGHT:-0}" = 1 ] && continue
      return 0
    fi
    case "$choice" in
      1|2|3|4)
        case "$choice" in
          1) ui_menu_action configure_openai_tunnel ;;
          2) ui_menu_action configure_cloudflare ;;
          3) ui_menu_action configure_local ;;
          4) ui_menu_action configure_manual_tls ;;
        esac
        if [ "$UI_LAST_ACTION_OK" = 1 ]; then
          pause
          return 0
        fi
        ui_notice warning 'Connection setup was not verified. Check Status and any recovery state before retrying; choose another method or 0 to return to the main menu.'
        pause ;;
      0|b|B) return ;;
      *) ui_notice warning 'Choose 1, 2, 3, 4 or 0.'; pause ;;
    esac
  done
}



first_run(){
  ui_enable_menu_interrupt
  ui_has_interactive_tty || die "First-run setup requires an interactive terminal."
  local choice attempted=0
  while true; do
    header
    ui_section 'Initial connection setup'
    ui_wrap '  ' 'The Agent core is installed. Choose how an authorized MCP client will connect.'
    ui_option 1 'OpenAI Secure MCP Tunnel'
    ui_option 2 'Cloudflare domain (guided HTTPS)'
    ui_option 3 'Local/private (private tunnel)'
    ui_option 4 'Existing TLS cert (advanced)'
    if [ "$attempted" = 0 ] && [ "$(current_mode)" = local ]; then
      ui_option 0 'Configure later (keep local)' navigation
    else
      ui_option 0 'Configure later (check status)' navigation
    fi
    if ! ui_read_choice choice 'Choose [2]: '; then
      [ "${UI_SIGINT_CAUGHT:-0}" = 1 ] && continue
      return 20
    fi
    choice="${choice:-2}"
    case "$choice" in
      0)
        # A prior failed attempt might have changed the connection before
        # verified rollback. Never assert that the listener is still local.
        if [ "${AI_SERVER_AGENT_MCP_AUTH_FD:-}" = 3 ]; then exec 3<&-; fi
        if [ "$attempted" = 0 ] && [ "$(current_mode)" = local ]; then
          printf '\nSetup deferred. The Agent remains installed and healthy in local mode.\n'
        else
          ui_notice warning 'Setup deferred after an attempted change. Check current Status/health and recovery state before retrying.'
        fi
        return 20 ;;
      1|2|3|4) ;;
      *) ui_notice warning 'Select 1, 2, 3, 4 or 0. No setup action started.'; pause; continue ;;
    esac
    attempted=1
    # First-run installer bearer FD 3 is genuinely one-use. A failed
    # Cloudflare attempt can be retried interactively with a fresh hidden
    # bearer prompt; never reuse an exhausted inherited descriptor.
    if [ "$choice" != 2 ] && [ "${AI_SERVER_AGENT_MCP_AUTH_FD:-}" = 3 ]; then
      exec 3<&-
      unset AI_SERVER_AGENT_MCP_AUTH_FD
    fi
    case "$choice" in
      1) ui_menu_action configure_openai_tunnel ;;
      2) ui_menu_action configure_cloudflare ;;
      3) ui_menu_action configure_local ;;
      4) ui_menu_action configure_manual_tls ;;
    esac
    if [ "$choice" = 2 ] && [ "${AI_SERVER_AGENT_MCP_AUTH_FD:-}" = 3 ]; then
      exec 3<&-
      unset AI_SERVER_AGENT_MCP_AUTH_FD
    fi
    if [ "$UI_LAST_ACTION_OK" = 1 ]; then break; fi
    ui_notice warning 'Connection setup was not verified. Review the error or recovery state, choose another connection option, or select 0 to defer.'
    pause
  done
  ui_notice success 'Connection setup completed and verified.'
  ui_wrap '' 'Use sudo ai-server-agent-manage any time to change settings.'
  printf '\n'
  chatgpt_setup
}

menu(){
  ui_enable_menu_interrupt
  ui_has_interactive_tty || die "The interactive menu requires a terminal. Use a subcommand for automation."
  while true; do
    header
    ui_section 'Connection and status'
    ui_option 1 'Status and health'
    ui_option 2 'ChatGPT / MCP client setup'
    ui_option 3 'Connection / TLS setup'
    ui_option 4 'Renew Cloudflare certificate' caution
    ui_section 'Agent operations'
    ui_option 5 'Update Agent' caution
    ui_option 6 'Repair / restart services' caution
    ui_section 'Removal (destructive)'
    ui_option 7 'Uninstall (preserve data)' destructive
    ui_option 8 'Purge Agent-owned data' destructive
    ui_option 9 'Delete Cloudflare resources' destructive
    ui_section 'Settings and access'
    ui_option 10 'MCP credentials' caution
    ui_option 11 'Runtime capacity / timeouts'
    ui_option 12 'Server purpose / label'
    ui_option 0 'Exit' navigation
    local choice
    if ! ui_read_choice choice 'Choose: '; then
      [ "${UI_SIGINT_CAUGHT:-0}" = 1 ] && continue
      return 0
    fi
    case "$choice" in
      1) ui_menu_action status; pause ;;
      2) ui_menu_action chatgpt_setup; pause ;;
      3) connection_menu ;;
      4)
        if [ -z "$(managed_get '.cloudflare.zone_id')" ]; then
          ui_notice warning 'No managed Cloudflare domain recorded; configure a domain first.'
        else
          ui_menu_action configure_cloudflare
        fi
        pause ;;
      5)
        if confirm "Update using the configured install channel? Services may restart, and update failure requires recovery." no; then
          ui_menu_action update_agent
        else
          ui_notice info 'Cancelled; update not started.'
        fi
        pause ;;
      6)
        if confirm "Restart/repair Agent services? If health fails, repair may run the channel-aware updater." no; then
          ui_menu_action repair
        else
          ui_notice info 'Cancelled; repair not started.'
        fi
        pause ;;
      7|8)
        if [ "$choice" = 7 ]; then
          ui_menu_action run_uninstall 0
        else
          ui_menu_action run_uninstall 1
        fi
        # Successful removal replaces the normal return path: the management
        # binary may have been uninstalled and the menu must not keep running.
        [ -x "$RUNTIME_BINARY" ] || return 0
        pause ;;
      9) ui_menu_action cloudflare_cleanup; pause ;;
      10) credential_menu ;;
      11) runtime_menu ;;
      12) profile_menu ;;
      0|q|Q) return ;;
      *) ui_notice warning 'Unknown option; select a listed number or 0 to exit.'; pause ;;
    esac
  done
}

manage_usage(){
  ui_section 'AI Server Agent management'
  ui_wrap '  ' 'Usage: sudo ai-server-agent-manage [command] [arguments]'
  ui_section 'Inspect and connect'
  ui_wrap '  ' 'menu (default), status, setup, chatgpt-setup, profile-show, runtime-show, credential-status'
  ui_section 'Update settings'
  ui_wrap '  ' 'profile-set development|validation|production, profile-label <label>, profile-label-clear'
  ui_wrap '  ' 'runtime-set <key> <integer>, runtime-reset <key>'
  ui_wrap '  ' 'credential-rotate direct-<client>, credential-revoke direct-<client> (default and secondary remain valid names)'
  ui_wrap '  ' 'credential-prepare-rollback (explicitly remove optional credentials before a compatible older release)'
  ui_section 'Connection and lifecycle'
  ui_wrap '  ' 'configure-openai-tunnel, configure-cloudflare, configure-local, configure-manual-tls, cloudflare-cleanup'
  ui_wrap '  ' 'cleanup [status|--dry-run|--apply|enable|disable] (optional host maintenance)'
  ui_wrap '  ' 'update, repair, uninstall, purge'
  ui_section 'Safety'
  ui_wrap '  ' 'State-changing commands may restart services or change protected settings. Use the interactive menu for guided confirmations; noninteractive subcommands keep their documented arguments, locks and security requirements.'
}

if [ "${AI_SERVER_AGENT_MANAGE_LIBRARY_ONLY:-0}" = "1" ]; then return 0 2>/dev/null || exit 0; fi
if [ "${1:-}" = help ] || [ "${1:-}" = --help ] || [ "${1:-}" = -h ]; then manage_usage; exit 0; fi

need_root
[ -s "$CONFIG_FILE" ] || die "AI Server Agent is not installed or $CONFIG_FILE is missing."

case "${1:-menu}" in
  menu) menu ;;
  first-run) first_run ;;
  status) status ;;
  runtime-show) [ "$#" -eq 1 ] || die "Usage: ai-server-agent-manage runtime-show"; runtime_show ;;
  runtime-set) [ "$#" -eq 3 ] || die "Usage: ai-server-agent-manage runtime-set <key> <integer>"; runtime_apply set "$2" "$3" ;;
  runtime-reset) [ "$#" -eq 2 ] || die "Usage: ai-server-agent-manage runtime-reset <key>"; runtime_apply reset "$2" ;;
  profile-show) [ "$#" -eq 1 ] || die "Usage: ai-server-agent-manage profile-show"; profile_show ;;
  profile-set) [ "$#" -eq 2 ] || die "Usage: ai-server-agent-manage profile-set development|validation|production"; profile_apply environment_profile "$2" ;;
  profile-label) [ "$#" -eq 2 ] || die "Usage: ai-server-agent-manage profile-label '<label>'"; profile_apply server_label "$2" ;;
  profile-label-clear) [ "$#" -eq 1 ] || die "Usage: ai-server-agent-manage profile-label-clear"; profile_apply server_label "" ;;
  chatgpt|chatgpt-setup) chatgpt_setup ;;
  reveal-auth) reveal_auth ;;
  credentials|credential-status) credential_status ;;
  credential-rotate) [ "$#" -eq 2 ] || die "Usage: ai-server-agent-manage credential-rotate direct-<client>"; credential_issue "$2" ;;
  credential-revoke) [ "$#" -eq 2 ] || die "Usage: ai-server-agent-manage credential-revoke direct-<client>"; credential_revoke "$2" ;;
  credential-prepare-rollback) [ "$#" -eq 1 ] || die "Usage: ai-server-agent-manage credential-prepare-rollback"; credential_prepare_rollback ;;
  setup|configure) connection_menu ;;
  configure-openai-tunnel) configure_openai_tunnel ;;
  tunnel-resume) tunnel_resume ;;
  tunnel-legacy-prepare) tunnel_legacy_prepare ;;
  tunnel-legacy-commit) tunnel_legacy_commit ;;
  tunnel-recover) tunnel_recover ;;
  configure-cloudflare) configure_cloudflare ;;
  configure-local) configure_local ;;
  configure-manual-tls) configure_manual_tls ;;
  cloudflare-cleanup) cloudflare_cleanup ;;
  cleanup) shift; cleanup_dispatch "$@" ;;
  update) update_agent ;;
  repair) repair ;;
  uninstall) run_uninstall 0 ;;
  purge) run_uninstall 1 ;;
  *) die "Unknown command: ${1:-}. Run 'ai-server-agent-manage help' for the complete command list." ;;
esac
