#!/usr/bin/env bash
set -Eeuo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
export AI_SERVER_AGENT_MANAGE_LIBRARY_ONLY=1
# shellcheck source=../manage.sh
source "$ROOT/manage.sh"
# Preserve the exact production function before the regular fixture replaces it.
production_restart_helper="$(declare -f restart_and_verify_local)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
CONFIG_DIR="$TMP"
CONFIG_FILE="$TMP/config.json"
CF_TXN_STATE="$TMP/cloudflare-transaction.json"
RUNTIME_BINARY="${ASA_RUNTIME_TEST_BINARY:-$TMP/ai-server-agent}"
AGENT_USER="$(id -gn)"
fail(){ echo "FAIL: $*" >&2; exit 1; }

cat > "$CONFIG_FILE" <<'JSON'
{
  "listen_address":"127.0.0.1:3210",
  "mcp_path":"/mcp",
  "health_path":"/healthz",
  "auth_mode":"bearer",
  "bearer_token_file":"/tmp/nonexistent-test-token",
  "executor_socket":"/tmp/nonexistent-executor.sock",
  "executor_token_file":"/tmp/nonexistent-executor.token",
  "state_dir":"/tmp/no-state",
  "workspace_dir":"/tmp/no-workspace",
  "worker_user":"aiworker",
  "agent_user":"aiagent"
}
JSON
chmod 0640 "$CONFIG_FILE"
if [ -n "${ASA_RUNTIME_TEST_BINARY:-}" ]; then
  test -x "$RUNTIME_BINARY"
else
  go build -o "$RUNTIME_BINARY" ./cmd/ai-server-agent
fi

# Sandbox-only overrides: do not acquire a host root lock, restart host
# services or change real host ownership in unprivileged regression tests.
runtime_config_safe(){ [ -f "$CONFIG_FILE" ] && [ ! -L "$CONFIG_FILE" ]; }
runtime_binary_safe(){ [ -x "$RUNTIME_BINARY" ]; }
acquire_management_lock(){ :; }
chown(){ :; }
restart_and_verify_local(){
  echo restart >> "$TMP/restarts"
  [ ! -e "$TMP/force_all_restarts_fail" ] && [ "$(jq -r '.runtime.http_idle_timeout_seconds // 90' "$CONFIG_FILE")" != 999 ]
}
default="$(runtime_show)"
grep -Fq 'Runtime settings' <<<"$default" || fail 'runtime settings heading missing'
grep -Fq 'http_idle_timeout_seconds=90 seconds' <<<"$default" || fail 'legacy default is wrong'
grep -Fq 'text_fallback_bytes=32768 bytes' <<<"$default" || fail 'text fallback default is wrong'
grep -Fq 'worker_command_slots=0 slots' <<<"$default" || fail 'automatic worker concurrency default missing'
grep -Fq 'persistent_task_slots=6 tasks' <<<"$default" || fail 'default persistent task concurrency missing'
grep -Fq 'persistent_service_slots=3 services' <<<"$default" || fail 'default persistent service concurrency missing'
grep -Fq 'stdio_session_slots=8 sessions' <<<"$default" || fail 'default shared session capacity missing'
grep -Fq 'browser_concurrent_slots=2 browsers' <<<"$default" || fail 'default Browser concurrency capacity missing'
grep -Fq '  Range   : 0..64 slots' <<<"$default" || fail 'worker concurrency range missing'
grep -Fq '  Range   : 1..64 tasks' <<<"$default" || fail 'task concurrency range missing'
grep -Fq '  Range   : 1..64 services' <<<"$default" || fail 'service concurrency range missing'
grep -Fq '  Range   : 1..64 sessions' <<<"$default" || fail 'session concurrency range missing'
grep -Fq '  Default : 90 seconds' <<<"$default" || fail 'default value is not visually separated'
grep -Fq '  Range   : 10..3600 seconds' <<<"$default" || fail 'supported range is not visually separated'
grep -Fq '  Applies : Agent + Executor restart required' <<<"$default" || fail 'restart requirement is not explicit'
grep -Fq '  Purpose : Idle HTTP keep-alive timeout;' <<<"$default" || fail 'setting purpose is not clearly labeled'
if grep -Fq '(default=' <<<"$default"; then fail 'legacy dense single-line metadata still rendered'; fi
if awk 'length($0) > 100 { bad=1 } END { exit bad ? 0 : 1 }' <<<"$default"; then
  fail 'runtime-show contains overlong terminal lines'
fi
narrow="$(COLUMNS=60 runtime_show)"
if awk 'length($0) > 60 { bad=1 } END { exit bad ? 0 : 1 }' <<<"$narrow"; then
  fail 'runtime-show did not honor the bounded terminal width'
fi
wrapped="$(ui_wrap '  ' 'This is a deliberately long operator-facing message that must wrap with a stable indent instead of becoming an unreadable terminal-width sentence.' 48)"
if awk 'length($0) > 48 { bad=1 } END { exit bad ? 0 : 1 }' <<<"$wrapped"; then
  fail 'shared UI wrapper exceeded its requested width'
fi
runtime_apply set http_idle_timeout_seconds 300 >/dev/null
[ "$(jq -r '.runtime.http_idle_timeout_seconds' "$CONFIG_FILE")" = 300 ] || fail 'set was not persisted'
[ "$(jq -r '.bearer_token_file' "$CONFIG_FILE")" = /tmp/nonexistent-test-token ] || fail 'unrelated config was changed'
grep -Fq 'http_idle_timeout_seconds=300 seconds' <(runtime_show) || fail 'new effective config not inspectable'
before="$(sha256sum "$CONFIG_FILE" | cut -d' ' -f1)"
for bad in '-1' '0' '99999' '1.5' '00099'; do
  if (runtime_apply set command_timeout_seconds "$bad" >/dev/null 2>&1); then fail "invalid value $bad accepted"; fi
  [ "$(sha256sum "$CONFIG_FILE" | cut -d' ' -f1)" = "$before" ] || fail "invalid value $bad changed config"
done
if (runtime_apply set invisible_setting 10 >/dev/null 2>&1); then fail 'unknown key accepted'; fi
[ "$(sha256sum "$CONFIG_FILE" | cut -d' ' -f1)" = "$before" ] || fail 'unknown key changed config'
# A valid value that fails service health must roll back both config and
# service state. Caller gets nonzero instead of a false success.
if (runtime_apply set http_idle_timeout_seconds 999 >/dev/null 2>&1); then fail 'failed restart accepted'; fi
[ "$(sha256sum "$CONFIG_FILE" | cut -d' ' -f1)" = "$before" ] || fail 'failed restart left new config active'
[ "$(wc -l < "$TMP/restarts")" -eq 3 ] || fail 'restart/rollback attempts missing or duplicated'
runtime_apply reset http_idle_timeout_seconds >/dev/null
[ "$(jq -r '.runtime.http_idle_timeout_seconds // 90' "$CONFIG_FILE")" = 90 ] || fail 'reset did not restore default'
grep -Fq 'http_idle_timeout_seconds=90 seconds' <(runtime_show) || fail 'reset not effective'
# Abandoned prior rollback evidence blocks further edits until reconciled.
touch "$CONFIG_DIR/.runtime-old.abandoned"
if (runtime_apply set command_timeout_seconds 600 >/dev/null 2>&1); then
  fail 'abandoned prior rollback snapshot was ignored'
fi
rm -f -- "$CONFIG_DIR/.runtime-old.abandoned"
# R1: BOTH activation and rollback health fail. The old config must be
# restored on disk, but its backup must remain as durable unresolved state.
unresolved_before="$(sha256sum "$CONFIG_FILE" | cut -d' ' -f1)"
touch "$TMP/force_all_restarts_fail"
if (runtime_apply set command_timeout_seconds 600) >"$TMP/unresolved.out" 2>&1; then
  fail 'double failure falsely reported success'
fi
unresolved_backup="$(runtime_pending_backup)"
[ -n "$unresolved_backup" ] && [ -f "$unresolved_backup" ] || fail 'double failure consumed rollback snapshot'
[ "$(sha256sum "$CONFIG_FILE" | cut -d' ' -f1)" = "$unresolved_before" ] || fail 'rollback did not restore old config'
[ "$(sha256sum "$unresolved_backup" | cut -d' ' -f1)" = "$unresolved_before" ] || fail 'preserved snapshot differs from old config'
grep -Fq "$unresolved_backup" "$TMP/unresolved.out" || fail 'operator was not given real recovery path'
grep -Fq 'NOT verified' "$TMP/unresolved.out" || fail 'uncertain recovery was called successful'
restarts_at_failure="$(wc -l < "$TMP/restarts")"
if (runtime_apply set command_timeout_seconds 300) >"$TMP/blocked.out" 2>&1; then
  fail 'second set bypassed unverified recovery interlock'
fi
if (runtime_apply reset command_timeout_seconds) >>"$TMP/blocked.out" 2>&1; then
  fail 'second reset bypassed unverified recovery interlock'
fi
[ "$(wc -l < "$TMP/restarts")" = "$restarts_at_failure" ] || fail 'blocked operation restarted services'
grep -Fq 'unresolved rollback snapshot' "$TMP/blocked.out" || fail 'missing actionable blocked-state guidance'
rm -f -- "$TMP/force_all_restarts_fail"
# Only this isolated regression is authorized to discard its own fixture.
rm -f -- "$unresolved_backup"
test -z "$(find "$TMP" -maxdepth 1 -name '.runtime-*' -print)" || fail 'staged/backup files leaked on successful/verified failure paths'
# R4: use the REAL restart helper with mocked external commands. A rejected
# systemctl restart can leave the OLD services active and /healthz healthy.
# It must not be treated as a successful application or verified rollback.
eval "$production_restart_helper"
systemctl(){
  case "${1:-}" in
    restart) printf 'restart\n' >> "$TMP/r4.restart_calls"; return 42 ;;
    is-active) printf 'is-active\n' >> "$TMP/r4.health_probes"; return 0 ;;
    *) fail "unexpected fixture systemctl operation: $*" ;;
  esac
}
curl(){ printf 'health\n' >> "$TMP/r4.health_probes"; return 0; }
sleep(){ printf 'sleep\n' >> "$TMP/r4.sleep_calls"; return 0; }
systemctl is-active --quiet ai-server-agent.service || fail 'fixture old service is not healthy'
curl -fsS http://127.0.0.1:3210/healthz || fail 'fixture old HTTP health is not healthy'
: > "$TMP/r4.health_probes"
if restart_and_verify_local >"$TMP/r4.direct.out" 2>&1; then
  fail 'production helper ignored failed restart and trusted old healthy service'
fi
[ "$(wc -l < "$TMP/r4.restart_calls")" -eq 1 ] || fail 'direct restart call count incorrect'
[ ! -s "$TMP/r4.health_probes" ] || fail 'health was queried despite failed restart request'
[ ! -e "$TMP/r4.sleep_calls" ] || fail 'failed restart unexpectedly slept before returning'

r4_before="$(sha256sum "$CONFIG_FILE" | cut -d' ' -f1)"
if (runtime_apply set command_timeout_seconds 650) >"$TMP/r4.apply.out" 2>&1; then
  fail 'failed systemctl restart was falsely published as effective config'
fi
r4_snapshot="$(runtime_pending_backup)"
[ -n "$r4_snapshot" ] && [ -f "$r4_snapshot" ] || fail 'failed restart discarded durable recovery state'
[ "$(sha256sum "$CONFIG_FILE" | cut -d' ' -f1)" = "$r4_before" ] || fail 'restart failure did not restore original config'
[ "$(sha256sum "$r4_snapshot" | cut -d' ' -f1)" = "$r4_before" ] || fail 'restart failure lost exact old snapshot'
[ "$(wc -l < "$TMP/r4.restart_calls")" -eq 3 ] || fail 'must attempt first restart and rollback restart once each'
[ ! -s "$TMP/r4.health_probes" ] || fail 'old health improperly accepted despite restart error'
grep -Fq 'NOT verified' "$TMP/r4.apply.out" || fail 'restart failure not reported as unverified'
grep -Fq "$r4_snapshot" "$TMP/r4.apply.out" || fail 'operator missing actual recovery artifact'
if (runtime_apply set command_timeout_seconds 700 >/dev/null 2>&1); then
  fail 'runtime edit accepted despite unverified command-level restart failure'
fi
[ "$(wc -l < "$TMP/r4.restart_calls")" -eq 3 ] || fail 'subsequent blocked edit performed a restart'
# The harness owns this temporary fixture; no real service or persistent config.
rm -f -- "$r4_snapshot"
test -z "$(runtime_pending_backup)" || fail 'isolated R4 fixture retained stale backup'

# New knobs use the same protected transactional runtime management path.
# The rest of this fixture already proves failed restart/rollback state; this
# particular isolated case models successful activation without touching PID1.
restart_and_verify_local(){ return 0; }
for key in worker_command_slots persistent_task_slots persistent_service_slots stdio_session_slots browser_concurrent_slots; do
  runtime_apply set "$key" 64 >/dev/null
  [ "$(jq -r --arg key "$key" '.runtime[$key]' "$CONFIG_FILE")" = 64 ] ||
    fail "$key maximum override was not persisted"
  grep -Fq "$key=64 " <(runtime_show) || fail "$key maximum override not visible"
  before="$(sha256sum "$CONFIG_FILE" | cut -d' ' -f1)"
  if (runtime_apply set "$key" 65 >/dev/null 2>&1); then fail "$key accepted 65 slots"; fi
  [ "$(sha256sum "$CONFIG_FILE" | cut -d' ' -f1)" = "$before" ] || fail "$key invalid setting changed config"
  if [ "$key" != worker_command_slots ]; then
    if (runtime_apply set "$key" 0 >/dev/null 2>&1); then fail "$key accepted zero slots"; fi
    [ "$(sha256sum "$CONFIG_FILE" | cut -d' ' -f1)" = "$before" ] || fail "$key zero modified config"
  fi
  runtime_apply set "$key" 1 >/dev/null
  grep -Fq "$key=1 " <(runtime_show) || fail "$key minimum override not visible"
  runtime_apply reset "$key" >/dev/null
done
for value in 0 60; do
  runtime_apply set worker_admission_wait_seconds "$value" >/dev/null
  [ "$(jq -r '.runtime.worker_admission_wait_seconds' "$CONFIG_FILE")" = "$value" ] ||
    fail 'worker admission wait override was not persisted'
done
before="$(sha256sum "$CONFIG_FILE" | cut -d' ' -f1)"
if (runtime_apply set worker_admission_wait_seconds 61 >/dev/null 2>&1); then fail 'invalid worker wait accepted'; fi
[ "$(sha256sum "$CONFIG_FILE" | cut -d' ' -f1)" = "$before" ] || fail 'invalid worker wait changed config'
runtime_apply reset worker_admission_wait_seconds >/dev/null
grep -Fq 'worker_admission_wait_seconds=2 seconds' <(runtime_show) || fail 'worker wait default not restored'
grep -Fq 'worker_command_slots=0 slots' <(runtime_show) || fail 'worker default not restored'
grep -Fq 'persistent_task_slots=6 tasks' <(runtime_show) || fail 'task default not restored'
grep -Fq 'persistent_service_slots=3 services' <(runtime_show) || fail 'service default not restored'
grep -Fq 'stdio_session_slots=8 sessions' <(runtime_show) || fail 'session default not restored'
grep -Fq 'browser_concurrent_slots=2 browsers' <(runtime_show) || fail 'Browser default not restored'

# Exercise the same manager path for the new capture/retention settings
# and the existing spool setting. Reset removes the override (legacy readers
# do not know the new keys); it does not silently rewrite existing logs.
for item in job_capture_mib:12:0 job_retained_sets:300:0 sync_output_spool_mib:96:64; do
  IFS=: read -r key value default <<<"$item"
  runtime_apply set "$key" "$value" >/dev/null
  [ "$(jq -r --arg key "$key" '.runtime[$key]' "$CONFIG_FILE")" = "$value" ] ||
    fail "$key override was not persisted"
  grep -Fq "$key=$value " <(runtime_show) || fail "$key override not visible"
  before="$(sha256sum "$CONFIG_FILE" | cut -d' ' -f1)"
  if (runtime_apply set "$key" -1 >/dev/null 2>&1); then fail "$key accepted negative value"; fi
  [ "$(sha256sum "$CONFIG_FILE" | cut -d' ' -f1)" = "$before" ] || fail "$key invalid value changed config"
  runtime_apply reset "$key" >/dev/null
  jq -e --arg key "$key" '(.runtime // {}) | has($key) | not' "$CONFIG_FILE" >/dev/null ||
    fail "$key reset retained explicit override"
  grep -Fq "$key=$default " <(runtime_show) || fail "$key default not restored"
done
echo 'Runtime settings management PASS'
