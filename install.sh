#!/usr/bin/env bash
set -Eeuo pipefail

# Verify root command search paths before executing any PATH-resolved tool.
# Do not silently discard an explicitly configured path: CI legitimately uses
# an isolated root-owned systemctl fault fixture to prove rollback recovery.
REPO="ach1992/ai-server-agent"
AGENT_VERSION="${AI_SERVER_AGENT_VERSION:-source}"
if [ "$AGENT_VERSION" != "source" ] && [ -z "${AI_SERVER_AGENT_REF+x}" ]; then
  REF="$AGENT_VERSION"
else
  REF="${AI_SERVER_AGENT_REF:-main}"
fi
GO_VERSION="1.26.5"
INSTALL_BIN="/usr/local/bin/ai-server-agent"
MANAGE_BIN="/usr/local/sbin/ai-server-agent-manage"
LIB_DIR="/usr/local/lib/ai-server-agent"
CONFIG_DIR="/etc/ai-server-agent"
STATE_DIR="/var/lib/ai-server-agent"
LOG_DIR="/var/log/ai-server-agent"
WORKSPACE_DIR="/srv/ai-workspace"
CONFIG_FILE="$CONFIG_DIR/config.json"
CONTROL_DIR="$CONFIG_DIR/control"
INSTALL_STATE="$CONTROL_DIR/install-state.json"
MANAGED_STATE="$CONFIG_DIR/managed.json"
MCP_AUTH_HEADER_FILE="$CONFIG_DIR/mcp.authorization"
MCP_CREDENTIAL_STORE="$CONFIG_DIR/mcp-credentials.json"
LEGACY_MCP_TOKEN_FILE="$CONFIG_DIR/mcp.token"
AUDIT_FINGERPRINT_KEY="$CONFIG_DIR/audit-fingerprint.key"
AGENT_USER="aiagent"
WORKER_USER="aiworker"
# Separate unprivileged UID for isolated Browser sessions and private Trace ZIPs.
BROWSER_USER="aibrowser"
BROWSER_HOME="$STATE_DIR/browser-home"
# Developer Runtime HOME is Agent-managed state, never the project checkout.
WORKER_HOME="$STATE_DIR/worker-home"
PORT="${AI_SERVER_AGENT_PORT:-3210}"
MODE="${AI_SERVER_AGENT_BIND_MODE:-local}"
TLS_CERT_FILE="${AI_SERVER_AGENT_TLS_CERT_FILE:-}"
TLS_KEY_FILE="${AI_SERVER_AGENT_TLS_KEY_FILE:-}"
HOSTNAME_VALUE="${AI_SERVER_AGENT_HOSTNAME:-}"
TRACK_REF="${AI_SERVER_AGENT_TRACK_REF:-$REF}"
NONINTERACTIVE="${AI_SERVER_AGENT_NONINTERACTIVE:-0}"
SETUP_MODE="${AI_SERVER_AGENT_SETUP_MODE:-}"
ENVIRONMENT_PROFILE=""
SERVER_LABEL=""
CHECK_ONLY=0
RESOLVE_REF_ONLY=0
FRESH_INSTALL=1
INSTANCE_ID=""
SETUP_INCOMPLETE=0
RESOLVED_SOURCE_REF=""
MCP_ACTIVATION_TOKEN=""
MCP_CREDENTIAL_ORIGIN=""
MCP_STORE_CREATED=0
MCP_MIGRATION_SWITCHED=0
MCP_MIGRATION_RECOVERING=0
PREVIOUS_CONFIG_BACKUP=""
PREVIOUS_INSTALL_STATE_BACKUP=""
PREVIOUS_INSTALL_STATE_PRESENT=0
PREVIOUS_CREDENTIAL_STORE=""
# Resolve the local payload root without invoking PATH-based dirname before
# validating root search-path provenance.
if [[ "${BASH_SOURCE[0]:-}" = */* ]]; then
  SCRIPT_DIR="$(cd -- "${BASH_SOURCE[0]%/*}" 2>/dev/null && pwd || true)"
else
  SCRIPT_DIR="$PWD"
fi
LIFECYCLE_LOCK_DIR=/run/lock/ai-server-agent
LIFECYCLE_LOCK="$LIFECYCLE_LOCK_DIR/management.lock"

installation_error_recovery(){
  local failed_line="$1"
  trap - ERR
  if [ "$MCP_MIGRATION_SWITCHED" -eq 1 ] && [ "$MCP_MIGRATION_RECOVERING" -eq 0 ]; then
    MCP_MIGRATION_RECOVERING=1
    rollback_legacy_mcp_migration "installation error at line $failed_line"
  fi
  printf '[ERROR] Installation failed at line %s. Review the output above.\n' "$failed_line" >&2
}
trap 'installation_error_recovery "$LINENO"' ERR

# The installer is a standalone authenticated release asset. Keep its
# terminal presentation self-contained rather than sourcing a mutable helper.
installer_message(){
  local kind="$1" message color=""; shift
  message="$(printf '%s' "$*" | LC_ALL=C tr -d '\000-\037\177')"
  if [ -t 1 ] && [ -z "${NO_COLOR:-}" ] && [ "${TERM:-dumb}" != dumb ]; then
    case "$kind" in
      INFO) color=$'\033[36m' ;;
      SUCCESS) color=$'\033[32m' ;;
      WARNING) color=$'\033[33m' ;;
      ERROR) color=$'\033[31m' ;;
    esac
    printf '%s%s:%s %s\n' "$color" "$kind" $'\033[0m' "$message"
  elif [ "$kind" = INFO ]; then
    printf '[ai-server-agent] %s\n' "$message"
  else
    printf '[ai-server-agent] %s: %s\n' "$kind" "$message"
  fi
}
log(){ installer_message INFO "$*"; }
warn(){ installer_message WARNING "$*" >&2; }
die(){
  if [ "$MCP_MIGRATION_SWITCHED" -eq 1 ] && [ "$MCP_MIGRATION_RECOVERING" -eq 0 ]; then
    MCP_MIGRATION_RECOVERING=1
    rollback_legacy_mcp_migration "$*"
  fi
  installer_message ERROR "$*" >&2
  exit 1
}
# Emit root-preflight errors using Bash builtins only. Calling the normal
# formatted die() before PATH is verified could execute a caller-selected tr.
root_path_violation(){
  builtin printf '[ai-server-agent] ERROR: %s\n' "$*" >&2
  exit 1
}

# Executable and installed management paths are root trust boundaries.
# In particular, a root:root 0755 binary is NOT trustworthy through a
# root-owned but world-writable /usr/local/bin. Reject, never repair the
# operator's shared system directories. Missing final entries are safe to
# create later only if their entire existing parent chain is trusted.
verify_privileged_install_path(){
  local path="$1" kind="$2" current="" component identity owner mode links
  local -a components
  local LC_ALL=C
  [[ "$path" = /* && "$path" != "/" ]] || root_path_violation "Privileged install path must be absolute: $path"
  # A selected executable's canonical target may contain newlines even when
  # PATH itself does not. Reject controls before the slash-separated read
  # so target ancestry cannot be silently truncated to a trusted prefix.
  [[ "$path" != *[[:cntrl:]]* ]] ||
    root_path_violation "Refusing control characters in privileged install path."
  IFS=/ read -r -a components <<< "${path#/}"
  for component in "${components[@]}"; do
    [[ -n "$component" && "$component" != "." && "$component" != ".." ]] ||
      root_path_violation "Invalid privileged install path component: $path"
    current="$current/$component"
    [ ! -L "$current" ] || root_path_violation "Unsafe symlink in privileged install path: $current. Correct the path as root before retrying."
    if [ ! -e "$current" ]; then
      [ "$current" = "$path" ] || root_path_violation "Missing privileged install parent directory: $current"
      continue
    fi
    if [ "$current" != "$path" ] || [ "$kind" = directory ]; then
      [ -d "$current" ] || root_path_violation "Privileged install path component is not a directory: $current"
    else
      [ "$kind" = file ] && [ -f "$current" ] ||
        root_path_violation "Privileged install target is not a regular file: $current"
    fi
    identity="$(/usr/bin/stat -c '%u:%a' -- "$current")" ||
      root_path_violation "Cannot inspect privileged install path: $current"
    owner="${identity%%:*}"
    mode="${identity#*:}"
    [[ "$owner" = 0 && "$mode" =~ ^[0-7]{3,4}$ ]] ||
      root_path_violation "Privileged install path is not root-owned with a valid mode: $current ($identity)"
    if (( (8#$mode & 0022) != 0 )); then
      root_path_violation "Privileged install path is writable by non-root users: $current (mode $mode). Refusing to change its permissions automatically."
    fi
    if [ "$current" = "$path" ] && [ "$kind" = file ]; then
      links="$(/usr/bin/stat -c '%h' -- "$current")" ||
        root_path_violation "Cannot inspect privileged install file link count: $current"
      [[ "$links" =~ ^[0-9]+$ && "$links" -eq 1 ]] ||
        root_path_violation "Privileged install target must not be hardlinked: $current"
    fi
  done
}

# Debian 11 may ship coreutils readlink in /bin while newer usrmerged
# images ship it in /usr/bin. Resolve only from these fixed OS locations,
# after checking the actual resolver file and its complete ancestry.
trusted_root_readlink(){
  local binary
  if [ -x /usr/bin/readlink ]; then
    binary=/usr/bin/readlink
  elif [ -x /bin/readlink ]; then
    binary=/bin/readlink
  else
    root_path_violation "A trusted coreutils readlink binary is unavailable."
  fi
  verify_privileged_install_path "$binary" file
  "$binary" "$@"
}

verify_privileged_install_targets(){
  local installed_helper
  verify_privileged_install_path /usr/local/bin directory
  verify_privileged_install_path "$INSTALL_BIN" file
  verify_privileged_install_path /usr/local/sbin directory
  verify_privileged_install_path "$MANAGE_BIN" file
  verify_privileged_install_path /usr/local/lib directory
  verify_privileged_install_path "$LIB_DIR" directory
  for installed_helper in manage.sh tunnel.sh update.sh uninstall.sh ensure-lifecycle-lock.sh; do
    # When the Agent library directory does not yet exist, the helper
    # checks are performed after its secure creation and before writing.
    if [ -d "$LIB_DIR" ]; then
      verify_privileged_install_path "$LIB_DIR/$installed_helper" file
    fi
  done
  # Unlike immutable Stable release assets, an explicit source binary
  # override comes from the operator. Verify the input executable and
  # ancestors before locks, packages or privileged config compatibility.
  if [ -n "${AI_SERVER_AGENT_BINARY:-}" ]; then
    verify_privileged_install_path "$AI_SERVER_AGENT_BINARY" file
    [ -f "$AI_SERVER_AGENT_BINARY" ] && [ -x "$AI_SERVER_AGENT_BINARY" ] ||
      root_path_violation "Source Agent binary must be an existing executable file: $AI_SERVER_AGENT_BINARY"
  fi
}

# All root PATH entries must have the same trusted ancestry as installed
# privileged binaries. /bin and /sbin are allowed only as verified usrmerge
# aliases to their checked /usr equivalents.
verify_privileged_search_path(){
  local entry canonical remainder
  local LC_ALL=C
  [[ -n "${PATH:-}" ]] ||
    root_path_violation "Refusing an empty/current-directory component in root PATH."
  # A here-string/read -a parses only the first line of PATH. Bash command
  # lookup instead sees its entire value: reject controls, then split every
  # colon-delimited component with Bash parameter expansion (losslessly).
  [[ "$PATH" != *[[:cntrl:]]* ]] ||
    root_path_violation "Refusing control characters in root PATH."
  remainder="$PATH"
  while :; do
    entry="${remainder%%:*}"
    [[ -n "$entry" ]] ||
      root_path_violation "Refusing an empty/current-directory component in root PATH."
    [[ "$entry" = /* ]] || root_path_violation "Root PATH must use only absolute directories: $entry"
    case "$entry" in
      /bin|/sbin)
        canonical="/usr/${entry#/}"
        verify_privileged_install_path "$canonical" directory
        if [ -L "$entry" ]; then
          [ "$(trusted_root_readlink -f -- "$entry")" = "$canonical" ] ||
            root_path_violation "Unexpected root PATH symlink: $entry"
        else
          verify_privileged_install_path "$entry" directory
        fi
        ;;
      *) verify_privileged_install_path "$entry" directory ;;
    esac
    [[ "$remainder" = *:* ]] || break
    remainder="${remainder#*:}"
  done
}

# Checking a PATH directory alone is insufficient. A 0755 root directory
# could contain an attacker-writable curl/systemctl/tr file left by an earlier
# unsafe layout, or a symlink to an untrusted target. Bind each external
# command used by this installer to its verified real file before any normal
# root command executes. Only existing commands are checked at this point;
# verify again after APT provisions optional prerequisites.
verify_privileged_command_targets(){
  local command_name selected real type_name
  for command_name in \
    apt-get awk bash base64 cat chmod chown cmp cp curl cut date df dirname dpkg env \
    find flock getent git grep groupadd groupdel head hostname id install jq journalctl ln mkdir \
    mktemp mv od openssl readlink rm runuser sed sha256sum sleep snap sort stat \
    sync systemctl tail tar tee timeout tr uname useradd userdel usermod xz; do
    type_name="$(builtin type -t -- "$command_name" 2>/dev/null || true)"
    [[ "$type_name" != function && "$type_name" != alias ]] ||
      root_path_violation "Refusing shell override of root command: $command_name"
    selected="$(builtin type -P -- "$command_name" 2>/dev/null || true)"
    [ -n "$selected" ] || continue
    # PATH directory provenance was checked first; resolve any leaf symlink
    # (including the accepted /bin and /sbin usrmerge aliases) and then
    # validate every component and the actual executable inode.
    real="$(trusted_root_readlink -f -- "$selected")" ||
      root_path_violation "Cannot resolve selected root command $command_name: $selected"
    verify_privileged_install_path "$real" file
    [ -x "$real" ] ||
      root_path_violation "Selected root command is not executable: $real"
    # Prevent command lookup changing after verification. Neither PATH
    # assignment nor hash-table clearing is allowed in this installer.
    builtin hash -p "$real" "$command_name" ||
      root_path_violation "Cannot pin selected root command: $command_name"
  done
}

# A one-line bootstrap commonly pipes the script into Bash. stdin is not a
# TTY there, but stdout/stderr and /dev/tty still provide a real operator UI.
# In unattended CI, readable /dev/tty permissions alone must not prompt.
installer_has_interactive_tty(){
  [ -r /dev/tty ] || return 1
  { [ -t 0 ] || [ -t 1 ] || [ -t 2 ]; } || return 1
  ( : </dev/tty ) 2>/dev/null
}
need_root(){ [ "$EUID" -eq 0 ] || die "Run this installer as root (for example: sudo bash install.sh)."; }
UBUNTU_MIN_VERSION=22.04
DEBIAN_MIN_VERSION=11

version_ge(){ /usr/bin/dpkg --compare-versions "$1" ge "$2"; }

normalize_arch(){
  case "$1" in
    x86_64|amd64) printf 'amd64\n' ;;
    aarch64|arm64) printf 'arm64\n' ;;
    *) return 1 ;;
  esac
}

validate_platform(){
  local os_id="$1" os_version="$2" arch="$3"
  case "$arch" in
    amd64|arm64) ;;
    *) die "Unsupported architecture: $arch. Supported architectures: amd64/x86_64 and arm64/aarch64." ;;
  esac
  case "$os_id" in
    ubuntu)
      [ -x /usr/bin/dpkg ] || die "dpkg is required on supported Ubuntu systems."
      [ -n "$os_version" ] || die "Ubuntu version is unavailable."
      version_ge "$os_version" "$UBUNTU_MIN_VERSION" || die "Ubuntu $UBUNTU_MIN_VERSION or newer is required"
      ;;
    debian)
      [ -x /usr/bin/dpkg ] || die "dpkg is required on supported Debian systems."
      [ -n "$os_version" ] || die "Debian version is unavailable."
      version_ge "$os_version" "$DEBIAN_MIN_VERSION" || die "Debian $DEBIAN_MIN_VERSION or newer is required"
      ;;
    *) die "Unsupported OS: ${os_id:-unknown}. Supported systems: Ubuntu $UBUNTU_MIN_VERSION+ and Debian $DEBIAN_MIN_VERSION+." ;;
  esac
}

acquire_lifecycle_lock(){
  command -v flock >/dev/null 2>&1 || die "flock is required for privileged lifecycle serialization."
  [ ! -L "$LIFECYCLE_LOCK_DIR" ] || die "Refusing symlinked lifecycle lock directory: $LIFECYCLE_LOCK_DIR"
  install -d -o root -g root -m 0700 "$LIFECYCLE_LOCK_DIR"
  chown root:root "$LIFECYCLE_LOCK_DIR"; chmod 0700 "$LIFECYCLE_LOCK_DIR"
  [ "$(stat -c '%u:%g:%a' "$LIFECYCLE_LOCK_DIR" 2>/dev/null)" = "0:0:700" ] || die "Lifecycle lock directory ownership/mode is unsafe."
  [ ! -L "$LIFECYCLE_LOCK" ] || die "Refusing symlinked lifecycle lock: $LIFECYCLE_LOCK"
  ( umask 077; : >> "$LIFECYCLE_LOCK" ) || die "Could not create lifecycle lock."
  [ -f "$LIFECYCLE_LOCK" ] && [ ! -L "$LIFECYCLE_LOCK" ] || die "Lifecycle lock is not a regular file."
  chown root:root "$LIFECYCLE_LOCK"; chmod 0600 "$LIFECYCLE_LOCK"
  [ "$(stat -c '%u:%g:%a' "$LIFECYCLE_LOCK" 2>/dev/null)" = "0:0:600" ] || die "Lifecycle lock ownership/mode is unsafe."
  if [ "$(readlink /proc/$$/fd/9 2>/dev/null || true)" = "$LIFECYCLE_LOCK" ]; then
    flock -n 9 || die "Another AI Server Agent management operation is already active. Retry after it finishes."
    return 0
  fi
  exec 9>>"$LIFECYCLE_LOCK" || die "Could not open lifecycle lock."
  flock -n 9 || die "Another AI Server Agent management operation is already active. Retry after it finishes."
}

urlencode_ref(){
  local input="$1" output="" ch hex i
  LC_ALL=C
  for ((i=0; i<${#input}; i++)); do
    ch="${input:i:1}"
    case "$ch" in
      [a-zA-Z0-9.~_-]) output+="$ch" ;;
      *) printf -v hex '%%%02X' "'$ch"; output+="$hex" ;;
    esac
  done
  printf '%s' "$output"
}

resolve_source_ref(){
  local ref="$1" encoded json sha
  if [[ "$ref" =~ ^[0-9a-fA-F]{40}$ ]]; then printf '%s\n' "${ref,,}"; return 0; fi
  command -v curl >/dev/null || die "curl is required to resolve source ref '$ref'"
  encoded="$(urlencode_ref "$ref")"
  json="$(curl -fsSL -H 'Accept: application/vnd.github+json' -H 'X-GitHub-Api-Version: 2022-11-28' "https://api.github.com/repos/$REPO/commits/$encoded")" || die "Could not resolve GitHub source ref '$ref'"
  sha="$(printf '%s' "$json" | grep -oE '"sha"[[:space:]]*:[[:space:]]*"[0-9a-f]{40}"' | head -n1 | grep -oE '[0-9a-f]{40}' || true)"
  [[ "$sha" =~ ^[0-9a-f]{40}$ ]] || die "GitHub source ref '$ref' did not resolve to a commit SHA"
  printf '%s\n' "$sha"
}

json_string_value(){
  local key="$1"
  sed -n "s/.*\"$key\"[[:space:]]*:[[:space:]]*\"\([^\"]*\)\".*/\1/p" "$CONFIG_FILE" | head -n1
}

# Fail closed on PRE-EXISTING numeric ID aliases before account creation or
# writing Agent credentials/state. Bash account names are not Linux isolation:
# group IDs on the Executor credential/socket are the actual access boundary.
# The second invocation verifies freshly provisioned users before install -d.
verify_isolated_browser_account_ids(){
  local role role_uid role_gid role_group_gid browser_uid="" browser_gid="" browser_group_gid=""
  local group_record account_record account_name account_password account_uid account_gid account_info account_home account_shell
  if getent group "$BROWSER_USER" >/dev/null 2>&1; then
    group_record="$(getent group "$BROWSER_USER")" || die "Cannot resolve dedicated Browser group."
    [[ "$group_record" != *$'\n'* ]] || die "Ambiguous dedicated Browser group resolution."
    IFS=: read -r account_name account_password browser_group_gid account_info <<< "$group_record"
    [ "$account_name" = "$BROWSER_USER" ] && [[ "$browser_group_gid" =~ ^[0-9]+$ ]] &&
      [ "$browser_group_gid" -ne 0 ] || die "Invalid dedicated Browser group identity."
  fi
  if getent passwd "$BROWSER_USER" >/dev/null 2>&1; then
    account_record="$(getent passwd "$BROWSER_USER")" || die "Cannot resolve dedicated Browser account."
    [[ "$account_record" != *$'\n'* ]] || die "Ambiguous dedicated Browser account resolution."
    IFS=: read -r account_name account_password account_uid account_gid account_info account_home account_shell <<< "$account_record"
    [ "$account_name" = "$BROWSER_USER" ] && [[ "$account_uid" =~ ^[0-9]+$ ]] &&
      [[ "$account_gid" =~ ^[0-9]+$ ]] || die "Invalid dedicated Browser account identity."
    # Named passwd entries are authoritative even if libc/id resolves a
    # duplicate numeric UID back to another user. Reject protected aliases
    # by those raw numeric IDs BEFORE the secondary id consistency check.
    browser_uid="$account_uid"
    browser_gid="$account_gid"
    [ "$browser_uid" -ne 0 ] && [ "$browser_gid" -ne 0 ] ||
      die "Invalid or inconsistent Browser numeric UID/GID."
    [ "$account_home" = "$BROWSER_HOME" ] && [ "$account_shell" = /usr/sbin/nologin ] ||
      die "Existing Browser account HOME/shell differs from the dedicated service identity."
    [ -n "$browser_group_gid" ] && [ "$browser_gid" -eq "$browser_group_gid" ] ||
      die "Existing Browser account must use its own dedicated primary group."
  fi
  for role in "$AGENT_USER" "$WORKER_USER"; do
    role_uid=""
    role_gid=""
    role_group_gid=""
    if getent passwd "$role" >/dev/null 2>&1; then
      role_uid="$(id -u "$role")" || die "Peer account UID unavailable: $role"
      role_gid="$(id -g "$role")" || die "Peer account GID unavailable: $role"
    fi
    if getent group "$role" >/dev/null 2>&1; then
      group_record="$(getent group "$role")" || die "Peer group identity unavailable: $role"
      [[ "$group_record" != *$'\n'* ]] || die "Ambiguous peer group resolution: $role"
      IFS=: read -r account_name account_password role_group_gid account_info <<< "$group_record"
      [ "$account_name" = "$role" ] && [[ "$role_group_gid" =~ ^[0-9]+$ ]] ||
        die "Invalid peer group identity: $role"
    fi
    if [ -n "$browser_uid" ] && [ -n "$role_uid" ] && [ "$browser_uid" -eq "$role_uid" ]; then
      die "Browser UID aliases protected $role account; refusing existing identities without mutation."
    fi
    for protected_gid in "$role_gid" "$role_group_gid"; do
      [ -z "$protected_gid" ] && continue
      if { [ -n "$browser_gid" ] && [ "$browser_gid" -eq "$protected_gid" ]; } ||
         { [ -n "$browser_group_gid" ] && [ "$browser_group_gid" -eq "$protected_gid" ]; }; then
        die "Browser GID aliases protected $role account/group; refusing existing identities without mutation."
      fi
    done
  done
  if [ -n "$browser_uid" ]; then
    [ "$(id -u "$BROWSER_USER")" -eq "$browser_uid" ] &&
    [ "$(id -g "$BROWSER_USER")" -eq "$browser_gid" ] ||
      die "Invalid or inconsistent Browser numeric UID/GID."
    [ "$(id -G "$BROWSER_USER")" = "$browser_gid" ] ||
      die "Dedicated Browser account has unexpected supplementary groups."
  fi
}


# Root-mode platform probes must not bypass command-search preflight: their
# status formatter itself uses 'tr'. Unprivileged platform checks retain the
# existing compatibility contract without requiring root path validation.
if [ "$EUID" -eq 0 ]; then
  verify_privileged_search_path
  verify_privileged_command_targets
fi

if [ "${1:-}" = "--check-platform" ]; then
  [ "$#" -eq 4 ] || die "Usage: install.sh --check-platform OS_ID VERSION_ID ARCH"
  CHECK_ARCH="$(normalize_arch "$4")" || die "Unsupported architecture: $4. Supported architectures: amd64/x86_64 and arm64/aarch64."
  validate_platform "$2" "$3" "$CHECK_ARCH"
  log "Compatibility check passed: $2 $3, $CHECK_ARCH."
  exit 0
fi

case "${1:-}" in
  --check) CHECK_ONLY=1 ;;
  --resolve-ref) RESOLVE_REF_ONLY=1 ;;
esac
need_root
[ -r /etc/os-release ] || die "/etc/os-release not found"
# shellcheck disable=SC1091
. /etc/os-release
command -v systemctl >/dev/null || die "systemd/systemctl is required"
RAW_ARCH="$(uname -m)"
ARCH="$(normalize_arch "$RAW_ARCH")" || die "Unsupported architecture: $RAW_ARCH. Supported architectures: amd64/x86_64 and arm64/aarch64."
GOARCH="$ARCH"
validate_platform "${ID:-}" "${VERSION_ID:-}" "$ARCH"

if [ "$AGENT_VERSION" != "source" ] && [ -n "${AI_SERVER_AGENT_BINARY:-}" ]; then
  die "AI_SERVER_AGENT_BINARY is disabled for stable releases. Stable installs must use the release archive verified by SHA256SUMS."
fi
if [ "$RESOLVE_REF_ONLY" -eq 1 ]; then resolve_source_ref "$REF"; exit 0; fi
# Fail before the lock, packages, users, credentials, executable replacement
# or service changes. --check also provides a read-only operator preflight.
verify_privileged_install_targets
# Resolve existing NSS aliases through trusted commands BEFORE the lifecycle
# lock, apt update/install, account creation, credentials or service restart.
# A bad pre-existing Browser account must produce a truly read-only refusal.
verify_isolated_browser_account_ids
if [ "$CHECK_ONLY" -eq 1 ]; then log "Compatibility and privileged install-path checks passed: $PRETTY_NAME, $ARCH, systemd available."; exit 0; fi

# OPENAI_TUNNEL_LIFECYCLE_V1: preserve/verify optional managed Tunnel.
acquire_lifecycle_lock
if [ -e "$CONTROL_DIR/openai-tunnel-transaction" ] || [ -L "$CONTROL_DIR/openai-tunnel-transaction" ]; then
  die "Resolve the protected Tunnel transaction with the installed manager Repair before reinstall/update."
fi
if [ -s "$CONFIG_FILE" ]; then FRESH_INSTALL=0; fi

export DEBIAN_FRONTEND=noninteractive
log "Installing minimal setup utilities (ca-certificates, curl, git, jq, openssl, tar, xz-utils)..."
apt-get update -qq
apt-get install -y -qq ca-certificates curl git jq openssl tar xz-utils >/dev/null
# Packages may have introduced optional CLI utilities that were absent from
# the initial preflight. Validate their selected executables before use.
verify_privileged_search_path
verify_privileged_command_targets

# Environment purpose is descriptive task-routing guidance, not a tool set,
# permission tier, GitHub-auth installation or connection mode.
if [ "$FRESH_INSTALL" -eq 1 ]; then
  ENVIRONMENT_PROFILE="${AI_SERVER_AGENT_ENVIRONMENT_PROFILE:-development}"
  SERVER_LABEL="${AI_SERVER_AGENT_SERVER_LABEL:-}"
  if [ "$NONINTERACTIVE" != "1" ] && installer_has_interactive_tty && [ -z "${AI_SERVER_AGENT_ENVIRONMENT_PROFILE+x}" ]; then
    while true; do
      printf '\nSERVER PURPOSE\n' >/dev/tty
      printf '  All purposes keep the same authorized tools.\n' >/dev/tty
      printf '  1) Development - code, builds and debugging\n' >/dev/tty
      printf '  2) Validation  - testing and acceptance\n' >/dev/tty
      printf '  3) Production  - live services; ask before changes\n' >/dev/tty
      printf '     Advisory only: consent is not enforced by the profile.\n' >/dev/tty
      printf '  b) Cancel installation\n' >/dev/tty
      if ! IFS= read -r -p 'Choose [1]: ' profile_choice </dev/tty; then
        die 'Purpose selection interrupted. No Agent service setup was started; minimal prerequisite packages may have been installed.'
      fi
      case "${profile_choice:-1}" in
        1) ENVIRONMENT_PROFILE=development; break ;;
        2) ENVIRONMENT_PROFILE=validation; break ;;
        3) ENVIRONMENT_PROFILE=production; break ;;
        b|B) warn 'Installation cancelled before Agent service setup. Minimal prerequisite packages may have been installed.'; exit 20 ;;
        *) printf 'WARNING: Choose 1, 2, 3, or b to cancel.\n' >/dev/tty ;;
      esac
    done
  fi
else
  if [ -n "${AI_SERVER_AGENT_ENVIRONMENT_PROFILE+x}" ] || [ -n "${AI_SERVER_AGENT_SERVER_LABEL+x}" ]; then
    warn "Environment purpose options are first-install inputs only. Existing values are preserved; use ai-server-agent-manage profile-set/profile-label to change them."
  fi
  ENVIRONMENT_PROFILE="$(jq -er '.environment_profile // "development" | strings' "$CONFIG_FILE")" || die "Existing environment_profile is not a string."
  SERVER_LABEL="$(jq -er '.server_label // "" | strings' "$CONFIG_FILE")" || die "Existing server_label is not a string."
fi
case "$ENVIRONMENT_PROFILE" in
  development|validation|production) ;;
  *) die "AI_SERVER_AGENT_ENVIRONMENT_PROFILE must be development, validation or production." ;;
esac

# An instance has one non-secret identity for its entire state-preserving lifecycle.
# A legacy installation migrates once; an already issued ID must never change
# implicitly during update/repair/reinstall or due to host/network changes.
if [ "$FRESH_INSTALL" -eq 0 ]; then
  jq -e 'type == "object"' "$CONFIG_FILE" >/dev/null || die "Existing Agent config is invalid. Refusing implicit identity replacement."
  if jq -e 'has("instance_id")' "$CONFIG_FILE" >/dev/null; then
    INSTANCE_ID="$(jq -er '.instance_id | select(type == "string")' "$CONFIG_FILE")" || die "Existing instance_id must be a string. Refusing implicit identity replacement."
    [[ "$INSTANCE_ID" =~ ^asa_[0-9a-f]{32}$ ]] || die "Existing instance_id is invalid. Refusing implicit identity replacement."
  fi
fi
if [ -z "$INSTANCE_ID" ]; then
  INSTANCE_ID="asa_$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')"
fi
[[ "$INSTANCE_ID" =~ ^asa_[0-9a-f]{32}$ ]] || die "Could not generate a valid random instance_id."

# Preserve an existing connection unless explicit environment variables override it.
if [ "$FRESH_INSTALL" -eq 0 ]; then
  PREVIOUS_CREDENTIAL_STORE="$(json_string_value credential_store_file)"
  existing_listen="$(json_string_value listen_address)"
  if [ "$(jq -r '.active_provider // empty' "$MANAGED_STATE" 2>/dev/null || true)" = openai-tunnel ]; then
    if [[ "$existing_listen" != 127.0.0.1:* ]] || [ -n "$(json_string_value tls_cert_file)" ] ||
       [ "${AI_SERVER_AGENT_BIND_MODE:-local}" != local ] ||
       [ "${AI_SERVER_AGENT_PORT:-${existing_listen##*:}}" != "${existing_listen##*:}" ] ||
       [ -n "${AI_SERVER_AGENT_TLS_CERT_FILE:-}" ] || [ -n "${AI_SERVER_AGENT_TLS_KEY_FILE:-}" ]; then
      die "A managed OpenAI Tunnel is selected. Use the installed connection manager to change its listener/topology before reinstalling."
    fi
  fi
  if [ -z "${AI_SERVER_AGENT_BIND_MODE+x}" ]; then case "$existing_listen" in 0.0.0.0:*) MODE=public ;; *) MODE=local ;; esac; fi
  if [ -z "${AI_SERVER_AGENT_PORT+x}" ]; then existing_port="${existing_listen##*:}"; [[ "$existing_port" =~ ^[0-9]+$ ]] && PORT="$existing_port"; fi
  [ -n "${AI_SERVER_AGENT_TLS_CERT_FILE+x}" ] || TLS_CERT_FILE="$(json_string_value tls_cert_file)"
  [ -n "${AI_SERVER_AGENT_TLS_KEY_FILE+x}" ] || TLS_KEY_FILE="$(json_string_value tls_key_file)"
fi

case "$MODE" in local|public) ;; *) die "Bind mode must be local or public" ;; esac
[[ "$PORT" =~ ^[0-9]+$ ]] && [ "$PORT" -ge 1024 ] && [ "$PORT" -le 65535 ] || die "Port must be an integer between 1024 and 65535"
if [ -n "$TLS_CERT_FILE" ] || [ -n "$TLS_KEY_FILE" ]; then
  [ -n "$TLS_CERT_FILE" ] && [ -n "$TLS_KEY_FILE" ] || die "TLS certificate and private key must be configured together"
  [[ "$TLS_CERT_FILE" = /* ]] && [[ "$TLS_KEY_FILE" = /* ]] || die "TLS certificate and private key paths must be absolute"
  [ -r "$TLS_CERT_FILE" ] || die "TLS certificate is not readable: $TLS_CERT_FILE"
  [ -r "$TLS_KEY_FILE" ] || die "TLS private key is not readable: $TLS_KEY_FILE"
fi
if [ "$MODE" = "public" ] && { [ -z "$TLS_CERT_FILE" ] || [ -z "$TLS_KEY_FILE" ]; }; then
  # Fresh interactive installs intentionally bootstrap local first; the wizard configures public TLS afterward.
  if [ "$FRESH_INSTALL" -eq 1 ] && [ "$NONINTERACTIVE" != "1" ] && [ -z "${AI_SERVER_AGENT_BIND_MODE+x}" ]; then
    MODE=local; TLS_CERT_FILE=""; TLS_KEY_FILE=""
  else
    die "Public mode requires native TLS. Use the guided Cloudflare setup or set both TLS file paths."
  fi
fi

if ! getent group "$AGENT_USER" >/dev/null 2>&1; then groupadd --system "$AGENT_USER"; fi
if ! getent group "$WORKER_USER" >/dev/null 2>&1; then groupadd --system "$WORKER_USER"; fi
if ! getent group "$BROWSER_USER" >/dev/null 2>&1; then groupadd --system "$BROWSER_USER"; fi
if ! id "$AGENT_USER" >/dev/null 2>&1; then useradd --system --gid "$AGENT_USER" --home "$STATE_DIR" --shell /usr/sbin/nologin "$AGENT_USER"; fi
if ! id "$WORKER_USER" >/dev/null 2>&1; then useradd --system --gid "$WORKER_USER" --home-dir "$WORKER_HOME" --shell /bin/bash "$WORKER_USER"; fi
if ! id "$BROWSER_USER" >/dev/null 2>&1; then useradd --system --gid "$BROWSER_USER" --home-dir "$BROWSER_HOME" --shell /usr/sbin/nologin "$BROWSER_USER"; fi
verify_isolated_browser_account_ids

install -d -m 0750 -o root -g "$AGENT_USER" "$CONFIG_DIR"
install -d -m 0700 -o root -g root "$CONTROL_DIR"
[ ! -L "$STATE_DIR" ] || die "Refusing a symlinked state directory: $STATE_DIR"
install -d -m 0711 -o root -g root "$STATE_DIR"
install -d -m 2750 -o root -g "$AGENT_USER" "$LOG_DIR"
install -d -m 0750 -o "$WORKER_USER" -g "$WORKER_USER" "$WORKSPACE_DIR"
[ ! -L "$WORKER_HOME" ] || die "Refusing symlinked worker HOME."
[ ! -e "$WORKER_HOME" ] || [ -d "$WORKER_HOME" ] || die "Worker HOME must be a directory."
install -d -m 0700 -o "$WORKER_USER" -g "$WORKER_USER" "$WORKER_HOME"
[ ! -L "$BROWSER_HOME" ] || die "Refusing symlinked isolated Browser HOME."
[ ! -e "$BROWSER_HOME" ] || [ -d "$BROWSER_HOME" ] || die "Isolated Browser HOME must be a directory."
[ "$(id -u "$BROWSER_USER")" != "$(id -u "$WORKER_USER")" ] || die "Browser identity must differ from worker."
[ "$(id -g "$BROWSER_USER")" != "$(id -g "$WORKER_USER")" ] || die "Browser group must differ from worker."
browser_passwd="$(getent passwd "$BROWSER_USER")" || die "Browser account lookup failed."
IFS=: read -r _ _ _ _ _ browser_login_home browser_shell <<< "$browser_passwd"
[ "$browser_login_home" = "$BROWSER_HOME" ] && [ "$browser_shell" = /usr/sbin/nologin ] ||
  die "Existing Browser account HOME/shell differs from the dedicated service identity."
browser_identity="$(id -u "$BROWSER_USER"):$(id -g "$BROWSER_USER")"
[ "$(id -G "$BROWSER_USER")" = "$(id -g "$BROWSER_USER")" ] ||
  die "Dedicated Browser account has unexpected supplementary groups."
if [ -d "$BROWSER_HOME" ]; then
  [ "$(stat -c '%u:%g:%a' "$BROWSER_HOME")" = "$browser_identity:700" ] ||
    die "Existing Browser HOME identity/mode is unsafe."
fi
install -d -m 0700 -o "$BROWSER_USER" -g "$BROWSER_USER" "$BROWSER_HOME"
# Existing installs may still record WorkspaceDir as the account's login
# home. Change only that known legacy value; never move/delete project data.
# An active job can make shadow-utils usermod return E_USER_BUSY (8). The
# managed session HOME is independently pinned to the private worker-home,
# so defer ONLY this optional passwd metadata migration in that exact case.
# Do not kill existing worker jobs or silently ignore other usermod errors.
migrate_existing_worker_login_home() {
  local account="$1" legacy_home="$2" new_home="$3"
  local before after expected_home rc=0 index owner
  local -a initial_parts final_parts
  # Capture the complete resolved account *after* provisioning the private
  # worker HOME. A HOME-only check could accidentally accept UID/GID drift.
  before="$(getent passwd "$account")" || { die "Could not resolve $account before HOME migration"; return 86; }
  if [[ -z "$before" || "$before" == *$'\n'* ]]; then
    die "Ambiguous $account passwd entry before HOME migration"; return 86
  fi
  IFS=: read -r -a initial_parts <<< "$before"
  if [[ "${#initial_parts[@]}" -ne 7 || "${initial_parts[0]}" != "$account" ||
        ! "${initial_parts[2]}" =~ ^[0-9]+$ || ! "${initial_parts[3]}" =~ ^[0-9]+$ ||
        "${initial_parts[2]}" == 0 || "${initial_parts[3]}" == 0 ||
        "${initial_parts[5]}" != /* ]]; then
    die "Malformed or unsafe $account identity before HOME migration"; return 86
  fi
  expected_home="${initial_parts[5]}"
  if [[ "$expected_home" == "$legacy_home" ]]; then
    if usermod --home "$new_home" "$account"; then
      expected_home="$new_home"
    else
      rc=$?
      if [[ "$rc" != 8 ]]; then
        die "Could not migrate $account login HOME (usermod exit $rc)"; return 86
      fi
    fi
  fi
  after="$(getent passwd "$account")" || { die "Could not resolve $account after HOME migration"; return 86; }
  if [[ -z "$after" || "$after" == *$'\n'* ]]; then
    die "Ambiguous $account passwd entry after HOME migration"; return 86
  fi
  IFS=: read -r -a final_parts <<< "$after"
  if [[ "${#final_parts[@]}" -ne 7 ]]; then
    die "Malformed $account passwd entry after HOME migration"; return 86
  fi
  # Only the HOME field may change. Even a successful usermod must not hide
  # a changed UID, GID, username, shell or other account security metadata.
  for index in 0 1 2 3 4 6; do
    if [[ "${final_parts[index]}" != "${initial_parts[index]}" ]]; then
      die "Worker account identity changed during HOME migration"; return 86
    fi
  done
  if [[ "${final_parts[5]}" != "$expected_home" ]]; then
    die "Worker account HOME changed unexpectedly during migration"; return 86
  fi
  if [[ ! -d "$new_home" || -L "$new_home" ]]; then
    die "Worker private HOME is not a trusted directory"; return 86
  fi
  owner="$(stat -c '%u:%g:%a' -- "$new_home")" || { die "Could not inspect worker private HOME"; return 86; }
  if [[ "$owner" != "${initial_parts[2]}:${initial_parts[3]}:700" ]]; then
    die "Worker private HOME ownership or mode disagrees with account identity"; return 86
  fi
  if [[ "$rc" == 8 ]]; then
    warn "Deferring legacy $account login HOME migration: active worker processes prevented usermod. Existing jobs and workspace are preserved; managed sessions use $new_home. Retry an installer repair when worker processes are idle."
  fi
}
migrate_existing_worker_login_home "$WORKER_USER" "$WORKSPACE_DIR" "$WORKER_HOME"
secure_state_container(){
  local path="$1"
  if [ -L "$path" ]; then
    warn "Removing unsafe legacy state-container symlink without following it: $path"
    rm -f -- "$path"
  fi
  if [ -e "$path" ] && [ ! -d "$path" ]; then
    die "State container is not a real directory: $path"
  fi
  install -d -m 0711 -o root -g root "$path"
}
secure_state_container "$STATE_DIR/runtime"
secure_state_container "$STATE_DIR/jobs"
if [ -L "$STATE_DIR/runtime/browser" ]; then
  warn "Removing unsafe legacy browser-data symlink without following it: $STATE_DIR/runtime/browser"
  rm -f -- "$STATE_DIR/runtime/browser"
fi
if [ -e "$STATE_DIR/runtime/browser" ] && [ ! -d "$STATE_DIR/runtime/browser" ]; then
  die "Browser runtime-data path is not a real directory: $STATE_DIR/runtime/browser"
fi
if [ -d "$STATE_DIR/runtime/browser" ]; then
  # Older Browser setup revisions created this parent as aiworker:aiworker
  # 0750. Current Agent readiness inspection runs as aiagent and must be able
  # to traverse the root-owned container while the profile/tmp children stay
  # worker-private. Reconcile only the exact Agent-owned parent; install -d
  # preserves its existing children and Browser profile data.
  install -d -m 0755 -o root -g root "$STATE_DIR/runtime/browser"
fi
# A root-controlled Browser parent prevents the isolated UID from replacing
# its 0700 scratch root. Never reuse the worker's tmp or persistent profile.
install -d -m 0755 -o root -g root "$STATE_DIR/runtime/browser"
browser_private="$STATE_DIR/runtime/browser/isolated"
[ ! -L "$browser_private" ] || die "Isolated Browser state must not be a symlink."
[ ! -e "$browser_private" ] || [ -d "$browser_private" ] || die "Isolated Browser state must be a real directory."
if [ -d "$browser_private" ]; then
  [ "$(stat -c '%u:%g:%a' "$browser_private")" = "$browser_identity:700" ] ||
    die "Existing isolated Browser state identity/mode is unsafe."
fi
install -d -m 0700 -o "$BROWSER_USER" -g "$BROWSER_USER" "$browser_private"
# Per-session mapped host UIDs require a root-owned searchable parent.
# Do not change the legacy isolated directory: its original 0700 identity
# remains intact for a separately authorized installed-build rollback.
browser_sessions="$STATE_DIR/runtime/browser/isolated-sessions"
[ ! -L "$browser_sessions" ] || die "Isolated Browser session root must not be a symlink."
[ ! -e "$browser_sessions" ] || [ -d "$browser_sessions" ] || die "Isolated Browser session root must be a directory."
if [ -d "$browser_sessions" ]; then
  [ "$(stat -c '%u:%g:%a' "$browser_sessions")" = "0:0:711" ] ||
    die "Existing isolated Browser session root identity/mode is unsafe."
fi
install -d -m 0711 -o root -g root "$browser_sessions"
# Existing job outputs from the older worker-owned container are never trusted
# as symlinks after migration.
find "$STATE_DIR/jobs" -mindepth 1 -maxdepth 1 -type l -delete
install -d -m 0755 -o root -g root "$LIB_DIR"
# Recheck the now-created library directory and all helper destinations
# before any overwrite. Trusted ancestors are not unprivileged-replaceable.
verify_privileged_install_targets

random_hex(){ od -An -N32 -tx1 /dev/urandom | tr -d ' \n'; printf '\n'; }
token_verifier(){ printf '%s' "$1" | sha256sum | awk '{print $1}'; }
verify_mcp_token_local(){
  local token="$1" scheme=http url code response
  [ -n "$TLS_CERT_FILE" ] && scheme=https
  url="$scheme://127.0.0.1:$PORT/agent-environment.json"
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

rollback_legacy_mcp_migration(){
  local reason="$1" config_restore rollback_ok=1
  [ "$MCP_CREDENTIAL_ORIGIN" = legacy ] && [ -n "$PREVIOUS_CONFIG_BACKUP" ] || return 1
  config_restore="$(mktemp "$CONFIG_DIR/.config.restore.XXXXXX")"
  cp -a "$PREVIOUS_CONFIG_BACKUP" "$config_restore"
  chown root:"$AGENT_USER" "$config_restore"; chmod 0640 "$config_restore"
  mv -f "$config_restore" "$CONFIG_FILE"
  [ "$MCP_STORE_CREATED" -eq 0 ] || rm -f -- "$MCP_CREDENTIAL_STORE"
  if [ "$PREVIOUS_INSTALL_STATE_PRESENT" -eq 1 ] && [ -n "$PREVIOUS_INSTALL_STATE_BACKUP" ]; then
    cp -a "$PREVIOUS_INSTALL_STATE_BACKUP" "$INSTALL_STATE"
    rm -f -- "$PREVIOUS_INSTALL_STATE_BACKUP"
    PREVIOUS_INSTALL_STATE_BACKUP=""
  elif [ "$PREVIOUS_INSTALL_STATE_PRESENT" -eq 0 ]; then
    rm -f -- "$INSTALL_STATE"
  fi
  if ! systemctl restart ai-server-agent-executor.service ai-server-agent.service; then
    rollback_ok=0
  else
    sleep 1
    systemctl is-active --quiet ai-server-agent-executor.service || rollback_ok=0
    systemctl is-active --quiet ai-server-agent.service || rollback_ok=0
    if [ "$rollback_ok" -eq 1 ]; then
      if [ "$SCHEME" = https ]; then curl -kfsS "https://127.0.0.1:$PORT/healthz" >/dev/null || rollback_ok=0
      else curl -fsS "http://127.0.0.1:$PORT/healthz" >/dev/null || rollback_ok=0
      fi
    fi
  fi
  rm -f -- "$PREVIOUS_CONFIG_BACKUP"
  PREVIOUS_CONFIG_BACKUP=""
  if [ "$rollback_ok" -eq 1 ]; then
    die "Named-credential migration failed ($reason); the previous legacy bearer configuration was restored and verified, and its plaintext token was preserved for recovery."
  fi
  die "Named-credential migration failed ($reason); the previous config was restored on disk but service recovery could not be verified. The legacy plaintext token was preserved for manual recovery."
}
if [ ! -s "$CONFIG_DIR/executor.token" ]; then random_hex > "$CONFIG_DIR/executor.token"; fi
chown root:"$AGENT_USER" "$CONFIG_DIR/executor.token"
chmod 0640 "$CONFIG_DIR/executor.token"

[ ! -L "$AUDIT_FINGERPRINT_KEY" ] || die "Refusing symlinked audit fingerprint key: $AUDIT_FINGERPRINT_KEY"
if [ ! -e "$AUDIT_FINGERPRINT_KEY" ]; then
  audit_key_tmp="$(mktemp "$CONFIG_DIR/.audit-fingerprint-key.XXXXXX")"
  printf 'v1:%s\n' "$(random_hex)" > "$audit_key_tmp"
  chown root:root "$audit_key_tmp"; chmod 0600 "$audit_key_tmp"
  mv -f "$audit_key_tmp" "$AUDIT_FINGERPRINT_KEY"
fi
[ -f "$AUDIT_FINGERPRINT_KEY" ] && [ ! -L "$AUDIT_FINGERPRINT_KEY" ] || die "Audit fingerprint key is not a regular file."
chown root:root "$AUDIT_FINGERPRINT_KEY"; chmod 0600 "$AUDIT_FINGERPRINT_KEY"
[ "$(stat -c '%u:%g:%a' "$AUDIT_FINGERPRINT_KEY" 2>/dev/null)" = "0:0:600" ] || die "Audit fingerprint key ownership/mode is unsafe."
grep -Eq '^v1:[0-9a-f]{64}$' "$AUDIT_FINGERPRINT_KEY" || die "Audit fingerprint key format is invalid."

# An installed updater/uninstaller can be invoked directly, without the
# checked manager. Emit its preflight into the installed file itself: do not
# source a mutable sidecar or select any root command before validation.
# Source-tree helpers remain unchanged for existing development/test flows.
install_privileged_lifecycle_helper(){
  local root="$1" helper="$2" target staged validators
  target="$LIB_DIR/$helper"
  validators="$(declare -f root_path_violation verify_privileged_install_path \
    trusted_root_readlink verify_privileged_search_path verify_privileged_command_targets)" ||
    die "Missing privileged lifecycle trust predicates for $helper"
  staged="$(mktemp "$LIB_DIR/.${helper}.XXXXXXXX")" ||
    die "Could not stage privileged lifecycle helper: $helper"
  if ! {
    printf '#!/bin/bash -p\nset -Eeuo pipefail\n'
    printf '%s\n' "$validators"
    printf 'privileged_helper_entrypoint=%q\n' "$target"
    if [ "$helper" = ensure-lifecycle-lock.sh ]; then
      # systemd calls this installed helper as aiagent before Agent ExecStart,
      # and as root before Executor ExecStart. The unprivileged mode is
      # read-only; it must never create a lock or elevate privileges.
      printf 'startup_agent_binary=%q\n' "$INSTALL_BIN"
      cat <<'EOF_INSTALLED_SYSTEMD_BINARY_CHECK'
if [ "$#" -eq 1 ] && [ "$1" = --verify-agent-binary ]; then
  verify_privileged_install_path "$privileged_helper_entrypoint" file
  verify_privileged_install_path "$startup_agent_binary" file
  [ -f "$startup_agent_binary" ] && [ -x "$startup_agent_binary" ] ||
    root_path_violation "Systemd Agent binary is not an executable regular file: $startup_agent_binary"
  exit 0
fi
[ "$#" -eq 0 ] || root_path_violation 'Invalid systemd startup helper argument.'
EOF_INSTALLED_SYSTEMD_BINARY_CHECK
    fi
    cat <<'EOF_INSTALLED_LIFECYCLE_PREFLIGHT'
[ "$EUID" -eq 0 ] || { builtin printf 'Run as root\n' >&2; exit 1; }
# Preserve supported operator environment/FDs but never let unsafe inherited
# Bash state reach an early PATH-selected root-owned Bash command shim.
[ -r /proc/self/environ ] || { builtin printf 'Cannot inspect privileged process environment\n' >&2; exit 1; }
clean_env=()
while IFS= read -r -d '' env_entry; do
  env_name="${env_entry%%=*}"
  case "$env_name" in
    BASH_ENV|ENV|SHELLOPTS|BASHOPTS|CDPATH|GLOBIGNORE|IFS|BASH_FUNC_*)
      clean_env+=(-u "$env_name") ;;
  esac
done < /proc/self/environ
if (( ${#clean_env[@]} > 0 )); then
  [ -f /usr/bin/env ] && [ -x /usr/bin/env ] &&
    [ -f /bin/bash ] && [ -x /bin/bash ] || {
      builtin printf 'Trusted privileged environment bootstrap is unavailable\n' >&2
      exit 1
    }
  exec /usr/bin/env "${clean_env[@]}" /bin/bash -p "$privileged_helper_entrypoint" "$@"
fi
verify_privileged_install_path "$privileged_helper_entrypoint" file
verify_privileged_search_path
verify_privileged_command_targets
# Only the guarded installed helper may now invoke its original implementation.
EOF_INSTALLED_LIFECYCLE_PREFLIGHT
    if [ "$helper" = update.sh ]; then
      # The direct updater executes the active Agent by absolute pathname for
      # credential compatibility. PATH command validation cannot protect it.
      # An absent binary is recoverable when no active config needs validation.
      printf 'verify_privileged_install_path %q file\n' "$INSTALL_BIN"
      printf '[ ! -e %q ] || [ -x %q ] || root_path_violation %q\n' \
        "$INSTALL_BIN" "$INSTALL_BIN" "Installed Agent binary is not executable: $INSTALL_BIN"
      printf 'verify_privileged_install_path %q file\n' "$MANAGE_BIN"
      printf 'verify_privileged_install_path %q directory\n' "$LIB_DIR"
      printf 'verify_privileged_install_path %q file\n' "$LIB_DIR/manage.sh"
      printf 'verify_privileged_install_path %q file\n' "$LIB_DIR/tunnel.sh"
    elif [ "$helper" = ensure-lifecycle-lock.sh ]; then
      # Root Executor startup must verify the active binary before the lock
      # helper performs any filesystem mutation.
      printf 'verify_privileged_install_path %q file\n' "$INSTALL_BIN"
      printf '[ -f %q ] && [ -x %q ] || root_path_violation %q\n' \
        "$INSTALL_BIN" "$INSTALL_BIN" "Systemd Agent binary is not an executable regular file: $INSTALL_BIN"
    fi
    cat -- "$root/$helper"
  } > "$staged"; then
    rm -f -- "$staged"
    die "Could not build privileged lifecycle helper: $helper"
  fi
  if ! install -o root -g root -m 0755 "$staged" "$target"; then
    rm -f -- "$staged"
    die "Could not install privileged lifecycle helper: $helper"
  fi
  rm -f -- "$staged"
}

# INSTALLED_PRIVILEGED_LIFECYCLE_TRUST_V1: guarded installed helpers and both systemd startup paths.
install_helpers(){
  local root="$1"
  [ -f "$root/manage.sh" ] && [ -f "$root/tunnel.sh" ] && [ -f "$root/update.sh" ] && [ -f "$root/uninstall.sh" ] && [ -f "$root/ensure-lifecycle-lock.sh" ] || die "release/source payload is missing management helpers"
  install -o root -g root -m 0700 "$root/manage.sh" "$LIB_DIR/manage.sh"
  install -o root -g root -m 0700 "$root/tunnel.sh" "$LIB_DIR/tunnel.sh"
  install_privileged_lifecycle_helper "$root" update.sh
  install_privileged_lifecycle_helper "$root" uninstall.sh
  install_privileged_lifecycle_helper "$root" ensure-lifecycle-lock.sh
  # Emit the same validated root path/command predicates already used by
  # installation. The standalone installed wrapper must not source an
  # unverified helper or run a PATH-resolved command before its own preflight.
  {
    printf '#!/bin/bash -p\nset -Eeuo pipefail\n'
    declare -f root_path_violation verify_privileged_install_path \
      trusted_root_readlink verify_privileged_search_path verify_privileged_command_targets
    cat <<'EOF_MANAGE_WRAPPER'
[ "$EUID" -eq 0 ] || { printf 'Run as root\n' >&2; exit 1; }
# Bash -p ignores initial hooks but can pass raw BASH_FUNC_*/BASH_ENV to
# ordinary child Bash scripts. Before ANY external command (even a trusted
# root-owned PATH shim), use Bash builtins to inspect the inherited environment
# and re-execute this fixed installed entrypoint with unsafe Bash state removed.
[ -r /proc/self/environ ] || { printf 'Cannot inspect privileged process environment\n' >&2; exit 1; }
clean_env=()
while IFS= read -r -d '' env_entry; do
  env_name="${env_entry%%=*}"
  case "$env_name" in
    BASH_ENV|ENV|SHELLOPTS|BASHOPTS|CDPATH|GLOBIGNORE|IFS|BASH_FUNC_*)
      clean_env+=(-u "$env_name") ;;
  esac
done < /proc/self/environ
if (( ${#clean_env[@]} > 0 )); then
  # The OS-owned fixed env and privileged Bash executables are the same
  # system trust roots as the wrapper's shebang; validate their full paths
  # during normal preflight after the environment has been cleaned.
  [ -f /usr/bin/env ] && [ -x /usr/bin/env ] &&
    [ -f /bin/bash ] && [ -x /bin/bash ] || {
      printf 'Trusted privileged environment bootstrap is unavailable\n' >&2
      exit 1
    }
  exec /usr/bin/env "${clean_env[@]}" /bin/bash -p /usr/local/sbin/ai-server-agent-manage "$@"
fi
verify_privileged_search_path
verify_privileged_command_targets
# Installation-time validation is not sufficient after filesystem drift.
# Check the installed manager and its privileged children before creating a
# lifecycle lock or executing any of those installed helpers.
MANAGE_IMPL=/usr/local/lib/ai-server-agent/manage.sh
verify_privileged_install_path /usr/local/sbin/ai-server-agent-manage file
verify_privileged_install_path /usr/local/lib/ai-server-agent directory
verify_privileged_install_path /usr/local/bin/ai-server-agent file
for helper in manage.sh tunnel.sh update.sh uninstall.sh ensure-lifecycle-lock.sh; do
  verify_privileged_install_path "/usr/local/lib/ai-server-agent/$helper" file
done
LOCK_DIR=/run/lock/ai-server-agent
LOCK_FILE="$LOCK_DIR/management.lock"
command -v flock >/dev/null 2>&1 || { echo "flock is required for privileged lifecycle serialization" >&2; exit 1; }
[ ! -L "$LOCK_DIR" ] || { echo "Refusing symlinked lifecycle lock directory: $LOCK_DIR" >&2; exit 1; }
install -d -o root -g root -m 0700 "$LOCK_DIR"
chown root:root "$LOCK_DIR"; chmod 0700 "$LOCK_DIR"
[ "$(stat -c '%u:%g:%a' "$LOCK_DIR" 2>/dev/null)" = "0:0:700" ] || { echo "Lifecycle lock directory ownership/mode is unsafe" >&2; exit 1; }
[ ! -L "$LOCK_FILE" ] || { echo "Refusing symlinked lifecycle lock: $LOCK_FILE" >&2; exit 1; }
( umask 077; : >> "$LOCK_FILE" )
[ -f "$LOCK_FILE" ] && [ ! -L "$LOCK_FILE" ] || { echo "Lifecycle lock is not a regular file" >&2; exit 1; }
chown root:root "$LOCK_FILE"; chmod 0600 "$LOCK_FILE"
[ "$(stat -c '%u:%g:%a' "$LOCK_FILE" 2>/dev/null)" = "0:0:600" ] || { echo "Lifecycle lock ownership/mode is unsafe" >&2; exit 1; }
if [ "$(readlink /proc/$$/fd/9 2>/dev/null || true)" = "$LOCK_FILE" ]; then
  flock -n 9 || { echo "Another AI Server Agent management operation is already active. Retry after it finishes." >&2; exit 1; }
else
  exec 9>>"$LOCK_FILE"
  flock -n 9 || { echo "Another AI Server Agent management operation is already active. Retry after it finishes." >&2; exit 1; }
fi
[ -f "$MANAGE_IMPL" ] && [ -x "$MANAGE_IMPL" ] || { echo "Management implementation is missing: $MANAGE_IMPL" >&2; exit 1; }
# The entire wrapper, including its trusted-command and lifecycle-lock
# setup, now runs after the early environment scrub. Never reintroduce an
# unsanitized handoff or a PATH-selected interpreter here.
exec /bin/bash -p "$MANAGE_IMPL" "$@"
EOF_MANAGE_WRAPPER
  } > "$MANAGE_BIN"
  chown root:root "$MANAGE_BIN"; chmod 0755 "$MANAGE_BIN"
}

build_from_source(){ (
  set -Eeuo pipefail
  local tmp go_url go_sha
  tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
  log "Building a self-contained binary from immutable commit '$RESOLVED_SOURCE_REF' using a temporary Go toolchain..."
  curl -fsSL -H 'Accept: application/vnd.github+json' -H 'X-GitHub-Api-Version: 2022-11-28' "https://api.github.com/repos/$REPO/tarball/$RESOLVED_SOURCE_REF" -o "$tmp/src.tgz"
  mkdir "$tmp/src"; tar -xzf "$tmp/src.tgz" -C "$tmp/src" --strip-components=1
  case "$GOARCH" in amd64) go_sha="5c2c3b16caefa1d968a94c1daca04a7ca301a496d9b086e17ad77bb81393f053" ;; arm64) go_sha="fe4789e92b1f33358680864bbe8704289e7bb5fc207d80623c308935bd696d49" ;; esac
  go_url="https://go.dev/dl/go${GO_VERSION}.linux-${GOARCH}.tar.gz"
  curl -fsSL "$go_url" -o "$tmp/go.tgz"
  printf '%s  %s\n' "$go_sha" "$tmp/go.tgz" | sha256sum -c - >/dev/null
  mkdir "$tmp/go"; tar -xzf "$tmp/go.tgz" -C "$tmp/go" --strip-components=1
  # The immutable GitHub source archive contains no .git, so automatic Go VCS
  # metadata cannot identify this source installation. Stamp the resolved SHA.
  # Source installation builds an immutable commit; it is not a CI runner.
  # Executing the full test suite as installer root inside a root-private
  # source staging directory breaks worker-user filesystem tests and needlessly
  # adds host privileges to test fixtures. CI owns the package test suite.
  (cd "$tmp/src" && CGO_ENABLED=0 GOOS=linux GOARCH="$GOARCH" "$tmp/go/bin/go" build -trimpath -ldflags="-s -w -X github.com/ach1992/ai-server-agent/internal/mcp.buildRevision=$RESOLVED_SOURCE_REF" -o "$tmp/ai-server-agent" ./cmd/ai-server-agent)
  verify_existing_runtime_compatibility "$tmp/ai-server-agent"
  verify_existing_job_storage_compatibility "$tmp/ai-server-agent"
  install -m 0755 "$tmp/ai-server-agent" "$INSTALL_BIN"
  install_helpers "$tmp/src"
); }

download_release(){ (
  set -Eeuo pipefail
  local tmp url asset bin payload_root
  tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
  asset="ai-server-agent_${AGENT_VERSION#v}_linux_${ARCH}.tar.gz"
  url="https://github.com/$REPO/releases/download/$AGENT_VERSION"
  log "Downloading release $AGENT_VERSION ($ARCH)..."
  curl -fsSL "$url/$asset" -o "$tmp/$asset"
  curl -fsSL "$url/SHA256SUMS" -o "$tmp/SHA256SUMS"
  (cd "$tmp" && grep "  $asset$" SHA256SUMS | sha256sum -c -)
  tar -xzf "$tmp/$asset" -C "$tmp"
  bin="$(find "$tmp" -type f -name ai-server-agent -print -quit)"
  [ -n "$bin" ] || die "release archive does not contain ai-server-agent"
  payload_root="$(dirname "$bin")"
  verify_existing_runtime_compatibility "$bin"
  verify_existing_job_storage_compatibility "$bin"
  install -m 0755 "$bin" "$INSTALL_BIN"
  install_helpers "$payload_root"
); }

# JOB_PLAN_STORAGE_CONTRACT_V1: validate active/uncertain plan jobs before incompatible replacement.
# JOB_STORAGE_CAPACITY_CONTRACT_V1: validate actual retained storage before an older binary replaces this one.
verify_existing_job_storage_compatibility(){
  local candidate="$1" active_contract target_contract
  [ "$FRESH_INSTALL" -eq 0 ] || return 0
  [ -x "$INSTALL_BIN" ] || return 0
  active_contract="$("$INSTALL_BIN" -config "$CONFIG_FILE" job-plan-storage-contract 2>/dev/null)" || active_contract=""
  if [ "$active_contract" = "job-plan-storage-v1" ]; then
    target_contract="$("$candidate" -config "$CONFIG_FILE" job-plan-storage-contract 2>/dev/null)" || target_contract=""
    if [ "$target_contract" != "$active_contract" ]; then
      "$INSTALL_BIN" -config "$CONFIG_FILE" validate-legacy-job-plan-storage ||
        die "Older target cannot reconcile existing plan jobs. Drain or reconcile exact jobs on the compatible version; no executable or services were switched."
    fi
  fi
  active_contract="$("$INSTALL_BIN" -config "$CONFIG_FILE" job-storage-contract 2>/dev/null)" || return 0
  [ "$active_contract" = "job-storage-capacity-v1" ] || return 0
  target_contract="$("$candidate" -config "$CONFIG_FILE" job-storage-contract 2>/dev/null)" || target_contract=""
  [ "$target_contract" != "$active_contract" ] || return 0
  "$INSTALL_BIN" -config "$CONFIG_FILE" validate-legacy-job-storage ||
    die "Existing Job data is incompatible with the older target. Preserve the current version and export/reconcile retained data explicitly; resetting runtime settings alone does not convert stored rings. No executable or services were switched."
}

# CREDENTIAL_PREFLIGHT_CONTRACT_V1: verify named auth before executable replacement.
# Before replacing the installed executable, prove that a target-version
# binary accepts the existing operator configuration. A source/stable version
# that cannot understand a known runtime override MUST fail visibly instead of
# silently discarding that setting during a state-preserving update.
verify_existing_runtime_compatibility(){
  local candidate="$1" store response probe
  [ "$FRESH_INSTALL" -eq 0 ] || return 0
  if ! "$candidate" -config "$CONFIG_FILE" validate-config >/dev/null; then
    if jq -e '.environment_profile == "production"' "$CONFIG_FILE" >/dev/null; then
      die "Target Agent cannot validate the current configuration with Production purpose selected. No binary, credentials, config or services were switched. The target version may not support Production: while the current Agent is active, select development or validation with 'sudo ai-server-agent-manage profile-set', then retry. If still rejected, inspect other config settings."
    fi
    if jq -e 'has("runtime")' "$CONFIG_FILE" >/dev/null; then
      die "Existing operator runtime settings are incompatible with the target Agent binary. No service or active config was switched. Select a compatible version or explicitly reconcile config.json runtime settings before retrying."
    fi
    die "The target Agent rejects the existing installation configuration. No binary, credentials or active service was switched."
  fi

  # An existing named store is a stateful authentication contract, not merely
  # valid JSON. Prove compatibility using the *target binary* BEFORE replacing
  # the executable, management helpers, config or restarting services.
  if ! jq -e '(.credential_store_file // "") | type=="string" and length>0' "$CONFIG_FILE" >/dev/null; then
    return 0 # Pre-named legacy bearer migration has its own activation guard.
  fi
  store="$(jq -er '.credential_store_file' "$CONFIG_FILE")" || die "Cannot resolve existing MCP credential store."
  [ "$store" = "$MCP_CREDENTIAL_STORE" ] || die "The current credential store path differs from the managed installation path. Refusing implicit credential replacement; reconcile the actual credential source before updating."
  [ -f "$store" ] && [ ! -L "$store" ] || die "Existing named MCP credential store is missing or unsafe. Refusing to replace the Agent binary."
  response=""
  if response="$("$candidate" -config "$CONFIG_FILE" validate-credential-store 2>&1)"; then
    return 0
  fi
  if [ "$response" != "unknown command" ]; then
    die "Existing MCP credentials are incompatible with the target Agent binary. The running binary, services, config and credential store were not replaced. If direct/default is disabled, rotate it locally with the installed manager before retrying; never regenerate or migrate a bearer silently."
  fi

  # Older supported binaries do not know the new read-only preflight command.
  # First positively prove the target understands named-credential configs:
  # adding a second auth source MUST produce this exact validation error.
  # Otherwise fail closed rather than trusting a binary from before named auth.
  probe="$(mktemp "$CONFIG_DIR/.mcp-rollback-probe.XXXXXX")" || die "Cannot stage read-only target credential schema probe."
  if ! jq '.bearer_token_file="/unused-auth-source-preflight"' "$CONFIG_FILE" > "$probe"; then
    rm -f -- "$probe"
    die "Could not prepare the target credential schema probe."
  fi
  response="$("$candidate" -config "$probe" validate-config 2>&1)" || true
  rm -f -- "$probe"
  [ "$response" = "config must select exactly one MCP credential source" ] ||
    die "The target Agent binary cannot prove named-credential compatibility. Refusing unsafe downgrade; no running executable or credentials were changed."

  # The former named-principal schema knows direct/default and mcp-gateway,
  # but NOT direct/secondary. A previously enabled mcp-gateway verifier would
  # be reactivated by rollback; reject it even if the old binary accepts it.
  # A disabled legacy record is safe; a secondary record (even revoked) is
  # unknown to that binary and must first be removed explicitly.
  if ! jq -e '
    type=="object" and .version==1 and (.credentials|type)=="array" and
    (.credentials|length)>=1 and (.credentials|length)<=2 and
    ([.credentials[].principal.id]|unique|length)==(.credentials|length) and
    ([.credentials[].verifier]|unique|length)==(.credentials|length) and
    ([.credentials[]|select(.principal.id=="direct-default" and
      .principal.class=="direct" and .principal.name=="direct/default" and
      .enabled==true and (.revoked_at // "")=="")]|length)==1 and
    all(.credentials[];
      (.verifier_algorithm=="sha256-v1") and
      (.verifier|type=="string" and test("^[0-9a-f]{64}$")) and
      (.created_at|type=="string" and length>0) and
      (if .principal.id=="direct-default" then true
       else .principal.id=="mcp-gateway" and .principal.class=="gateway" and
         .principal.name=="mcp-gateway" and .enabled==false and
         (.revoked_at|type=="string" and length>0) end)
    )
  ' "$store" >/dev/null 2>&1; then
    die "Unsafe rollback credential state: the older target cannot use direct/secondary or would reactivate a retired Gateway bearer. Running services and credential store were preserved. While the current Agent is active, use 'sudo ai-server-agent-manage credential-prepare-rollback' to explicitly remove optional credentials, verify direct/default access, then retry the rollback."
  fi
}

if [ -n "${AI_SERVER_AGENT_BINARY:-}" ]; then
  [ -x "$AI_SERVER_AGENT_BINARY" ] || die "AI_SERVER_AGENT_BINARY is not executable"
  verify_existing_runtime_compatibility "$AI_SERVER_AGENT_BINARY"
  verify_existing_job_storage_compatibility "$AI_SERVER_AGENT_BINARY"
  install -m 0755 "$AI_SERVER_AGENT_BINARY" "$INSTALL_BIN"
  if [ -n "$SCRIPT_DIR" ] && [ -f "$SCRIPT_DIR/manage.sh" ]; then install_helpers "$SCRIPT_DIR"; else die "AI_SERVER_AGENT_BINARY installs require manage.sh/update.sh/uninstall.sh beside install.sh"; fi
  RESOLVED_SOURCE_REF="${AI_SERVER_AGENT_REF:-binary}"
elif [ "$AGENT_VERSION" = "source" ]; then
  RESOLVED_SOURCE_REF="$(resolve_source_ref "$REF")"
  log "Resolved source ref '$REF' to commit '$RESOLVED_SOURCE_REF'."
  build_from_source
else
  download_release
fi

[ ! -L "$MCP_CREDENTIAL_STORE" ] || die "Refusing symlinked MCP credential store: $MCP_CREDENTIAL_STORE"
if [ -e "$MCP_CREDENTIAL_STORE" ] && [ ! -f "$MCP_CREDENTIAL_STORE" ]; then die "MCP credential store is not a regular file: $MCP_CREDENTIAL_STORE"; fi

if [ -s "$LEGACY_MCP_TOKEN_FILE" ]; then
  MCP_ACTIVATION_TOKEN="$(tr -d '\r\n' < "$LEGACY_MCP_TOKEN_FILE")"
  [[ "$MCP_ACTIVATION_TOKEN" =~ ^[0-9a-f]{64}$ ]] || die "Existing MCP bearer cannot be migrated safely because it does not match the supported 32-byte hex credential contract. Existing auth was left unchanged."
  MCP_CREDENTIAL_ORIGIN=legacy
  verifier="$(token_verifier "$MCP_ACTIVATION_TOKEN")"
  if [ -s "$MCP_CREDENTIAL_STORE" ]; then
    existing_verifier="$(jq -r '.credentials[]? | select(.principal.id=="direct-default") | .verifier' "$MCP_CREDENTIAL_STORE" 2>/dev/null || true)"
    [ "$existing_verifier" = "$verifier" ] || die "A named credential store and legacy bearer both exist but do not represent the same direct/default credential. Refusing ambiguous migration; previous auth files were left unchanged."
    if [ -z "$PREVIOUS_CREDENTIAL_STORE" ]; then
      MCP_STORE_CREATED=1
    fi
  else
    created_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
    cred_tmp="$(mktemp "$CONFIG_DIR/.mcp-credentials.XXXXXX")"
    jq -n --arg verifier "$verifier" --arg created_at "$created_at" '{version:1,credentials:[{principal:{id:"direct-default",class:"direct",name:"direct/default"},verifier_algorithm:"sha256-v1",verifier:$verifier,created_at:$created_at,enabled:true}]}' > "$cred_tmp"
    chown root:"$AGENT_USER" "$cred_tmp"; chmod 0640 "$cred_tmp"
    mv -f "$cred_tmp" "$MCP_CREDENTIAL_STORE"
    MCP_STORE_CREATED=1
  fi
elif [ ! -s "$MCP_CREDENTIAL_STORE" ]; then
  if [ "$FRESH_INSTALL" -eq 0 ] && [ -n "$PREVIOUS_CREDENTIAL_STORE" ]; then
    die "Configured named MCP credential store is missing or empty. Refusing implicit credential regeneration; restore the preserved store or use explicit local credential recovery."
  fi
  MCP_ACTIVATION_TOKEN="$(random_hex)"
  MCP_CREDENTIAL_ORIGIN=fresh
  verifier="$(token_verifier "$MCP_ACTIVATION_TOKEN")"
  created_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  cred_tmp="$(mktemp "$CONFIG_DIR/.mcp-credentials.XXXXXX")"
  jq -n --arg verifier "$verifier" --arg created_at "$created_at" '{version:1,credentials:[{principal:{id:"direct-default",class:"direct",name:"direct/default"},verifier_algorithm:"sha256-v1",verifier:$verifier,created_at:$created_at,enabled:true}]}' > "$cred_tmp"
  chown root:"$AGENT_USER" "$cred_tmp"; chmod 0640 "$cred_tmp"
  mv -f "$cred_tmp" "$MCP_CREDENTIAL_STORE"
  MCP_STORE_CREATED=1
fi
chown root:"$AGENT_USER" "$MCP_CREDENTIAL_STORE"
chmod 0640 "$MCP_CREDENTIAL_STORE"

BIND="127.0.0.1:$PORT"; AUTH_MODE="bearer"; SCHEME="http"
if [ "$MODE" = "public" ]; then BIND="0.0.0.0:$PORT"; fi
if [ -n "$TLS_CERT_FILE" ]; then SCHEME="https"; fi
if [ "$FRESH_INSTALL" -eq 0 ]; then
  PREVIOUS_CONFIG_BACKUP="$(mktemp)"
  cp -a "$CONFIG_FILE" "$PREVIOUS_CONFIG_BACKUP"
  if [ -e "$INSTALL_STATE" ]; then
    PREVIOUS_INSTALL_STATE_PRESENT=1
    PREVIOUS_INSTALL_STATE_BACKUP="$(mktemp)"
    cp -a "$INSTALL_STATE" "$PREVIOUS_INSTALL_STATE_BACKUP"
  fi
fi
if [ "$AGENT_VERSION" = "source" ]; then
  STATE_CHANNEL=source; STATE_VERSION=source; STATE_REF="${RESOLVED_SOURCE_REF:-$REF}"
else
  STATE_CHANNEL=stable; STATE_VERSION="$AGENT_VERSION"; STATE_REF="$REF"; TRACK_REF="$AGENT_VERSION"
fi
case "$STATE_CHANNEL" in stable|source) ;; *) die "invalid install channel" ;; esac
[[ "$STATE_VERSION" =~ ^(source|v[0-9]+\.[0-9]+\.[0-9]+)$ ]] || die "invalid install version metadata"
[[ "$STATE_REF" =~ ^([0-9a-f]{40}|v[0-9]+\.[0-9]+\.[0-9]+|binary)$ ]] || die "invalid install ref metadata: $STATE_REF"
[[ "$TRACK_REF" =~ ^[A-Za-z0-9._/-]+$|^[0-9a-fA-F]{40}$ ]] || die "invalid install tracking ref metadata: $TRACK_REF"
if [ "$STATE_CHANNEL" = stable ]; then
  [ "$STATE_REF" = "$STATE_VERSION" ] && [ "$TRACK_REF" = "$STATE_VERSION" ] || die "Stable install metadata must pin version/ref/track_ref to the same tag."
else
  [ "$STATE_VERSION" = source ] || die "Source install metadata must use version=source."
  [[ "$STATE_REF" =~ ^([0-9a-f]{40}|binary)$ ]] || die "Source install metadata must use an immutable commit SHA or binary marker."
fi
config_tmp="$(mktemp "$CONFIG_DIR/.config.XXXXXX")"
cat > "$config_tmp" <<JSON
{
  "listen_address": "$BIND",
  "mcp_path": "/mcp",
  "health_path": "/healthz",
  "auth_mode": "$AUTH_MODE",
  "credential_store_file": "$MCP_CREDENTIAL_STORE",
  "tls_cert_file": "$TLS_CERT_FILE",
  "tls_key_file": "$TLS_KEY_FILE",
  "executor_socket": "/run/ai-server-agent/executor.sock",
  "executor_token_file": "$CONFIG_DIR/executor.token",
  "state_dir": "$STATE_DIR",
  "log_dir": "$LOG_DIR",
  "workspace_dir": "$WORKSPACE_DIR",
  "worker_user": "$WORKER_USER",
  "agent_user": "$AGENT_USER",
  "instance_id": "$INSTANCE_ID"
}
JSON
# JSON-encode non-secret operator purpose/label, never interpolate label into
# a here-doc: untrusted quote/newline bytes must not change config structure.
purpose_tmp="$(mktemp "$CONFIG_DIR/.config-purpose.XXXXXX")" || die "Could not stage environment purpose."
if ! jq --arg profile "$ENVIRONMENT_PROFILE" --arg server_name "$SERVER_LABEL" \
  '.environment_profile=$profile | if $server_name=="" then del(.server_label) else .server_label=$server_name end' \
  "$config_tmp" > "$purpose_tmp"; then
  rm -f -- "$purpose_tmp" "$config_tmp"
  die "Could not prepare environment purpose configuration."
fi
mv -f -- "$purpose_tmp" "$config_tmp"

# The generated base config intentionally reuses the current installer
# migration decisions for credentials/TLS/instance. Carry forward ONLY the
# existing operator "runtime" member, and let the TARGET Go binary validate
# every known nested key and its value. Do not copy the whole old config.
if [ "$FRESH_INSTALL" -eq 0 ]; then
  runtime_merge_tmp="$(mktemp "$CONFIG_DIR/.config-runtime.XXXXXX")"
  if ! jq -e --slurpfile previous "$CONFIG_FILE" \
      'if ($previous[0] | has("runtime")) then .runtime = $previous[0].runtime else . end' \
      "$config_tmp" > "$runtime_merge_tmp"; then
    rm -f -- "$config_tmp" "$runtime_merge_tmp"
    die "Could not retain existing operator runtime settings. Previous active configuration was preserved."
  fi
  mv -f -- "$runtime_merge_tmp" "$config_tmp"
fi
chown root:"$AGENT_USER" "$config_tmp"; chmod 0640 "$config_tmp"
if ! "$INSTALL_BIN" -config "$config_tmp" validate-config >/dev/null; then
  rm -f -- "$config_tmp"
  die "The target Agent rejected the staged installation configuration, including preserved runtime settings. Refusing to publish an incompatible configuration; inspect your operator settings and version compatibility."
fi
mv -f "$config_tmp" "$CONFIG_FILE"
if [ "$MCP_CREDENTIAL_ORIGIN" = legacy ]; then MCP_MIGRATION_SWITCHED=1; fi

state_tmp="$(mktemp "$CONTROL_DIR/.install-state.XXXXXX")"
jq -n \
  --arg channel "$STATE_CHANNEL" \
  --arg version "$STATE_VERSION" \
  --arg ref "$STATE_REF" \
  --arg track_ref "$TRACK_REF" \
  '{channel:$channel,version:$version,ref:$ref,track_ref:$track_ref}' > "$state_tmp"
chown root:root "$state_tmp"; chmod 0600 "$state_tmp"
mv -f "$state_tmp" "$INSTALL_STATE"
# v0.1.1 and earlier stored executable shell metadata in the runtime state
# directory. Never read it during migration; remove only the legacy directory
# entry after the new root-only JSON state has been committed.
rm -f "$STATE_DIR/install-state.env"

if [ ! -s "$MANAGED_STATE" ]; then
  jq -n --arg provider "$([ "$MODE" = "public" ] && printf manual || printf local)" --arg hostname "$HOSTNAME_VALUE" --argjson port "$PORT" '{active_provider:$provider,hostname:$hostname,port:$port,cloudflare:{}}' > "$MANAGED_STATE"
  chown root:"$AGENT_USER" "$MANAGED_STATE"; chmod 0640 "$MANAGED_STATE"
fi

cat > /etc/systemd/system/ai-server-agent-executor.service <<EOF_UNIT
[Unit]
Description=AI Server Agent privileged executor
After=local-fs.target

[Service]
Type=simple
Group=$AGENT_USER
ExecStartPre=$LIB_DIR/ensure-lifecycle-lock.sh
ExecStart=$INSTALL_BIN -config $CONFIG_FILE executor
Restart=always
RestartSec=2
RuntimeDirectory=ai-server-agent
RuntimeDirectoryMode=0750
UMask=0027

[Install]
WantedBy=multi-user.target
EOF_UNIT

cat > /etc/systemd/system/ai-server-agent.service <<EOF_UNIT
[Unit]
Description=AI Server Agent MCP control plane
After=network-online.target ai-server-agent-executor.service
Wants=network-online.target
Requires=ai-server-agent-executor.service

[Service]
Type=simple
User=$AGENT_USER
Group=$AGENT_USER
# Run read-only trust check as aiagent under the service sandbox.
ExecStartPre=$LIB_DIR/ensure-lifecycle-lock.sh --verify-agent-binary
ExecStart=$INSTALL_BIN -config $CONFIG_FILE serve
Restart=always
RestartSec=2
NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=strict
ProtectHome=true
ReadWritePaths=$STATE_DIR/AI_ENVIRONMENT.json
UMask=0027

[Install]
WantedBy=multi-user.target
EOF_UNIT

# AI_ENVIRONMENT.json is informational output written by aiagent. Its
# root-controlled parent protects its directory entry from unprivileged
# replacement. Defer clearing/resecuring this file until all target-binary
# compatibility and staged-config validation has passed; a rejected update
# must never erase the *running* Agent's valid environment manifest.
rm -f -- "$STATE_DIR/AI_ENVIRONMENT.json"
install -o "$AGENT_USER" -g "$AGENT_USER" -m 0640 /dev/null "$STATE_DIR/AI_ENVIRONMENT.json"

systemctl daemon-reload
systemctl enable ai-server-agent-executor.service ai-server-agent.service
activation_error=""
if ! systemctl restart ai-server-agent-executor.service ai-server-agent.service; then
  activation_error="service restart failed"
else
  sleep 1
  if ! systemctl is-active --quiet ai-server-agent-executor.service; then activation_error="privileged executor did not start"
  elif ! systemctl is-active --quiet ai-server-agent.service; then activation_error="MCP service did not start"
  elif [ "$SCHEME" = "https" ] && ! curl -kfsS "https://127.0.0.1:$PORT/healthz" >/dev/null; then activation_error="TLS health check failed"
  elif [ "$SCHEME" != "https" ] && ! curl -fsS "http://127.0.0.1:$PORT/healthz" >/dev/null; then activation_error="health check failed"
  fi
fi
if [ -n "$activation_error" ]; then
  MCP_MIGRATION_RECOVERING=1
  rollback_legacy_mcp_migration "$activation_error" || die "$activation_error"
fi

if [ -n "$MCP_ACTIVATION_TOKEN" ]; then
  if ! verify_mcp_token_local "$MCP_ACTIVATION_TOKEN"; then
    MCP_MIGRATION_RECOVERING=1
    rollback_legacy_mcp_migration "new credential verification failed" || die "New named MCP credential could not be verified after service activation; authentication remains fail-closed. Re-run repair and rotate the direct/default credential locally."
  fi
  rm -f -- "$LEGACY_MCP_TOKEN_FILE" "$MCP_AUTH_HEADER_FILE"
fi
MCP_MIGRATION_SWITCHED=0
[ -z "$PREVIOUS_CONFIG_BACKUP" ] || rm -f -- "$PREVIOUS_CONFIG_BACKUP"
[ -z "$PREVIOUS_INSTALL_STATE_BACKUP" ] || rm -f -- "$PREVIOUS_INSTALL_STATE_BACKUP"

log "Core installation is healthy."

manage_connection_setup(){
  # The named credential store contains a verifier only. Pass a newly issued
  # bearer over an inherited one-use descriptor, not argv, env, or a file.
  if [ -n "$MCP_ACTIVATION_TOKEN" ]; then
    AI_SERVER_AGENT_MCP_AUTH_FD=3 "$MANAGE_BIN" "$@" 3<<<"$MCP_ACTIVATION_TOKEN"
  else
    "$MANAGE_BIN" "$@"
  fi
}

if [ "$NONINTERACTIVE" = "1" ]; then
  case "$SETUP_MODE" in
    ""|keep) if [ "$(jq -r '.active_provider // empty' "$MANAGED_STATE" 2>/dev/null || true)" = openai-tunnel ]; then "$MANAGE_BIN" tunnel-resume; fi ;;
    openai-tunnel) "$MANAGE_BIN" configure-openai-tunnel ;;
    local) "$MANAGE_BIN" configure-local ;;
    cloudflare) manage_connection_setup configure-cloudflare ;;
    manual) "$MANAGE_BIN" configure-manual-tls ;;
    *) die "AI_SERVER_AGENT_SETUP_MODE must be openai-tunnel, local, cloudflare, manual, keep, or empty" ;;
  esac
elif [ "$FRESH_INSTALL" -eq 1 ] && installer_has_interactive_tty && [ -z "${AI_SERVER_AGENT_BIND_MODE+x}" ]; then
  if ! manage_connection_setup first-run; then
    SETUP_INCOMPLETE=1
    warn "Core installation succeeded, but connection setup was not completed. The Agent remains installed and healthy in its last verified mode."
    warn "Resume setup with: sudo ai-server-agent-manage"
  fi
elif [ "$FRESH_INSTALL" -eq 0 ] && [ "$(jq -r '.active_provider // empty' "$MANAGED_STATE" 2>/dev/null || true)" = openai-tunnel ]; then
  "$MANAGE_BIN" tunnel-resume
fi

if [ "$MCP_CREDENTIAL_ORIGIN" = fresh ] && [ "$NONINTERACTIVE" != "1" ] && installer_has_interactive_tty; then
  printf '\nA new direct/default MCP credential was issued. It is not stored in recoverable plaintext.\n' >/dev/tty
  reveal_new=n
  read -r -p 'Reveal the new Authorization value once in this terminal? [y/N] ' reveal_new </dev/tty || true
  if [[ "$reveal_new" =~ ^[Yy]$ ]]; then
    printf 'Authorization: Bearer %s\n' "$MCP_ACTIVATION_TOKEN" >/dev/tty
  else
    printf 'Not shown. If needed later, rotate direct/default locally to issue a replacement.\n' >/dev/tty
  fi
fi
MCP_ACTIVATION_TOKEN=""

if [ "$SETUP_INCOMPLETE" -eq 1 ]; then
  cat <<EOF_SUMMARY

WARNING: AI Server Agent core installed successfully; connection setup is incomplete.

  Service:       ai-server-agent.service
  Executor:      ai-server-agent-executor.service
  Environment:   $STATE_DIR/AI_ENVIRONMENT.json
  Workspace:     $WORKSPACE_DIR
  Management:    sudo ai-server-agent-manage
  Auth:          bearer (protected; not printed)

The Agent is installed and healthy. Resume connection setup with:
  sudo ai-server-agent-manage
EOF_SUMMARY
else
  cat <<EOF_SUMMARY

SUCCESS: AI Server Agent installed successfully.

  Service:       ai-server-agent.service
  Executor:      ai-server-agent-executor.service
  Environment:   $STATE_DIR/AI_ENVIRONMENT.json
  Workspace:     $WORKSPACE_DIR
  Management:    sudo ai-server-agent-manage
  Auth:          bearer (protected; not printed)

Use "sudo ai-server-agent-manage" for status, ChatGPT setup, domain/TLS changes,
updates, repair, Cloudflare cleanup, safe uninstall, or purge.
EOF_SUMMARY
fi

if [ "$NONINTERACTIVE" != "1" ] && installer_has_interactive_tty; then
  echo
  "$MANAGE_BIN" status
  echo
  if [ "$SETUP_INCOMPLETE" -eq 1 ]; then
    echo "Next: run 'sudo ai-server-agent-manage' and choose Connection / TLS setup."
  else
    echo "Next: run 'sudo ai-server-agent-manage' any time. Choose ChatGPT Setup when you are ready to connect."
  fi
fi
