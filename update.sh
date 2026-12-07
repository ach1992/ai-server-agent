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

[ "$(id -u)" -eq 0 ] || { cli_error "Run as root (for example: sudo bash update.sh)."; exit 1; }
REPO="ach1992/ai-server-agent"
DEFAULT_INSTALL_STATE="/etc/ai-server-agent/control/install-state.json"
INSTALL_STATE="${AI_SERVER_AGENT_INSTALL_STATE:-$DEFAULT_INSTALL_STATE}"
PLAN_ONLY=0
[ "${1:-}" = "--plan" ] && PLAN_ONLY=1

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

CHANNEL="${AI_SERVER_AGENT_UPDATE_CHANNEL:-}"
VERSION=""
REF=""
TRACK_REF=""

load_install_state(){
  local file="$1" json
  [ -e "$file" ] || { cli_error "Trusted install state is missing: $file. Refusing to guess an update channel or ref."; exit 1; }
  [ -f "$file" ] && [ ! -L "$file" ] || { cli_error "Install state must be a regular non-symlink file: $file"; exit 1; }
  [ "$(stat -c '%s' "$file")" -le 4096 ] || { cli_error "Install state is unexpectedly large: $file"; exit 1; }
  json="$(cat -- "$file")" || { cli_error "Could not read install state: $file"; exit 1; }
  jq -e 'type=="object" and (keys|sort)==["channel","ref","track_ref","version"] and (.channel|type)=="string" and (.version|type)=="string" and (.ref|type)=="string" and (.track_ref|type)=="string"' >/dev/null <<<"$json" || {
    cli_error "Install state has an invalid schema: $file"
    exit 1
  }
  CHANNEL="$(jq -r '.channel' <<<"$json")"
  VERSION="$(jq -r '.version' <<<"$json")"
  REF="$(jq -r '.ref' <<<"$json")"
  TRACK_REF="$(jq -r '.track_ref' <<<"$json")"
  case "$CHANNEL" in
    stable)
      [[ "$VERSION" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || { cli_error "Invalid stable install version metadata"; exit 1; }
      [ "$REF" = "$VERSION" ] && [ "$TRACK_REF" = "$VERSION" ] || { cli_error "Stable install metadata must pin version/ref/track_ref to the same tag"; exit 1; }
      ;;
    source)
      [ "$VERSION" = source ] || { cli_error "Source install metadata must use version=source"; exit 1; }
      [[ "$REF" =~ ^([0-9a-f]{40}|binary)$ ]] || { cli_error "Invalid source install ref metadata"; exit 1; }
      [[ "$TRACK_REF" =~ ^[A-Za-z0-9._/-]+$|^[0-9a-fA-F]{40}$ ]] || { cli_error "Invalid source install tracking ref metadata"; exit 1; }
      ;;
    *) cli_error "Invalid install channel metadata: $CHANNEL"; exit 1 ;;
  esac
}

load_install_state "$INSTALL_STATE"
CHANNEL="${AI_SERVER_AGENT_UPDATE_CHANNEL:-${CHANNEL:-source}}"
case "$CHANNEL" in stable|source) ;; *) cli_error "Invalid update channel: $CHANNEL"; exit 1 ;; esac
if [ "$PLAN_ONLY" -eq 0 ]; then
  acquire_lifecycle_lock
  if [ -e /etc/ai-server-agent/control/openai-tunnel-transaction ] || [ -L /etc/ai-server-agent/control/openai-tunnel-transaction ]; then
    cli_error "Resolve the protected Tunnel transaction with Repair before updating."
    exit 1
  fi
fi

urlencode_ref(){
  local input="$1" output="" ch hex i
  LC_ALL=C
  for ((i=0; i<${#input}; i++)); do
    ch="${input:i:1}"
    case "$ch" in [a-zA-Z0-9.~_-]) output+="$ch" ;; *) printf -v hex '%%%02X' "'$ch"; output+="$hex" ;; esac
  done
  printf '%s' "$output"
}

resolve_source_ref(){
  local ref="$1" encoded json sha
  if [[ "$ref" =~ ^[0-9a-fA-F]{40}$ ]]; then printf '%s\n' "${ref,,}"; return 0; fi
  encoded="$(urlencode_ref "$ref")"
  json="$(curl -fsSL -H 'Accept: application/vnd.github+json' -H 'X-GitHub-Api-Version: 2022-11-28' "https://api.github.com/repos/$REPO/commits/$encoded")" || { cli_error "Could not resolve GitHub source ref '$ref'"; exit 1; }
  sha="$(printf '%s' "$json" | grep -oE '"sha"[[:space:]]*:[[:space:]]*"[0-9a-f]{40}"' | head -n1 | grep -oE '[0-9a-f]{40}' || true)"
  [[ "$sha" =~ ^[0-9a-f]{40}$ ]] || { cli_error "GitHub source ref '$ref' did not resolve to a commit SHA"; exit 1; }
  printf '%s\n' "$sha"
}

# GitHub release metadata may transiently return 5xx or close the connection.
# Retry transport failures for a bounded period; never retry past the strict
# immutable published-release validation at each caller.
github_release_metadata(){
  local output_file result
  output_file="$(mktemp)" || return 1
  # curl resets its output file between retries. Sending directly to stdout
  # can concatenate partial JSON from a failed attempt with a later response.
  if curl -fsSL --retry 3 --retry-all-errors --retry-delay 1 \
    --retry-max-time 50 --connect-timeout 8 --max-time 20 \
    -H 'Accept: application/vnd.github+json' \
    -H 'X-GitHub-Api-Version: 2026-03-10' \
    -o "$output_file" "$1"; then
    if cat -- "$output_file"; then
      result=0
    else
      result=$?
    fi
  else
    result=$?
  fi
  rm -f -- "$output_file" || result=1
  return "$result"
}

latest_stable(){
  local json tag
  json="$(github_release_metadata "https://api.github.com/repos/$REPO/releases/latest")" || { cli_error "Could not read latest GitHub release"; exit 1; }
  jq -e '.draft == false and .prerelease == false and .immutable == true' >/dev/null <<<"$json" || { cli_error "Latest GitHub release is not a published immutable stable release"; exit 1; }
  tag="$(printf '%s' "$json" | jq -r '.tag_name // empty')"
  [[ "$tag" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || { cli_error "Latest release tag is not a stable semantic version: $tag"; exit 1; }
  printf '%s\n' "$tag"
}

verified_stable_release_json(){
  local version="$1" json
  json="$(github_release_metadata "https://api.github.com/repos/$REPO/releases/tags/$version")" || { cli_error "Could not read GitHub release $version"; exit 1; }
  jq -e --arg version "$version" '.tag_name == $version and .draft == false and .prerelease == false and .immutable == true' >/dev/null <<<"$json" || { cli_error "Stable update requires a published immutable release for $version"; exit 1; }
  printf '%s' "$json"
}

if [ "$CHANNEL" = "stable" ]; then
  TARGET_VERSION="${AI_SERVER_AGENT_VERSION:-}"
  [ -n "$TARGET_VERSION" ] || TARGET_VERSION="$(latest_stable)"
  [[ "$TARGET_VERSION" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || { cli_error "Stable updates require a tag like v0.1.1"; exit 1; }
  TARGET_REF="${AI_SERVER_AGENT_REF:-$TARGET_VERSION}"
  [ "$TARGET_REF" = "$TARGET_VERSION" ] || { cli_error "Stable update ref must match the stable version tag exactly ($TARGET_VERSION)."; exit 1; }
  TARGET_TRACK_REF="$TARGET_VERSION"
  [ -z "${AI_SERVER_AGENT_BINARY:-}" ] || { cli_error "AI_SERVER_AGENT_BINARY is disabled for stable updates"; exit 1; }
else
  TARGET_TRACK_REF="${AI_SERVER_AGENT_REF:-${TRACK_REF:-${REF:-main}}}"
  [[ "$TARGET_TRACK_REF" =~ ^[A-Za-z0-9._/-]+$|^[0-9a-fA-F]{40}$ ]] || { cli_error "Invalid source update ref: $TARGET_TRACK_REF"; exit 1; }
  TARGET_REF="$(resolve_source_ref "$TARGET_TRACK_REF")"
  TARGET_VERSION=source
fi

printf '[ai-server-agent] Update channel: %s\n' "$CHANNEL"
printf '[ai-server-agent] Target version: %s\n' "$TARGET_VERSION"
printf '[ai-server-agent] Target ref: %s\n' "$TARGET_REF"
if [ "$PLAN_ONLY" -eq 1 ]; then exit 0; fi

# The target can be an older released/source installer that predates the
# credential safety guard in the installed version. Do not execute it with
# a store it might reject, or worse, with a retired bearer it might reactivate.
# An explicit cleanup on the CURRENT installed Agent is the only supported
# way to narrow an incompatible store; the updater never mutates credentials.
verify_downloaded_installer_credential_compatibility(){
  local candidate="$1" config="${2:-/etc/ai-server-agent/config.json}" expected_store="${3:-/etc/ai-server-agent/mcp-credentials.json}" active_binary="${4:-/usr/local/bin/ai-server-agent}" store
  [ -s "$config" ] || return 0
  if ! "$active_binary" -config "$config" validate-config >/dev/null 2>&1; then
    cli_error "Existing Agent configuration cannot be validated; refusing to execute an older installer or infer its credential source."
    return 1
  fi
  store="$(jq -er '.credential_store_file // empty' "$config" 2>/dev/null || true)"
  [ -n "$store" ] || return 0 # Older plaintext-bearer migration is separate.
  [ "$store" = "$expected_store" ] && [ -f "$store" ] && [ ! -L "$store" ] || {
    cli_error "Existing named MCP credential store is missing, unsafe or outside the managed path; refusing the update."
    return 1
  }
  if grep -Fq 'CREDENTIAL_PREFLIGHT_CONTRACT_V1:' "$candidate"; then
    return 0 # Target installer performs the exact-binary validation itself.
  fi
  # No advertised credential preflight: accept only a safely reduced
  # direct/default-only store AND an installer that understands named stores.
  # The old server would otherwise re-enable a retired Gateway verifier, or
  # reject even a revoked direct/secondary record on startup.
  if ! grep -Fq 'MCP_CREDENTIAL_STORE=' "$candidate" ||
     ! grep -Fq 'credential_store_file' "$candidate" ||
     ! jq -e '
       type=="object" and .version==1 and (.credentials|type)=="array" and
       (.credentials|length)==1 and
       (.credentials[0].principal.id=="direct-default") and
       (.credentials[0].principal.class=="direct") and
       (.credentials[0].principal.name=="direct/default") and
       (.credentials[0].enabled==true) and
       ((.credentials[0].revoked_at // "")=="") and
       (.credentials[0].verifier_algorithm=="sha256-v1") and
       (.credentials[0].verifier|type=="string" and test("^[0-9a-f]{64}$")) and
       (.credentials[0].created_at|type=="string" and length>0)
     ' "$store" >/dev/null 2>&1; then
    cli_error "The target installer predates credential safety preflight or the current store is not safe for an older version. The running Agent and credentials were preserved. Verify direct/default, run 'sudo ai-server-agent-manage credential-prepare-rollback' while the current version is active, and retry; older versions without named credentials are unsupported."
    return 1
  fi
}

# Older target installers cannot inspect the new persisted Job capacity.
# The installed updater already holds the management lifecycle lock.
verify_downloaded_installer_job_storage_compatibility(){
  local candidate="$1" config="${2:-/etc/ai-server-agent/config.json}" active_binary="${3:-/usr/local/bin/ai-server-agent}" contract
  [ -s "$config" ] || return 0
  if ! grep -Fq 'JOB_PLAN_STORAGE_CONTRACT_V1:' "$candidate"; then
    contract="$("$active_binary" -config "$config" job-plan-storage-contract 2>/dev/null)" || contract=""
    if [ "$contract" = "job-plan-storage-v1" ]; then
      "$active_binary" -config "$config" validate-legacy-job-plan-storage || {
        cli_error "Older installer cannot reconcile existing plan jobs. Drain or reconcile exact jobs on the compatible version. No installer was executed."
        return 1
      }
    fi
  fi
  if grep -Fq 'JOB_STORAGE_CAPACITY_CONTRACT_V1:' "$candidate"; then return 0; fi
  contract="$("$active_binary" -config "$config" job-storage-contract 2>/dev/null)" || return 0
  [ "$contract" = "job-storage-capacity-v1" ] || return 0
  "$active_binary" -config "$config" validate-legacy-job-storage || {
    cli_error "Older installer cannot preserve existing Job storage. Export/reconcile data explicitly on the current version before rollback. No installer was executed."
    return 1
  }
}

# A historical target cannot remove or recover the new service. Suspend
# only the exact owned unit after target trust/credential/storage checks.
# The manager durably snapshots the exact prior installed lifecycle before
# suspension. Its retained recovery implementation survives helper replacement.
prepare_tunnel_legacy_target(){
  local candidate="$1" state=/etc/ai-server-agent/managed.json
  grep -Fq 'OPENAI_TUNNEL_LIFECYCLE_V1:' "$candidate" && return 0
  if [ "$(jq -r '.active_provider // empty' "$state" 2>/dev/null || true)" != openai-tunnel ]; then
    [ -f /etc/systemd/system/ai-server-agent-tunnel.service ] &&
      [ ! -L /etc/systemd/system/ai-server-agent-tunnel.service ] &&
      grep -Fxq '# AI Server Agent managed OpenAI Secure MCP Tunnel v1' /etc/systemd/system/ai-server-agent-tunnel.service || return 0
  fi
  /usr/local/sbin/ai-server-agent-manage tunnel-legacy-prepare
  LEGACY_TUNNEL=1
}
run_legacy_tunnel_recovery(){
  local journal=/etc/ai-server-agent/control/openai-tunnel-transaction file mode
  [ "$(readlink -f -- "$journal")" = "$journal" ] &&
    [ -d "$journal" ] && [ ! -L "$journal" ] &&
    [ "$(stat -c '%u:%g:%a' "$journal")" = 0:0:700 ] || return 1
  for file in "$journal/recovery-manage.sh" "$journal/tunnel.sh"; do
    [ -f "$file" ] && [ ! -L "$file" ] &&
      [ "$(stat -c '%u:%g:%h' "$file")" = 0:0:1 ] || return 1
    mode="$(stat -c '%a' "$file")" || return 1
    [[ "$mode" =~ ^[0-7]{3}$ ]] && (( (8#$mode & 0022) == 0 )) || return 1
  done
  /bin/bash -p "$journal/recovery-manage.sh" "$@"
}
run_target_installer(){
  local rc=0
  if "$@"; then
    if [ "$LEGACY_TUNNEL" = 1 ]; then
      run_legacy_tunnel_recovery tunnel-legacy-commit || return 1
      cli_message INFO "Older Agent installed; Tunnel service removed locally, configuration retained for a compatible reinstall."
    fi
  else
    rc=$?
    if [ "$LEGACY_TUNNEL" = 1 ]; then
      if run_legacy_tunnel_recovery tunnel-recover; then
        cli_message WARNING "Target install failed; previous installed lifecycle and local Tunnel configuration were recovered; inspect status for upstream readiness."
      else
        cli_error "Target install failed and Tunnel recovery is unverified. The root-only snapshot and recovery implementation remain under /etc/ai-server-agent/control/openai-tunnel-transaction; see the operator guide."
      fi
    fi
    return "$rc"
  fi
}
LEGACY_TUNNEL=0
TMP="$(mktemp -d)"; trap 'rm -rf "$TMP"' EXIT
if [ "$CHANNEL" = "stable" ]; then
  release_json="$(verified_stable_release_json "$TARGET_VERSION")"
  asset_json="$(jq -ce '[.assets[]? | select(.name=="install.sh" and .state=="uploaded")] | select(length==1) | .[0]' <<<"$release_json")" || {
    cli_error "Stable release $TARGET_VERSION must contain exactly one uploaded install.sh asset"
    exit 1
  }
  installer_url="$(jq -r '.browser_download_url // empty' <<<"$asset_json")"
  installer_digest="$(jq -r '.digest // empty' <<<"$asset_json")"
  expected_url="https://github.com/$REPO/releases/download/$TARGET_VERSION/install.sh"
  [ "$installer_url" = "$expected_url" ] || { cli_error "Stable release install.sh asset URL does not match the exact release tag"; exit 1; }
  [[ "$installer_digest" =~ ^sha256:[0-9a-f]{64}$ ]] || { cli_error "Stable release install.sh asset is missing a valid SHA-256 digest"; exit 1; }
  # GitHub's release download CDN can fail while the same immutable asset
  # remains available through its official API. Verify the exact asset URL
  # from release metadata, and keep the SAME published SHA-256 gate.
  if ! curl -fsSL "$installer_url" -o "$TMP/install.sh"; then
    asset_id="$(jq -er '.id | select(type=="number" and . > 0 and (floor == .))' <<<"$asset_json")" || {
      cli_error "Stable release install.sh has no usable asset ID for the GitHub API fallback."
      exit 1
    }
    asset_api_url="$(jq -r '.url // empty' <<<"$asset_json")"
    expected_api_url="https://api.github.com/repos/$REPO/releases/assets/$asset_id"
    [ "$asset_api_url" = "$expected_api_url" ] || {
      cli_error "Stable release install.sh asset API URL does not match the verified repository asset."
      exit 1
    }
    curl -fsSL --proto '=https' --tlsv1.2 \
      -H 'Accept: application/octet-stream' \
      -H 'X-GitHub-Api-Version: 2026-03-10' \
      "$asset_api_url" -o "$TMP/install.sh" || {
        cli_error "Could not download the stable installer asset through either GitHub release endpoint."
        exit 1
      }
  fi
  actual_digest="sha256:$(sha256sum "$TMP/install.sh" | awk '{print $1}')"
  [ "$actual_digest" = "$installer_digest" ] || {
    cli_error "Stable release install.sh digest mismatch: expected $installer_digest, got $actual_digest"
    exit 1
  }
  # A verified older release may still replace newer installed guards and
  # systemd units with weaker historical versions. Support Stable rollback
  # only to release installers that explicitly retain this reviewed contract.
  # Source updates remain deliberate operator-controlled code selection.
  if ! grep -Fq 'INSTALLED_PRIVILEGED_LIFECYCLE_TRUST_V1:' "$TMP/install.sh"; then
    cli_error "Stable release $TARGET_VERSION lacks required privileged lifecycle/startup path trust; refusing to replace the installed Agent. Select a compatible, hardened published Stable release. Existing configuration, credentials and services are preserved."
    exit 1
  fi
  chmod +x "$TMP/install.sh"
  verify_downloaded_installer_credential_compatibility "$TMP/install.sh"
  verify_downloaded_installer_job_storage_compatibility "$TMP/install.sh"
  prepare_tunnel_legacy_target "$TMP/install.sh"
  AI_SERVER_AGENT_NONINTERACTIVE=1 \
  AI_SERVER_AGENT_SETUP_MODE=keep \
    run_target_installer bash "$TMP/install.sh"
else
  curl -fsSLG \
    -H 'Accept: application/vnd.github.raw+json' \
    -H 'X-GitHub-Api-Version: 2022-11-28' \
    --data-urlencode "ref=$TARGET_REF" \
    "https://api.github.com/repos/$REPO/contents/install.sh" \
    -o "$TMP/install.sh"
  chmod +x "$TMP/install.sh"
  verify_downloaded_installer_credential_compatibility "$TMP/install.sh"
  verify_downloaded_installer_job_storage_compatibility "$TMP/install.sh"
  prepare_tunnel_legacy_target "$TMP/install.sh"
  AI_SERVER_AGENT_VERSION="$TARGET_VERSION" \
  AI_SERVER_AGENT_REF="$TARGET_REF" \
  AI_SERVER_AGENT_TRACK_REF="$TARGET_TRACK_REF" \
  AI_SERVER_AGENT_NONINTERACTIVE=1 \
  AI_SERVER_AGENT_SETUP_MODE=keep \
    run_target_installer bash "$TMP/install.sh"
fi

sleep 1
systemctl is-active --quiet ai-server-agent-executor.service
systemctl is-active --quiet ai-server-agent.service

cli_success "AI Server Agent update completed on the '$CHANNEL' channel. Agent and Executor services are active."
