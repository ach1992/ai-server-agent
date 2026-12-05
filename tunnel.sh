#!/usr/bin/env bash
# Optional OpenAI integration. Sourced only by the protected management
# entrypoint (or source-tree tests). No secrets are stored in managed.json.
TUNNEL_VERSION=v0.0.22
TUNNEL_SOURCE=a6b1820911559da47f763c0b5e3651eb63702288
TUNNEL_SERVICE=ai-server-agent-tunnel.service
TUNNEL_UNIT=/etc/systemd/system/ai-server-agent-tunnel.service
TUNNEL_MARKER='# AI Server Agent managed OpenAI Secure MCP Tunnel v1'
TUNNEL_DIR="$CONTROL_DIR/openai-tunnel"
TUNNEL_TXN="$CONTROL_DIR/openai-tunnel-transaction"
TUNNEL_LIB="$LIB_DIR/openai-tunnel"
TUNNEL_SOCKET=/run/ai-server-agent-tunnel/health.sock
TUNNEL_MANAGER=/usr/local/sbin/ai-server-agent-manage

tunnel_active(){ [ "$(managed_get '.active_provider')" = openai-tunnel ]; }
tunnel_pending(){ [ -e "$TUNNEL_TXN" ] || [ -L "$TUNNEL_TXN" ]; }
tunnel_id_valid(){ [[ "$1" =~ ^tunnel_([a-z0-9]{4}_)?[a-z0-9]{32}$ ]]; }
tunnel_principal_valid(){ [[ "$1" =~ ^direct-openai-tunnel-[0-9a-f]{16}$ ]]; }
# Root-provided automation files must not be replaceable by a less
# privileged directory owner between validation and reading.
tunnel_input_file_safe(){
  local path="$1" parent
  [[ "$path" = /* ]] && [ "$(readlink -f -- "$path")" = "$path" ] &&
    tunnel_secret_safe "$path" || return 1
  parent="$(dirname -- "$path")"
  while [ "$parent" != / ]; do
    [ -d "$parent" ] && [ ! -L "$parent" ] &&
      [ "$(stat -c '%u' "$parent")" = 0 ] &&
      [ -z "$(find "$parent" -maxdepth 0 -perm /022 -print)" ] || return 1
    parent="$(dirname -- "$parent")"
  done
}
tunnel_secret_safe(){ [ -f "$1" ] && [ ! -L "$1" ] && [ "$(stat -c '%u:%g:%a:%h' "$1")" = 0:0:600:1 ]; }
tunnel_root_dir(){
  [ ! -L "$1" ] || return 1
  if [ ! -e "$1" ]; then install -d -o root -g root -m "$2" "$1" || return 1; fi
  [ -d "$1" ] && [ "$(stat -c '%u:%g:%a' "$1")" = "0:0:$2" ]
}
tunnel_check_paths(){
  local path mode
  for path in "$CONTROL_DIR" "$TUNNEL_DIR" "$TUNNEL_LIB"; do
    mode=700; [ "$path" != "$TUNNEL_LIB" ] || mode=755
    if [ -e "$path" ] || [ -L "$path" ]; then
      [ -d "$path" ] && [ ! -L "$path" ] &&
        [ "$(stat -c '%u:%g:%a' "$path")" = "0:0:$mode" ] ||
        die "Unsafe protected Tunnel directory: $path"
    fi
  done
}
tunnel_safe_paths(){
  tunnel_check_paths
  tunnel_root_dir "$CONTROL_DIR" 700 &&
    tunnel_root_dir "$TUNNEL_DIR" 700 &&
    tunnel_root_dir "$TUNNEL_LIB" 755 || die "Unsafe OpenAI Tunnel directories; inspect ownership and permissions."
  local f
  for f in "$TUNNEL_DIR/runtime-key" "$TUNNEL_DIR/local-authorization"; do
    if [ -e "$f" ] || [ -L "$f" ]; then
      tunnel_secret_safe "$f" || die "Unsafe protected Tunnel secret: $f"
    fi
  done
}
tunnel_unit_owned(){
  [ -f "$TUNNEL_UNIT" ] && [ ! -L "$TUNNEL_UNIT" ] &&
    [ "$(stat -c '%u:%g:%a:%h' "$TUNNEL_UNIT")" = 0:0:644:1 ] &&
    grep -Fxq "$TUNNEL_MARKER" "$TUNNEL_UNIT"
}
tunnel_unit_available(){
  local fragment load
  [ -d "$(dirname "$TUNNEL_UNIT")" ] && [ ! -L "$(dirname "$TUNNEL_UNIT")" ] &&
    [ "$(stat -c '%u' "$(dirname "$TUNNEL_UNIT")")" = 0 ] &&
    [ -z "$(find "$(dirname "$TUNNEL_UNIT")" -maxdepth 0 -perm /022 -print)" ] || return 1
  fragment="$(systemctl show -p FragmentPath --value "$TUNNEL_SERVICE")" || return 1
  if [ -e "$TUNNEL_UNIT" ] || [ -L "$TUNNEL_UNIT" ]; then
    tunnel_unit_owned || return 1
    if [ "$fragment" = "$TUNNEL_UNIT" ]; then return 0; fi
  fi
  # An active/transient same-name unit can have no file fragment. Only a
  # positively absent and quiescent native unit is available for adoption.
  load="$(systemctl show -p LoadState --value "$TUNNEL_SERVICE")" || return 1
  [ -z "$fragment" ] && [ "$load" = not-found ] && tunnel_quiescent
}
# A unit rejected by systemd's parser is already stopped, but
# systemctl stop/disable --now can return 5 for that never-loaded unit.
# Verify actual quiescence independently of parser/load success.
tunnel_quiescent(){
  local state main control job
  state="$(systemctl show -p ActiveState --value "$TUNNEL_SERVICE")" || return 1
  case "$state" in inactive|failed) ;; *) return 1;; esac
  main="$(systemctl show -p MainPID --value "$TUNNEL_SERVICE")" || return 1
  control="$(systemctl show -p ControlPID --value "$TUNNEL_SERVICE")" || return 1
  job="$(systemctl show -p Job --value "$TUNNEL_SERVICE")" || return 1
  [ "$main" = 0 ] && [ "$control" = 0 ] && { [ -z "$job" ] || [ "$job" = 0 ]; }
}
tunnel_stop_owned(){
  tunnel_unit_available || { warn "Tunnel unit name is occupied by an unowned or unsafe unit; left untouched."; return 1; }
  if [ ! -e "$TUNNEL_UNIT" ]; then return 0; fi
  systemctl disable "$TUNNEL_SERVICE" || return 1
  if ! tunnel_quiescent; then
    systemctl stop "$TUNNEL_SERVICE" || return 1
  fi
  tunnel_quiescent || return 1
  case "$(systemctl is-enabled "$TUNNEL_SERVICE" 2>/dev/null || true)" in disabled|static) return 0;; *) return 1;; esac
}
tunnel_pin(){
  case "$(uname -m)" in
    x86_64|amd64)
      TUNNEL_ARCH=amd64
      TUNNEL_ZIP_SHA=4160aa11731139c9403b71fa90bc4a92f9680b85af13d8d65e57dedc68c94ac5
      TUNNEL_BIN_SHA=e36bd201405ed8a9b5f4229ba0e21ba8b6f2d344445933d3e73a3178fd2c7b2a ;;
    aarch64|arm64)
      TUNNEL_ARCH=arm64
      TUNNEL_ZIP_SHA=946b8769fc1b98e5e30e701c23bb8cfba5b5b46c20b5fcce98f40a7219aa63ec
      TUNNEL_BIN_SHA=fc2500c3466ec7cc41aa0f9493a605344ce1817c36ddc836854f75263eed8831 ;;
    *) die "No qualified OpenAI Tunnel runtime artifact for this architecture." ;;
  esac
  TUNNEL_STEM="tunnel-client-runtime-$TUNNEL_VERSION-linux-$TUNNEL_ARCH"
  TUNNEL_PAYLOAD="$TUNNEL_LIB/$TUNNEL_VERSION-$TUNNEL_ARCH"
  TUNNEL_BIN="$TUNNEL_PAYLOAD/tunnel-client-runtime"
}
tunnel_runtime_valid(){
  [ -d "$TUNNEL_PAYLOAD" ] && [ ! -L "$TUNNEL_PAYLOAD" ] &&
    [ "$(stat -c '%u:%g:%a' "$TUNNEL_PAYLOAD")" = 0:0:755 ] &&
    [ -f "$TUNNEL_BIN" ] && [ ! -L "$TUNNEL_BIN" ] &&
    [ "$(stat -c '%u:%g:%a:%h' "$TUNNEL_BIN")" = 0:0:755:1 ] &&
    printf '%s  %s\n' "$TUNNEL_BIN_SHA" "$TUNNEL_BIN" | sha256sum -c - >/dev/null &&
    [ -f "$TUNNEL_PAYLOAD/SHA256SUMS" ] && [ ! -L "$TUNNEL_PAYLOAD/SHA256SUMS" ] &&
    [ "$(stat -c '%u:%g:%a:%h' "$TUNNEL_PAYLOAD/SHA256SUMS")" = 0:0:644:1 ] &&
    [ "$(cat "$TUNNEL_PAYLOAD/SHA256SUMS")" = "$TUNNEL_BIN_SHA  $TUNNEL_BIN" ]
}
tunnel_install_runtime(){ (
  set -Eeuo pipefail
  tunnel_pin
  if tunnel_runtime_valid; then return 0; fi
  # A verified, pinned archive is extracted by exact member name, not by
  # unpacking arbitrary archive paths. Keep only the runtime and its notices.
  # unzip is optional, and the distro can legitimately hardlink it to
  # zipinfo. Validate the fixed OS path and nonwritable root-owned ancestry
  # rather than applying the single-link rule for managed install targets.
  if [ ! -e /usr/bin/unzip ] && [ ! -L /usr/bin/unzip ]; then
    log "Installing unzip for the optional upstream Tunnel ZIP."
    apt-get install -y --no-install-recommends unzip >/dev/null
  fi
  local parent
  for parent in / /usr /usr/bin; do
    [ -d "$parent" ] && [ ! -L "$parent" ] &&
      [ "$(stat -c '%u' "$parent")" = 0 ] &&
      [ -z "$(find "$parent" -maxdepth 0 -perm /022 -print)" ] ||
      die "Unsafe ancestry for the optional Tunnel ZIP utility: $parent"
  done
  [ -x /usr/bin/unzip ] && [ -f /usr/bin/unzip ] && [ ! -L /usr/bin/unzip ] &&
    [ "$(stat -c '%u' /usr/bin/unzip)" = 0 ] &&
    [ -z "$(find /usr/bin/unzip -maxdepth 0 -perm /022 -print)" ] ||
    die "The optional Tunnel setup requires a trusted OS unzip utility."
  local stage entry
  stage="$(mktemp -d "$TUNNEL_LIB/.stage.XXXXXXXX")"
  trap 'rm -rf -- "$stage"' EXIT
  curl -q -fsSL --retry 2 --proto '=https' --tlsv1.2 \
    "https://github.com/openai/tunnel-client/releases/download/$TUNNEL_VERSION/$TUNNEL_STEM.zip" \
    -o "$stage/runtime.zip"
  printf '%s  %s\n' "$TUNNEL_ZIP_SHA" "$stage/runtime.zip" | sha256sum -c - >/dev/null ||
    die "OpenAI Tunnel ZIP did not match the reviewed upstream digest."
  mkdir -m 0755 "$stage/payload"
  env -u UNZIP -u UNZIPOPT /usr/bin/unzip -p "$stage/runtime.zip" tunnel-client-runtime > "$stage/payload/tunnel-client-runtime"
  printf '%s  %s\n' "$TUNNEL_BIN_SHA" "$stage/payload/tunnel-client-runtime" | sha256sum -c - >/dev/null ||
    die "Extracted OpenAI Tunnel runtime did not match the reviewed executable digest."
  chmod 0755 "$stage/payload/tunnel-client-runtime"
  for entry in LICENSE NOTICE "$TUNNEL_STEM-licenses.txt" "$TUNNEL_STEM.spdx.json"; do
    env -u UNZIP -u UNZIPOPT /usr/bin/unzip -p "$stage/runtime.zip" "$entry" > "$stage/payload/$entry"
    chmod 0644 "$stage/payload/$entry"
  done
  printf '%s  %s\n' "$TUNNEL_BIN_SHA" "$TUNNEL_BIN" > "$stage/payload/SHA256SUMS"
  chmod 0644 "$stage/payload/SHA256SUMS"
  # The versioned directory is immutable in normal operation. Repair a
  # damaged regular binary/manifest using only independently verified bytes;
  # never traverse or replace unexpected directory entries.
  if [ -e "$TUNNEL_PAYLOAD" ] || [ -L "$TUNNEL_PAYLOAD" ]; then
    tunnel_root_dir "$TUNNEL_PAYLOAD" 755 || die "Unsafe Tunnel runtime directory."
    for entry in tunnel-client-runtime SHA256SUMS LICENSE NOTICE "$TUNNEL_STEM-licenses.txt" "$TUNNEL_STEM.spdx.json"; do
      if [ -e "$TUNNEL_PAYLOAD/$entry" ] || [ -L "$TUNNEL_PAYLOAD/$entry" ]; then
        [ -f "$TUNNEL_PAYLOAD/$entry" ] && [ ! -L "$TUNNEL_PAYLOAD/$entry" ] &&
          [ "$(stat -c '%u:%g:%h' "$TUNNEL_PAYLOAD/$entry")" = 0:0:1 ] ||
          die "Unsafe Tunnel payload entry: $entry"
      fi
    done
    for entry in tunnel-client-runtime SHA256SUMS LICENSE NOTICE "$TUNNEL_STEM-licenses.txt" "$TUNNEL_STEM.spdx.json"; do
      mv -fT "$stage/payload/$entry" "$TUNNEL_PAYLOAD/$entry"
    done
  else
    mv -T "$stage/payload" "$TUNNEL_PAYLOAD"
  fi
  tunnel_runtime_valid || die "Installed Tunnel runtime verification failed."
); }

tunnel_http(){ curl -q --noproxy "*" -fsS --max-time 5 --unix-socket "$TUNNEL_SOCKET" "http://localhost$1"; }
tunnel_poll_ok(){
  tunnel_http /health/control-plane |
    jq -e '.component=="control-plane" and (.details.last_success|type)=="string" and (.details.last_success|length)>0 and .details.consecutive_failures==0' >/dev/null
}
tunnel_wait_ready(){
  local deadline=$((SECONDS+90)) details
  # A bounded management wait, not a restriction on MCP calls or native
  # long polling. Native poll defaults remain unchanged.
  while [ "$SECONDS" -lt "$deadline" ]; do
    if systemctl is-active --quiet "$TUNNEL_SERVICE" &&
       tunnel_http /healthz >/dev/null 2>&1 &&
       tunnel_http /readyz >/dev/null 2>&1 &&
       tunnel_poll_ok 2>/dev/null; then return 0; fi
    if details="$(tunnel_http /health/control-plane 2>/dev/null)" &&
       jq -e '.details.http_status==401 or .details.http_status==403' >/dev/null <<<"$details"; then
      return 1
    fi
    sleep 2
  done
  return 1
}
tunnel_process_status(){
  local process live=unobserved ready=unobserved poll=unobserved details
  process="$(systemctl is-active "$TUNNEL_SERVICE" 2>/dev/null || true)"
  ui_detail 'Process' "$process"
  if tunnel_http /healthz >/dev/null 2>&1; then live=ok; fi
  if tunnel_http /readyz >/dev/null 2>&1; then ready=ok; fi
  ui_detail 'Tunnel liveness' "$live"
  ui_detail 'Tunnel readiness' "$ready"
  if details="$(tunnel_http /health/control-plane 2>/dev/null)"; then
    poll="$(jq -r '.state // "unknown"' <<<"$details")"
    ui_detail 'Last successful poll' "$(jq -r '.details.last_success // "not observed"' <<<"$details")"
    ui_detail 'Poll failures' "$(jq -r '.details.consecutive_failures // "unknown"' <<<"$details")"
    ui_detail 'Poll HTTP status' "$(jq -r '.details.http_status // "not observed"' <<<"$details")"
  fi
  ui_detail 'Polling' "$poll"
  ui_wrap '  ' 'Runtime upgrade advice and connection diagnostics: journalctl -u ai-server-agent-tunnel.service (raw HTTP logging is disabled).'
}
tunnel_status(){
  local id principal token auth=unobserved
  id="$(managed_get '.openai_tunnel.id')"
  if tunnel_pending; then warn "Tunnel recovery journal exists; use Repair to reconcile it."; fi
  [ -n "$id" ] || return 0
  principal="$(managed_get '.openai_tunnel.principal')"
  ui_section 'OpenAI Secure MCP Tunnel'
  ui_detail 'Tunnel ID' "$id"
  ui_detail 'MCP principal' "$principal"
  if tunnel_active; then
    tunnel_check_paths
    if token="$(tunnel_local_token)" &&
       tunnel_record_valid "$principal" "$token" &&
       tunnel_verify_local "$token"; then auth=ok; fi
    token=""
    ui_detail 'Local MCP bearer' "$auth"
  else
    ui_wrap '  ' 'Tunnel configuration is retained but not selected.'
  fi
  tunnel_process_status
}
tunnel_write_unit(){
  local id="$1" port="$2" stage
  tunnel_id_valid "$id" || return 1
  [[ "$port" =~ ^[0-9]+$ ]] && [ "$port" -ge 1024 ] && [ "$port" -le 65535 ] || return 1
  tunnel_unit_available || return 1
  tunnel_pin; tunnel_runtime_valid || return 1
  stage="$(mktemp "$TUNNEL_DIR/.unit.XXXXXXXX")" || return 1
  cat > "$stage" <<EOF_UNIT
$TUNNEL_MARKER
[Unit]
Description=AI Server Agent OpenAI Secure MCP Tunnel
Wants=network-online.target
BindsTo=ai-server-agent.service
PartOf=ai-server-agent.service
After=network-online.target ai-server-agent.service

[Service]
Type=simple
DynamicUser=yes
NoNewPrivileges=yes
PrivateTmp=yes
ProtectSystem=strict
ProtectHome=yes
RuntimeDirectory=ai-server-agent-tunnel
RuntimeDirectoryMode=0700
UMask=0077
LoadCredential=runtime-key:$TUNNEL_DIR/runtime-key
LoadCredential=local-authorization:$TUNNEL_DIR/local-authorization
ExecStartPre=/usr/bin/sha256sum -c $TUNNEL_PAYLOAD/SHA256SUMS
ExecStart=$TUNNEL_BIN run --control-plane.base-url=https://api.openai.com --control-plane.tunnel-id=$id --control-plane.api-key=file:\${CREDENTIALS_DIRECTORY}/runtime-key --mcp.server-url=url=http://127.0.0.1:$port/mcp,channel=main "--mcp.extra-headers=Authorization: file:\${CREDENTIALS_DIRECTORY}/local-authorization" "--mcp.discovery-extra-headers=Authorization: file:\${CREDENTIALS_DIRECTORY}/local-authorization" --mcp.oauth-discovery=disabled --mcp.startup-wait-timeout=60s --health.unix-socket=$TUNNEL_SOCKET --log.http-raw-unsafe=false
Restart=always
RestartSec=2

[Install]
WantedBy=multi-user.target ai-server-agent.service
EOF_UNIT
  atomic_install_file "$stage" "$TUNNEL_UNIT" root root 0644 || { rm -f "$stage"; return 1; }
  rm -f "$stage"
}
tunnel_local_token(){
  local value
  tunnel_secret_safe "$TUNNEL_DIR/local-authorization" || return 1
  value="$(cat "$TUNNEL_DIR/local-authorization")" || return 1
  [[ "$value" =~ ^Bearer\ [0-9a-f]{64}$ ]] || return 1
  printf '%s\n' "${value#Bearer }"
}
tunnel_verify_local(){
  local token="$1" port payload code out
  [[ "$token" =~ ^[0-9a-f]{64}$ ]] || return 1
  port="$(current_port)"
  [ "$(config_get listen_address)" = "127.0.0.1:$port" ] &&
    [ -z "$(config_get tls_cert_file)" ] || return 1
  payload='{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"ai-server-agent-manager","version":"1"}}}'
  code="$(curl -q --noproxy "*" -sS --max-time 10 -o /dev/null -w '%{http_code}' -X POST -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' --data "$payload" "http://127.0.0.1:$port/mcp")" || return 1
  [ "$code" = 401 ] || return 1
  out="$(mktemp "$TUNNEL_DIR/.probe.XXXXXXXX")" || return 1
  code="$(printf 'header = "Authorization: Bearer %s"\n' "$token" | curl -q --noproxy "*" --config - -sS --max-time 10 -o "$out" -w '%{http_code}' -X POST -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' --data "$payload" "http://127.0.0.1:$port/mcp")" || { rm -f "$out"; return 1; }
  if [ "$code" = 200 ] && grep -q '"name":"ai-server-agent"' "$out"; then rm -f "$out"; return 0; fi
  rm -f "$out"; return 1
}
tunnel_record_valid(){
  local principal="$1" token="$2" verifier
  tunnel_principal_valid "$principal" && [[ "$token" =~ ^[0-9a-f]{64}$ ]] || return 1
  verifier="$(printf '%s' "$token" | sha256sum | awk '{print $1}')" || return 1
  jq -e --arg id "$principal" --arg verifier "$verifier" \
    '[.credentials[] | select(.principal.id==$id and .principal.class=="direct" and .enabled==true and .verifier==$verifier)] | length==1' \
    "$CREDENTIAL_STORE" >/dev/null
}
tunnel_save_state(){
  local id="$1" principal="$2" port="$3" tmp
  tmp="$(mktemp "$TUNNEL_DIR/.managed.XXXXXXXX")" || return 1
  jq --arg id "$id" --arg principal "$principal" --argjson port "$port" \
    '.active_provider="openai-tunnel" | .port=$port | .openai_tunnel={id:$id,principal:$principal}' \
    "$MANAGED_STATE" > "$tmp" &&
    atomic_install_file "$tmp" "$MANAGED_STATE" root "$AGENT_USER" 0640 || { rm -f "$tmp"; return 1; }
  rm -f "$tmp"
}

# The historical installer can replace the core, units, wrapper and helpers
# independently before returning failure. Capture the small, exact installed
# lifecycle set together with the existing connection snapshot (no workspace
# or runtime-data backup). Recovery must not mix different installed versions.
tunnel_legacy_files(){
  printf '%s|%s\n' \
    agent "$RUNTIME_BINARY" \
    wrapper "$TUNNEL_MANAGER" \
    recovery-manage.sh "$LIB_DIR/manage.sh" \
    tunnel.sh "$LIB_DIR/tunnel.sh" \
    update.sh "$LIB_DIR/update.sh" \
    uninstall.sh "$LIB_DIR/uninstall.sh" \
    ensure-lifecycle-lock.sh "$LIB_DIR/ensure-lifecycle-lock.sh" \
    agent.service "$(dirname -- "$TUNNEL_UNIT")/ai-server-agent.service" \
    executor.service "$(dirname -- "$TUNNEL_UNIT")/ai-server-agent-executor.service" \
    install-state "$INSTALL_STATE"
}
tunnel_legacy_leaf_safe(){
  local path="$1" mode
  [ ! -L "$path" ] || return 1
  [ -e "$path" ] || return 0
  [ -f "$path" ] && [ "$(stat -c '%u:%g:%h' "$path")" = 0:0:1 ] || return 1
  mode="$(stat -c '%a' "$path")" || return 1
  [[ "$mode" =~ ^[0-7]{3}$ ]] && (( (8#$mode & 0022) == 0 ))
}
tunnel_legacy_path_safe(){
  local path="$1" parent
  [[ "$path" = /* ]] && [ "$(readlink -m -- "$path")" = "$path" ] || return 1
  parent="$(dirname -- "$path")"
  while [ "$parent" != / ]; do
    [ -d "$parent" ] && [ ! -L "$parent" ] &&
      [ "$(stat -c '%u' "$parent")" = 0 ] &&
      [ -z "$(find "$parent" -maxdepth 0 -perm /022 -print)" ] || return 1
    parent="$(dirname -- "$parent")"
  done
  tunnel_legacy_leaf_safe "$path"
}
tunnel_legacy_capture(){
  local stage="$1" name path
  while IFS='|' read -r name path; do
    tunnel_legacy_path_safe "$path" && [ -f "$path" ] || return 1
    # The journal directory is root-only. Preserve the actual safe file
    # modes, including operator-customized core unit permissions.
    cp -p -- "$path" "$stage/$name" || return 1
    cmp -s "$path" "$stage/$name" || return 1
  done < <(tunnel_legacy_files)
}
tunnel_legacy_snapshot_valid(){
  local name path
  while IFS='|' read -r name path; do
    [ -f "$TUNNEL_TXN/$name" ] && tunnel_legacy_leaf_safe "$TUNNEL_TXN/$name" || return 1
  done < <(tunnel_legacy_files)
}
tunnel_legacy_installation_matches(){
  local name path
  while IFS='|' read -r name path; do
    tunnel_legacy_path_safe "$path" &&
      cmp -s "$TUNNEL_TXN/$name" "$path" &&
      [ "$(stat -c '%a' "$path")" = "$(stat -c '%a' "$TUNNEL_TXN/$name")" ] || return 1
  done < <(tunnel_legacy_files)
}
tunnel_legacy_restore_installation(){
  local name path mode
  tunnel_legacy_snapshot_valid || return 1
  # Check every fixed destination before any replacement. Never follow or
  # take ownership of a foreign/symlinked installation path.
  while IFS='|' read -r name path; do
    tunnel_legacy_path_safe "$path" || return 1
  done < <(tunnel_legacy_files)
  while IFS='|' read -r name path; do
    mode="$(stat -c '%a' "$TUNNEL_TXN/$name")" || return 1
    if ! cmp -s "$TUNNEL_TXN/$name" "$path" || [ "$(stat -c '%a' "$path" 2>/dev/null)" != "$mode" ]; then
      atomic_install_file "$TUNNEL_TXN/$name" "$path" root root "0$mode" || return 1
      sync -f "$(dirname -- "$path")" || return 1
    fi
  done < <(tunnel_legacy_files)
  tunnel_legacy_installation_matches
}

tunnel_legacy_running_core(){
  local service pid
  for service in ai-server-agent.service ai-server-agent-executor.service; do
    pid="$(systemctl show -p MainPID --value "$service")" || return 1
    [[ "$pid" =~ ^[1-9][0-9]*$ ]] && cmp -s "$RUNTIME_BINARY" "/proc/$pid/exe" || return 1
  done
}

# Local-only durable rollback snapshot. No remote OpenAI object is changed.
# Capture fixed paths only. A committed phase can be finalized after a crash.
tunnel_snapshot(){ (
  set -Eeuo pipefail
  local stage name source active=no enabled=no
  tunnel_pending && die "An unfinished Tunnel transaction exists. Run Repair first."
  tunnel_cleanup_finalized || die "Could not remove the prior finalized Tunnel snapshot."
  tunnel_unit_available || die "The Tunnel service name is already occupied."
  runtime_config_safe; runtime_binary_safe; validate_credential_store_file
  [ -f "$MANAGED_STATE" ] && [ ! -L "$MANAGED_STATE" ] &&
    [ "$(stat -c '%u:%G:%a' "$MANAGED_STATE")" = "0:$AGENT_USER:640" ] ||
    die "Unsafe managed connection state."
  stage="$(mktemp -d "$CONTROL_DIR/.tunnel-txn.XXXXXXXX")"
  trap 'rm -rf -- "$stage"' EXIT
  for name in config credentials managed unit runtime-key local-authorization; do
    case "$name" in
      config) source="$CONFIG_FILE";;
      credentials) source="$CREDENTIAL_STORE";;
      managed) source="$MANAGED_STATE";;
      unit) source="$TUNNEL_UNIT";;
      *) source="$TUNNEL_DIR/$name";;
    esac
    if [ -f "$source" ]; then install -o root -g root -m 0600 "$source" "$stage/$name"; fi
  done
  if tunnel_unit_owned; then
    systemctl is-active --quiet "$TUNNEL_SERVICE" && active=yes || true
    systemctl is-enabled --quiet "$TUNNEL_SERVICE" && enabled=yes || true
  fi
  printf '%s\n' "$active" > "$stage/was-active"
  printf '%s\n' "$enabled" > "$stage/was-enabled"
  printf '%s\n' "$1" > "$stage/kind"
  printf 'prepared\n' > "$stage/phase"
  chmod 0600 "$stage/"*
  if [ "$1" = legacy ]; then
    tunnel_legacy_capture "$stage" || die "Could not snapshot the exact prior installed lifecycle; no downgrade started."
  fi
  sync -f "$stage"
  mv -T "$stage" "$TUNNEL_TXN"
  sync -f "$CONTROL_DIR"
  trap - EXIT
); }
tunnel_snapshot_valid(){
  local name
  [ -d "$TUNNEL_TXN" ] && [ ! -L "$TUNNEL_TXN" ] &&
    [ "$(stat -c '%u:%g:%a' "$TUNNEL_TXN")" = 0:0:700 ] || return 1
  for name in config credentials managed was-active was-enabled kind phase; do tunnel_secret_safe "$TUNNEL_TXN/$name" || return 1; done
  for name in unit runtime-key local-authorization; do
    if [ -e "$TUNNEL_TXN/$name" ] || [ -L "$TUNNEL_TXN/$name" ]; then
      tunnel_secret_safe "$TUNNEL_TXN/$name" || return 1
    fi
  done
  case "$(cat "$TUNNEL_TXN/phase")" in prepared|committed) ;; *) return 1;; esac
  case "$(cat "$TUNNEL_TXN/kind")" in configure|resume|switch|legacy) ;; *) return 1;; esac
  case "$(cat "$TUNNEL_TXN/was-active"):$(cat "$TUNNEL_TXN/was-enabled")" in yes:yes|yes:no|no:yes|no:no) ;; *) return 1;; esac
  if [ -e "$TUNNEL_TXN/unit" ]; then grep -Fxq "$TUNNEL_MARKER" "$TUNNEL_TXN/unit" || return 1; fi
  if [ "$(cat "$TUNNEL_TXN/kind")" = legacy ]; then tunnel_legacy_snapshot_valid || return 1; fi
}
tunnel_cleanup_finalized(){
  local retired="$CONTROL_DIR/.openai-tunnel-finalized"
  if [ -e "$retired" ] || [ -L "$retired" ]; then
    [ -d "$retired" ] && [ ! -L "$retired" ] &&
      [ "$(stat -c '%u:%g:%a' "$retired")" = 0:0:700 ] || return 1
    rm -rf -- "$retired" || return 1
    sync -f "$CONTROL_DIR" || return 1
  fi
}
tunnel_finalize(){
  tunnel_snapshot_valid && tunnel_cleanup_finalized || return 1
  # Rename is the transaction's finalization boundary. A crash during
  # cleanup cannot leave a half-deleted active journal.
  mv -T "$TUNNEL_TXN" "$CONTROL_DIR/.openai-tunnel-finalized" || return 1
  sync -f "$CONTROL_DIR" || return 1
  tunnel_cleanup_finalized || warn "Finalized Tunnel snapshot cleanup remains pending; its root-only contents will be removed at the next reconciliation."
}
tunnel_commit(){
  local stage
  tunnel_snapshot_valid || return 1
  stage="$(mktemp "$TUNNEL_TXN/.phase.XXXXXXXX")" || return 1
  printf 'committed\n' > "$stage" && chmod 0600 "$stage" &&
    mv -fT "$stage" "$TUNNEL_TXN/phase" && sync -f "$TUNNEL_TXN" &&
    tunnel_finalize
}
tunnel_restore(){
  tunnel_snapshot_valid || { warn "Unsafe Tunnel rollback snapshot; retained for manual inspection."; return 1; }
  if [ "$(cat "$TUNNEL_TXN/phase")" = committed ]; then tunnel_finalize; return; fi
  # Cloudflare owns its own remote transaction; do not overwrite it.
  if [ -e "$CF_TXN_STATE" ] || [ -L "$CF_TXN_STATE" ]; then
    warn "Reconcile the Cloudflare transaction before recovering Tunnel connection state."; return 1
  fi
  local name dest group mode changed=no token kind
  kind="$(cat "$TUNNEL_TXN/kind")"
  tunnel_stop_owned || return 1
  # A failed historical install may have changed both the executable and
  # its lifecycle owner. Restore the exact prior installation BEFORE
  # validating its configuration or allowing the Tunnel to run again.
  if [ "$kind" = legacy ]; then
    tunnel_legacy_restore_installation ||
      { warn "Prior installed lifecycle was not restored; Tunnel remains suspended and the recovery journal is retained."; return 1; }
  fi
  "$RUNTIME_BINARY" -config "$TUNNEL_TXN/config" validate-config >/dev/null &&
    "$RUNTIME_BINARY" -config "$TUNNEL_TXN/config" validate-credential-store "$TUNNEL_TXN/credentials" >/dev/null ||
    { warn "Current core cannot validate prior Tunnel configuration/credentials."; return 1; }
  for name in config credentials managed; do
    case "$name" in config) dest="$CONFIG_FILE";; credentials) dest="$CREDENTIAL_STORE";; managed) dest="$MANAGED_STATE";; esac
    if ! cmp -s "$TUNNEL_TXN/$name" "$dest"; then
      [ "$name" = managed ] || changed=yes
      atomic_install_file "$TUNNEL_TXN/$name" "$dest" root "$AGENT_USER" 0640 || return 1
    fi
  done
  for name in runtime-key local-authorization unit; do
    group=root; mode=0600
    if [ "$name" = unit ]; then dest="$TUNNEL_UNIT"; mode=0644; else dest="$TUNNEL_DIR/$name"; fi
    if [ -f "$TUNNEL_TXN/$name" ]; then
      if [ "$name" = unit ]; then
        atomic_install_file "$TUNNEL_TXN/$name" "$dest" root "$group" "$mode" || return 1
      else
        install -o root -g root -m 0600 "$TUNNEL_TXN/$name" "$TUNNEL_TXN/.restore-$name" &&
          mv -fT "$TUNNEL_TXN/.restore-$name" "$dest" || return 1
      fi
    else
      rm -f -- "$dest" || return 1
    fi
  done
  systemctl daemon-reload || return 1
  if [ "$kind" = legacy ]; then
    # The historical installer may have started another binary or changed
    # the loaded units even if a previous recovery already restored files.
    # Restart both core services against the exact restored installation.
    restart_and_verify_local && tunnel_legacy_installation_matches || return 1
    tunnel_legacy_running_core || return 1
  elif [ "$changed" = yes ] || ! systemctl is-active --quiet ai-server-agent.service || ! credential_health; then
    credential_restart_and_wait || return 1
  fi
  systemctl is-active --quiet ai-server-agent.service &&
    systemctl is-active --quiet ai-server-agent-executor.service && credential_health || return 1
  if [ "$(cat "$TUNNEL_TXN/was-enabled")" = yes ]; then systemctl enable "$TUNNEL_SERVICE" || return 1; fi
  if [ "$(cat "$TUNNEL_TXN/was-active")" = yes ]; then
    if token="$(tunnel_local_token)" && tunnel_verify_local "$token"; then
      token=""
      if systemctl start "$TUNNEL_SERVICE"; then
        tunnel_wait_ready || warn "Prior local state restored; upstream Tunnel readiness/polling is not verified. Use configure-openai-tunnel to replace an invalid key."
      else
        warn "Prior local state restored; Tunnel did not start. Use Repair or reconfigure."
      fi
    else
      warn "Prior local state restored, but its Tunnel bearer is not valid. Explicit reconfiguration is required; the Tunnel was not started."
    fi
  fi
  tunnel_finalize
}
tunnel_exit(){
  local rc=$?
  trap - EXIT
  set +e
  if tunnel_pending; then
    local phase=unknown
    if tunnel_snapshot_valid; then phase="$(cat "$TUNNEL_TXN/phase")"; fi
    if ! tunnel_restore; then warn "Tunnel recovery is incomplete; protected snapshot retained at $TUNNEL_TXN."; rc=1
    elif [ "$phase" = committed ]; then log "Committed Tunnel transaction finalized."
    else warn "Prior local connection state restored and verified."; fi
  fi
  exit "$rc"
}
tunnel_start_verify(){
  local id="$1" port="$2" token="$3"
  tunnel_verify_local "$token" || die "Local MCP authentication/initialize was not verified."
  tunnel_write_unit "$id" "$port" || die "Could not stage the protected Tunnel service."
  systemctl daemon-reload || die "Could not reload the generated Tunnel unit."
  if ! systemctl enable --now "$TUNNEL_SERVICE"; then
    tunnel_process_status
    die "Could not activate the generated Tunnel unit. Inspect its native systemd diagnostics."
  fi
  if ! tunnel_wait_ready; then
    tunnel_process_status
    die "Tunnel readiness or a successful OpenAI poll was not verified. Check Tunnel ID, Runtime API key, permissions and outbound HTTPS."
  fi
}
configure_openai_tunnel(){ (
  set -Eeuo pipefail
  acquire_management_lock
  tunnel_pending && die "Run Repair to reconcile the unfinished Tunnel transaction."
  [ ! -e "$CF_TXN_STATE" ] && [ ! -L "$CF_TXN_STATE" ] || die "Reconcile the Cloudflare transaction before changing connections."
  tunnel_check_paths
  tunnel_unit_available || die "Tunnel service name is already occupied."
  validate_credential_store_file
  local id port key="" token="" principal previous_id stage verifier created now
  previous_id="$(managed_get '.openai_tunnel.id')"
  id="${AI_SERVER_AGENT_TUNNEL_ID:-}"
  [ -n "$id" ] || id="$(prompt_value 'OpenAI Tunnel ID' "$previous_id")"
  tunnel_id_valid "$id" || die "Invalid OpenAI Tunnel ID; enter the full ID returned by OpenAI."
  port="$(current_port)"
  [[ "$port" =~ ^[0-9]+$ ]] && [ "$port" -ge 1024 ] && [ "$port" -le 65535 ] || die "Current local MCP port is invalid."
  ui_wrap '' 'Create/select the Tunnel in OpenAI Platform. Use a restricted Runtime API key with Tunnels Read and Use (not an Admin key).'
  if [ -n "${AI_SERVER_AGENT_TUNNEL_KEY_FILE:-}" ]; then
    tunnel_input_file_safe "$AI_SERVER_AGENT_TUNNEL_KEY_FILE" || die "Runtime API key input file must be an absolute, root-owned, regular 0600 file under protected root-owned directories."
    key="$(cat "$AI_SERVER_AGENT_TUNNEL_KEY_FILE")"
  elif ui_has_interactive_tty; then
    printf 'Runtime API key (hidden; blank keeps existing key, b=cancel): ' >/dev/tty
    IFS= read -r -s key </dev/tty || return 20
    printf '\n' >/dev/tty
    if ui_cancel_requested "$key"; then return 20; fi
  fi
  if [ -z "$key" ] && [ "$id" = "$previous_id" ] && tunnel_secret_safe "$TUNNEL_DIR/runtime-key"; then
    key="$(cat "$TUNNEL_DIR/runtime-key")"
  fi
  [ -n "$key" ] && [[ ! "$key" =~ [[:space:][:cntrl:]] ]] ||
    die "A nonempty Runtime API key without whitespace or control characters is required."
  if ui_has_interactive_tty && ! confirm "Activate OpenAI Tunnel using local MCP port $port? The Agent may restart if topology or credentials change." no; then return 20; fi
  tunnel_safe_paths
  tunnel_pin
  tunnel_snapshot configure
  trap tunnel_exit EXIT
  tunnel_stop_owned || die "Could not stop the previous owned Tunnel service."
  tunnel_install_runtime
  stage="$TUNNEL_TXN/new-key"
  (umask 077; printf '%s\n' "$key" > "$stage")
  key=""
  mv -fT "$stage" "$TUNNEL_DIR/runtime-key"
  principal="$(managed_get '.openai_tunnel.principal')"
  if ! tunnel_principal_valid "$principal"; then
    # Generate a service-owned identity without adopting an operator's
    # existing named credential.
    while true; do
      principal="direct-openai-tunnel-$(od -An -N8 -tx1 /dev/urandom | tr -d ' \n')"
      if ! jq -e --arg id "$principal" '.credentials[] | select(.principal.id==$id)' "$CREDENTIAL_STORE" >/dev/null; then break; fi
    done
  fi
  token="$(tunnel_local_token || true)"
  local changed=no
  if ! tunnel_record_valid "$principal" "$token"; then
    token="$(random_mcp_token)"
    verifier="$(printf '%s' "$token" | sha256sum | awk '{print $1}')"
    now="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
    stage="$TUNNEL_TXN/new-credential"
    (umask 077; : > "$stage")
    credential_stage_record "$principal" "$verifier" "$now" "$stage"
    chmod 0600 "$stage"
    "$RUNTIME_BINARY" -config "$CONFIG_FILE" validate-credential-store "$stage" >/dev/null
    atomic_install_file "$stage" "$CREDENTIAL_STORE" root "$AGENT_USER" 0640
    printf 'Bearer %s\n' "$token" > "$stage"
    mv -fT "$stage" "$TUNNEL_DIR/local-authorization"
    changed=yes
  fi
  if [ "$(config_get listen_address)" != "127.0.0.1:$port" ] || [ -n "$(config_get tls_cert_file)" ]; then
    write_config local "$port" "" ""
    changed=yes
  fi
  if [ "$changed" = yes ]; then credential_restart_and_wait || die "Local Agent activation failed."; fi
  tunnel_start_verify "$id" "$port" "$token"
  token=""
  tunnel_save_state "$id" "$principal" "$port"
  tunnel_commit
  trap - EXIT
  ui_notice success 'OpenAI Tunnel ready; authenticated local MCP and successful OpenAI polling verified.'
  ui_wrap '  ' 'Use ChatGPT / MCP client setup for connection instructions.'
); }

tunnel_resume(){ (
  set -Eeuo pipefail
  acquire_management_lock
  tunnel_active || return 0
  tunnel_safe_paths
  if tunnel_pending; then tunnel_restore || die "Tunnel recovery remains incomplete."; fi
  tunnel_active || return 0
  local id principal token port
  id="$(managed_get '.openai_tunnel.id')"; principal="$(managed_get '.openai_tunnel.principal')"
  tunnel_id_valid "$id" && tunnel_principal_valid "$principal" &&
    tunnel_secret_safe "$TUNNEL_DIR/runtime-key" || die "Incomplete Tunnel configuration. Run configure-openai-tunnel."
  token="$(tunnel_local_token)" || die "Missing local Tunnel credential; explicitly reconfigure."
  tunnel_record_valid "$principal" "$token" || die "Tunnel local credential was revoked or changed. Explicitly reconfigure; Repair does not re-enable revoked access."
  tunnel_verify_local "$token" || die "Local authenticated MCP is unhealthy or no longer loopback HTTP."
  port="$(current_port)"
  tunnel_snapshot resume
  trap tunnel_exit EXIT
  tunnel_stop_owned
  tunnel_install_runtime
  tunnel_start_verify "$id" "$port" "$token"
  token=""
  tunnel_save_state "$id" "$principal" "$port"
  tunnel_commit
  trap - EXIT
); }

# Called only after an operator has committed to changing connection mode.
# Other connection functions retain their own configuration/remote rollback.
tunnel_switch_begin(){
  tunnel_pending && die "An unfinished Tunnel transaction exists. Run Repair first."
  tunnel_active || return 0
  tunnel_safe_paths
  tunnel_snapshot switch
  if ! tunnel_stop_owned; then
    tunnel_restore || warn "Prior Tunnel recovery is unverified."
    die "Could not stop the owned Tunnel before switching connections."
  fi
}
tunnel_switch_finish(){
  if tunnel_pending; then
    tunnel_snapshot_valid && [ "$(cat "$TUNNEL_TXN/kind")" = switch ] || return 1
    tunnel_commit
  fi
}
tunnel_switch_recover(){
  if tunnel_pending; then
    tunnel_snapshot_valid && [ "$(cat "$TUNNEL_TXN/kind")" = switch ] || return 1
    [ ! -e "$CF_TXN_STATE" ] && [ ! -L "$CF_TXN_STATE" ] || return 1
    if tunnel_active; then tunnel_restore; else tunnel_commit; fi
  fi
}
tunnel_switch_exit(){
  local rc=$?
  trap - EXIT
  set +e
  if ! tunnel_switch_recover; then warn "Tunnel switch recovery is incomplete; protected snapshot retained."; rc=1; fi
  exit "$rc"
}
tunnel_legacy_prepare(){
  acquire_management_lock
  tunnel_pending && die "An unfinished Tunnel transaction exists. Run Repair first."
  if ! tunnel_active && [ ! -e "$TUNNEL_UNIT" ] && [ ! -L "$TUNNEL_UNIT" ]; then return 0; fi
  tunnel_safe_paths
  tunnel_snapshot legacy
  if ! tunnel_stop_owned; then tunnel_restore || true; die "Could not stop Tunnel before downgrade."; fi
  rm -f -- "$TUNNEL_UNIT"
  systemctl daemon-reload
  if tunnel_active; then save_local_state "$(current_port)"; fi
  log "Owned Tunnel stopped for pre-Tunnel rollback. Protected configuration retained; Agent is local/private."
}
tunnel_legacy_commit(){
  acquire_management_lock
  if tunnel_pending; then tunnel_snapshot_valid && [ "$(cat "$TUNNEL_TXN/kind")" = legacy ] || return 1; tunnel_commit; fi
}
tunnel_recover(){
  acquire_management_lock
  tunnel_cleanup_finalized || return 1
  if tunnel_pending; then
    tunnel_safe_paths
    tunnel_snapshot_valid || die "Unsafe Tunnel recovery snapshot."
    if [ "$(cat "$TUNNEL_TXN/kind")" = switch ]; then tunnel_switch_recover; else tunnel_restore; fi
  fi
}
