#!/usr/bin/env bash
# Root-owned *temporary* lifecycle fixture; no real systemd, Agent,
# OpenAI account, /etc, or host networking mutations. Run on a disposable
# CI runner as root, or within an unprivileged root-mapped user namespace.
set -Eeuo pipefail
[ "$(id -u)" = 0 ] || { echo 'Run with fixture-local root (e.g. unshare -Ur bash tests/openai_tunnel.sh).' >&2; exit 2; }
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
export AI_SERVER_AGENT_MANAGE_LIBRARY_ONLY=1
source "$ROOT/manage.sh"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
AGENT_USER=root
CONFIG_DIR="$TMP/config"; CONTROL_DIR="$CONFIG_DIR/control"; CONFIG_FILE="$CONFIG_DIR/config.json"
MANAGED_STATE="$CONFIG_DIR/managed.json"; CREDENTIAL_STORE="$CONFIG_DIR/mcp-credentials.json"
CF_TXN_STATE="$CONTROL_DIR/cloudflare-transaction.json"; LIB_DIR="$TMP/lib"
TUNNEL_DIR="$CONTROL_DIR/openai-tunnel"; TUNNEL_TXN="$CONTROL_DIR/openai-tunnel-transaction"
TUNNEL_LIB="$LIB_DIR/openai-tunnel"; TUNNEL_UNIT="$TMP/systemd/ai-server-agent-tunnel.service"
TUNNEL_SOCKET="$TMP/health.sock"; RUNTIME_BINARY="$TMP/fake-agent"
printf '#!/bin/sh\nexit 0\n' > "$RUNTIME_BINARY"; chmod 755 "$RUNTIME_BINARY"
mkdir -m 700 "$CONFIG_DIR" "$CONTROL_DIR" "$LIB_DIR" "$TMP/systemd"
printf '{"listen_address":"127.0.0.1:43210","tls_cert_file":"","tls_key_file":""}\n' > "$CONFIG_FILE"
printf '{"active_provider":"local","port":43210,"cloudflare":{"zone_id":"unrelated"}}\n' > "$MANAGED_STATE"
printf '{"version":1,"credentials":[{"principal":{"id":"direct-default","class":"direct","name":"direct/default"},"enabled":true,"verifier":"existing-verifier"}]}\n' > "$CREDENTIAL_STORE"
chmod 640 "$CONFIG_FILE" "$MANAGED_STATE" "$CREDENTIAL_STORE"
# Verify the real file-mode and symlink predicates, including an untrusted
# parent on the input path. The positive input fixture lives beneath /tmp;
# override only the parent-policy boundary when supplying that test file.
printf 'synthetic-runtime-key\n' > "$TMP/key"
chmod 600 "$TMP/key"
tunnel_secret_safe "$TMP/key"
chmod 644 "$TMP/key"
! tunnel_secret_safe "$TMP/key"
chmod 600 "$TMP/key"
ln -s "$TMP/key" "$TMP/link"
! tunnel_secret_safe "$TMP/link"
ln "$TMP/key" "$TMP/hardlink"
! tunnel_secret_safe "$TMP/key"
rm "$TMP/hardlink"
! tunnel_input_file_safe "$TMP/key"
tunnel_input_file_safe(){ [ "$1" = "$TMP/key" ] && tunnel_secret_safe "$1"; }
acquire_management_lock(){ :; }
ui_has_interactive_tty(){ return 1; }
credential_health(){ :; }
credential_restart_and_wait(){ echo 'agent-restart' >> "$TMP/events"; }
tunnel_verify_local(){ [[ "$1" =~ ^[0-9a-f]{64}$ ]] && [ "$(config_get listen_address)" = "127.0.0.1:43210" ]; }
# Use the real unit generator, state, credential transaction and rollback
# with a deterministic synthetic executable; separately qualify the actual
# official archive, executable and network protocol in the native test.
tunnel_pin(){
  TUNNEL_ARCH=fixture; TUNNEL_PAYLOAD="$TUNNEL_LIB/fixture"; TUNNEL_BIN="$TUNNEL_PAYLOAD/tunnel-client-runtime"
  TUNNEL_BIN_SHA="$(printf '#!/bin/sh\nexit 0\n' | sha256sum | awk '{print $1}')"
}
tunnel_install_runtime(){
  tunnel_pin
  mkdir -p -m 755 "$TUNNEL_PAYLOAD"
  printf '#!/bin/sh\nexit 0\n' > "$TUNNEL_BIN"
  chmod 755 "$TUNNEL_BIN"
  printf '%s  %s\n' "$TUNNEL_BIN_SHA" "$TUNNEL_BIN" > "$TUNNEL_PAYLOAD/SHA256SUMS"
  chmod 644 "$TUNNEL_PAYLOAD/SHA256SUMS"
  tunnel_runtime_valid
}
systemctl(){
  printf '%s\n' "$*" >> "$TMP/events"
  case "$1:${2:-}" in
    show:-p)
      case "$3" in
        FragmentPath) if [ -f "$TUNNEL_UNIT" ]; then printf '%s\n' "$TUNNEL_UNIT"; fi ;;
        LoadState) if [ -f "$TUNNEL_UNIT" ] || [ -e "$TMP/transient" ]; then echo loaded; else echo not-found; fi ;;
        MainPID) if [ -e "$TMP/active" ]; then echo 12345; else echo 0; fi ;;
        ControlPID) echo 0 ;;
        Job) if [ -e "$TMP/queued" ]; then echo 123; fi ;;
        ActiveState) if [ -e "$TMP/active" ]; then echo active; else echo inactive; fi ;;
        *) return 1 ;;
      esac ;;
    is-active:--quiet) if [ "$3" = "$TUNNEL_SERVICE" ]; then [ -e "$TMP/active" ]; else return 0; fi ;;
    is-active:*) if [ -e "$TMP/active" ]; then echo active; else echo inactive; return 3; fi ;;
    is-enabled:--quiet) [ -e "$TMP/enabled" ] ;;
    is-enabled:*) if [ -e "$TMP/enabled" ]; then echo enabled; else echo disabled; return 1; fi ;;
    disable:*) rm -f "$TMP/enabled" ;;
    stop:*) [ ! -e "$TMP/bad-setting" ] || return 5; rm -f "$TMP/active" "$TMP/queued" ;;
    enable:--now) touch "$TMP/active" "$TMP/enabled" ;;
    enable:*) touch "$TMP/enabled" ;;
    start:*) touch "$TMP/active" ;;
    daemon-reload:*) : ;;
    *) return 1 ;;
  esac
}
tunnel_wait_ready(){
  if [ -e "$TMP/fail-next" ]; then rm "$TMP/fail-next"; return 1; fi
  [ -e "$TMP/active" ]
}
tunnel_process_status(){ :; }
export AI_SERVER_AGENT_TUNNEL_ID=tunnel_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
export AI_SERVER_AGENT_TUNNEL_KEY_FILE="$TMP/key"
# Reject foreign same-name units without touching config or service.
printf 'external unit\n' > "$TUNNEL_UNIT"; chmod 644 "$TUNNEL_UNIT"
if (configure_openai_tunnel) > "$TMP/foreign.log" 2>&1; then echo 'foreign unit adopted' >&2; exit 1; fi
grep -Fxq 'external unit' "$TUNNEL_UNIT"
rm "$TUNNEL_UNIT"
touch "$TMP/transient"
if (configure_openai_tunnel) > "$TMP/foreign.log" 2>&1; then echo 'foreign transient unit adopted' >&2; exit 1; fi
rm "$TMP/transient"

configure_openai_tunnel > "$TMP/configure.log"
tunnel_active
[ ! -e "$TUNNEL_TXN" ]
[ -e "$TMP/active" ] && [ -e "$TMP/enabled" ]
tunnel_secret_safe "$TUNNEL_DIR/runtime-key"
tunnel_secret_safe "$TUNNEL_DIR/local-authorization"
principal="$(managed_get '.openai_tunnel.principal')"; token="$(tunnel_local_token)"
tunnel_record_valid "$principal" "$token"
jq -e '.credentials[] | select(.principal.id=="direct-default" and .verifier=="existing-verifier" and .enabled==true)' "$CREDENTIAL_STORE" >/dev/null
jq -e '.cloudflare.zone_id=="unrelated" and .port==43210' "$MANAGED_STATE" >/dev/null
grep -qF -- '--mcp.server-url=url=http://127.0.0.1:43210/mcp,channel=main' "$TUNNEL_UNIT"
grep -qF -- '--health.unix-socket=' "$TUNNEL_UNIT"
grep -qF -- 'DynamicUser=yes' "$TUNNEL_UNIT"
grep -qF -- 'LoadCredential=local-authorization:' "$TUNNEL_UNIT"
grep -qF -- 'LoadCredential=runtime-key:' "$TUNNEL_UNIT"
grep -qF -- 'file:${CREDENTIALS_DIRECTORY}/runtime-key' "$TUNNEL_UNIT"
grep -qF -- 'file:${CREDENTIALS_DIRECTORY}/local-authorization' "$TUNNEL_UNIT"
! grep -qF -- 'file:%d/' "$TUNNEL_UNIT"
# A parser-rejected, never-loaded unit cannot be stopped on systemd 249.
# Still prove no running/queued process and disabled state before cleanup.
rm -f "$TMP/active"
touch "$TMP/bad-setting"
tunnel_stop_owned
[ ! -e "$TMP/enabled" ]
touch "$TMP/queued"
if tunnel_stop_owned; then echo 'queued stop incorrectly accepted' >&2; exit 1; fi
rm "$TMP/bad-setting"
tunnel_stop_owned
[ ! -e "$TMP/queued" ]
systemctl enable --now "$TUNNEL_SERVICE"
! grep -qF -- 'synthetic-runtime-key' "$TUNNEL_UNIT" "$MANAGED_STATE" "$CREDENTIAL_STORE" "$TMP/configure.log"
! grep -qF -- "$token" "$TUNNEL_UNIT" "$MANAGED_STATE" "$CREDENTIAL_STORE" "$TMP/configure.log"
[ "$(grep -c '^agent-restart$' "$TMP/events")" = 1 ]
# Reconfigure same binding and repair without rotating/restarting core.
unset AI_SERVER_AGENT_TUNNEL_KEY_FILE
configure_openai_tunnel > /dev/null
tunnel_resume
[ "$token" = "$(tunnel_local_token)" ]
[ "$(grep -c '^agent-restart$' "$TMP/events")" = 1 ]
# New key fails first poll; restore old exact local bytes and service.
cp "$MANAGED_STATE" "$TMP/managed.before"; cp "$CREDENTIAL_STORE" "$TMP/credentials.before"; cp "$TUNNEL_UNIT" "$TMP/unit.before"
printf 'synthetic-replacement-key\n' > "$TMP/key"
export AI_SERVER_AGENT_TUNNEL_KEY_FILE="$TMP/key"
touch "$TMP/fail-next"
if (configure_openai_tunnel) > "$TMP/failure.log" 2>&1; then echo 'unexpected activation success' >&2; exit 1; fi
cmp "$TMP/managed.before" "$MANAGED_STATE"
cmp "$TMP/credentials.before" "$CREDENTIAL_STORE"
cmp "$TMP/unit.before" "$TUNNEL_UNIT"
grep -Fxq 'synthetic-runtime-key' "$TUNNEL_DIR/runtime-key"
[ "$token" = "$(tunnel_local_token)" ]
[ -e "$TMP/active" ] && [ ! -e "$TUNNEL_TXN" ]
# Explicit switch preserves protected config and stops only owned unit.
tunnel_switch_begin
[ ! -e "$TMP/active" ]
save_local_state 43210
tunnel_switch_finish
! tunnel_active
[ -e "$TUNNEL_DIR/runtime-key" ] && [ ! -e "$TUNNEL_TXN" ]
# Explicit selection reuses the named credential; revoked bearer is
# never implicitly reinstated by Repair.
unset AI_SERVER_AGENT_TUNNEL_KEY_FILE
configure_openai_tunnel > /dev/null
[ "$principal" = "$(managed_get '.openai_tunnel.principal')" ]
jq --arg id "$principal" '(.credentials[] | select(.principal.id==$id)).enabled=false' "$CREDENTIAL_STORE" > "$TMP/revoked"
install -m 640 "$TMP/revoked" "$CREDENTIAL_STORE"
if (tunnel_resume) >/dev/null 2>&1; then echo 'repair reenabled revoked credential' >&2; exit 1; fi
! tunnel_record_valid "$principal" "$token"
configure_openai_tunnel >/dev/null
[ "$token" != "$(tunnel_local_token)" ]
# Pre-Tunnel rollback removes only owned unit; retain protected secrets.
tunnel_legacy_prepare
[ ! -e "$TUNNEL_UNIT" ] && [ ! -e "$TMP/active" ] && ! tunnel_active
[ -e "$TUNNEL_DIR/runtime-key" ] && [ -e "$TUNNEL_TXN" ]
tunnel_legacy_commit
[ ! -e "$TUNNEL_TXN" ]
echo 'PASS managed Tunnel fixture: secret modes, foreign unit refusal, credential isolation/reuse, unit, failed activation rollback, switch, revoked credential, legacy downgrade'
