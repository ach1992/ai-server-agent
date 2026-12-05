#!/usr/bin/env bash
set -Eeuo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"
command -v go >/dev/null
command -v jq >/dev/null
TMP="$(mktemp -d)"
trap 'rm -rf -- "$TMP"' EXIT
baseline="${ASA_CREDENTIAL_BASELINE_DIR:-$TMP}"
if [ -z "${ASA_CREDENTIAL_BASELINE_DIR:-}" ]; then
  bash tests/credential_baseline.sh "$baseline"
fi
test -x "$baseline/old-agent"
test -f "$baseline/old-source/install.sh"
if [ -n "${ASA_CREDENTIAL_TEST_BINARY:-}" ]; then
  test -x "$ASA_CREDENTIAL_TEST_BINARY"
  cp "$ASA_CREDENTIAL_TEST_BINARY" "$TMP/new-agent"
else
  CGO_ENABLED=0 go build -trimpath -o "$TMP/new-agent" ./cmd/ai-server-agent
fi
awk '/^verify_existing_runtime_compatibility\(\)\{/ {grab=1} grab {print} grab && /^}$/ {exit}' install.sh > "$TMP/preflight-fn.sh"
grep -q '^verify_existing_runtime_compatibility(){' "$TMP/preflight-fn.sh"
# Execute the exact production preflight function in a subprocess with no
# privileged installer side effects, systemd changes, or real credentials.
source "$TMP/preflight-fn.sh"
die(){ printf 'PREFLIGHT_REFUSED: %s\n' "$*" >&2; exit 86; }
FRESH_INSTALL=0
CONFIG_DIR="$TMP"
CONFIG_FILE="$TMP/config.json"
CREDENTIAL_STORE="$TMP/creds.json"
MCP_CREDENTIAL_STORE="$CREDENTIAL_STORE"
jq -n --arg path "$CREDENTIAL_STORE" '{listen_address:"127.0.0.1:3210",mcp_path:"/mcp",health_path:"/healthz",auth_mode:"bearer",credential_store_file:$path,executor_socket:"/run/example.sock",executor_token_file:"/tmp/example.token",state_dir:"/tmp/example-state",workspace_dir:"/tmp/example-workspace",agent_user:"aiagent",worker_user:"aiworker"}' > "$CONFIG_FILE"
write_fixture(){
  local mode="$1"
  jq -n --arg mode "$mode" '
    def direct: {principal:{id:"direct-default",class:"direct",name:"direct/default"},verifier_algorithm:"sha256-v1",verifier:("a"*64),created_at:"2026-10-08T00:00:00Z",enabled:($mode!="gateway-only"),revoked_at:(if $mode=="gateway-only" then "2026-10-09T00:00:00Z" else null end)} | if .revoked_at==null then del(.revoked_at) else . end;
    def gateway: {principal:{id:"mcp-gateway",class:"gateway",name:"mcp-gateway"},verifier_algorithm:"sha256-v1",verifier:("b"*64),created_at:"2026-10-08T00:00:00Z",enabled:($mode!="gateway-revoked"),revoked_at:(if $mode=="gateway-revoked" then "2026-10-09T00:00:00Z" else null end)} | if .revoked_at==null then del(.revoked_at) else . end;
    def secondary: {principal:{id:"direct-secondary",class:"direct",name:"direct/secondary"},verifier_algorithm:"sha256-v1",verifier:("b"*64),created_at:"2026-10-08T00:00:00Z",enabled:($mode!="secondary-revoked"),revoked_at:(if $mode=="secondary-revoked" then "2026-10-09T00:00:00Z" else null end)} | if .revoked_at==null then del(.revoked_at) else . end;
    {version:1,credentials:([direct] + (if $mode=="direct-only" then [] elif $mode=="gateway-only" or $mode=="gateway-active" or $mode=="gateway-revoked" then [gateway] else [secondary] end))}
  ' > "$CREDENTIAL_STORE"
}
assert_accept(){
  local binary="$1"
  (verify_existing_runtime_compatibility "$binary") >/dev/null || { echo "Incorrectly blocked $(basename "$binary") for $MODE" >&2; exit 1; }
}
assert_refuse(){
  local binary="$1"
  if (verify_existing_runtime_compatibility "$binary") >"$TMP/reject.out" 2>&1; then
    echo "UNSAFE ACCEPTANCE: $(basename "$binary") for $MODE" >&2; exit 1
  fi
  grep -q 'PREFLIGHT_REFUSED:' "$TMP/reject.out" || { echo 'Missing actionable refusal' >&2; exit 1; }
}
MODE=direct-only; write_fixture "$MODE"
assert_accept "$TMP/new-agent"
assert_accept "$baseline/old-agent"

# New Production is advisory but an older target cannot parse the config.
# The actual installer preflight must refuse before binary/service replacement
# and explain the compatible profile-set path, not blame credentials.
cp "$CONFIG_FILE" "$TMP/pre-production-config.json"
jq '.environment_profile="production"' "$CONFIG_FILE" > "$TMP/production-config.json"
mv "$TMP/production-config.json" "$CONFIG_FILE"
before_cfg="$(sha256sum "$CONFIG_FILE" | awk '{print $1}')"
before_store="$(sha256sum "$CREDENTIAL_STORE" | awk '{print $1}')"
MODE=production-direct-only
assert_accept "$TMP/new-agent"
assert_refuse "$baseline/old-agent"
grep -Fq 'Production purpose selected' "$TMP/reject.out" || {
  echo 'Production downgrade refusal lacks an actionable purpose diagnosis' >&2
  exit 1
}
grep -Fq 'profile-set' "$TMP/reject.out" || exit 1
[ "$(sha256sum "$CONFIG_FILE" | awk '{print $1}')" = "$before_cfg" ] || exit 1
[ "$(sha256sum "$CREDENTIAL_STORE" | awk '{print $1}')" = "$before_store" ] || exit 1
mv "$TMP/pre-production-config.json" "$CONFIG_FILE"

MODE=gateway-active; write_fixture "$MODE"
assert_accept "$TMP/new-agent"
assert_refuse "$baseline/old-agent"
MODE=gateway-only; write_fixture "$MODE"
assert_refuse "$TMP/new-agent"
assert_refuse "$baseline/old-agent"
MODE=gateway-revoked; write_fixture "$MODE"
assert_accept "$TMP/new-agent"
assert_accept "$baseline/old-agent"
MODE=secondary-active; write_fixture "$MODE"
assert_accept "$TMP/new-agent"
assert_refuse "$baseline/old-agent"
MODE=secondary-revoked; write_fixture "$MODE"
assert_accept "$TMP/new-agent"
assert_refuse "$baseline/old-agent"
# Dynamic named clients: the current Agent accepts 3+ distinct principals,
# but an older target must refuse the extra credential before replacement.
MODE=named-multiple; write_fixture secondary-active
jq '.credentials += [{
  principal:{id:"direct-chatgpt",class:"direct",name:"direct/chatgpt"},
  verifier_algorithm:"sha256-v1",verifier:("c"*64),
  created_at:"2026-11-07T00:00:00Z",enabled:true
}]' "$CREDENTIAL_STORE" > "$TMP/named-multiple.json"
mv "$TMP/named-multiple.json" "$CREDENTIAL_STORE"
assert_accept "$TMP/new-agent"
assert_refuse "$baseline/old-agent"
# The staged-store command validates the supplied candidate instead of the
# running store; an invalid replacement must fail without any writes.
printf '%s\n' '{"version":1,"credentials":[]}' > "$TMP/invalid.json"
if "$TMP/new-agent" -config "$CONFIG_FILE" validate-credential-store "$TMP/invalid.json" >/dev/null 2>&1; then
  echo 'Bad staged credentials accepted' >&2; exit 1
fi
# A target predating named credentials could misleadingly accept a config that
# includes both auth sources. Never infer compatibility from that.
cat > "$TMP/too-old-agent" <<'SCRIPT'
#!/bin/sh
case "$*" in *validate-config) exit 0 ;; *) echo 'unknown command' >&2; exit 2 ;; esac
SCRIPT
chmod +x "$TMP/too-old-agent"
MODE=direct-only; write_fixture "$MODE"
assert_refuse "$TMP/too-old-agent"
echo 'Credential/profile upgrade/rollback target-binary preflight PASS (named stores, Production downgrade refusal, invalid staged replacement, unsupported historical target)'
# Assert that the installed updater refuses to execute an unsafe historical
# installer before any target script is run (source/stable share this gate).
awk '/^verify_downloaded_installer_credential_compatibility\(\)\{/ {grab=1} grab {print} grab && /^}$/ {exit}' update.sh > "$TMP/updater-preflight-fn.sh"
grep -q '^verify_downloaded_installer_credential_compatibility(){' "$TMP/updater-preflight-fn.sh"
source "$TMP/updater-preflight-fn.sh"
cli_error(){ printf 'UPDATE_REFUSED: %s\n' "$*" >&2; }
assert_update_accept(){
  local installer="$1"
  verify_downloaded_installer_credential_compatibility "$installer" "$CONFIG_FILE" "$CREDENTIAL_STORE" "$TMP/new-agent" >/dev/null || {
    echo "Updater incorrectly refused $(basename "$installer") for $MODE" >&2; exit 1;
  }
}
assert_update_refuse(){
  local installer="$1"
  if verify_downloaded_installer_credential_compatibility "$installer" "$CONFIG_FILE" "$CREDENTIAL_STORE" "$TMP/new-agent" > "$TMP/update-refuse.out" 2>&1; then
    echo "UNSAFE UPDATER ACCEPTANCE $(basename "$installer") for $MODE" >&2; exit 1;
  fi
  grep -qF 'UPDATE_REFUSED:' "$TMP/update-refuse.out" || exit 1
}
MODE=direct-only; write_fixture "$MODE"
assert_update_accept install.sh
assert_update_accept "$baseline/old-source/install.sh"
MODE=gateway-active; write_fixture "$MODE"
assert_update_accept install.sh
assert_update_refuse "$baseline/old-source/install.sh"
MODE=gateway-only; write_fixture "$MODE"
assert_update_accept install.sh # target enforces its own exact-binary check
assert_update_refuse "$baseline/old-source/install.sh"
MODE=gateway-revoked; write_fixture "$MODE"
assert_update_refuse "$baseline/old-source/install.sh" # must explicitly prune first
MODE=secondary-active; write_fixture "$MODE"
assert_update_accept install.sh
assert_update_refuse "$baseline/old-source/install.sh"
MODE=secondary-revoked; write_fixture "$MODE"
assert_update_refuse "$baseline/old-source/install.sh"
MODE=named-multiple; write_fixture secondary-active
jq '.credentials += [{
  principal:{id:"direct-chatgpt",class:"direct",name:"direct/chatgpt"},
  verifier_algorithm:"sha256-v1",verifier:("c"*64),
  created_at:"2026-11-07T00:00:00Z",enabled:true
}]' "$CREDENTIAL_STORE" > "$TMP/named-multiple.json"
mv "$TMP/named-multiple.json" "$CREDENTIAL_STORE"
assert_update_accept install.sh
assert_update_refuse "$baseline/old-source/install.sh"
MODE=direct-only; write_fixture "$MODE"
assert_update_refuse "$TMP/too-old-agent"
echo 'Updater downloaded-installer compatibility gate PASS (new, historical named and unsupported legacy target)'

# Exercise the actual retained-storage guard through both management paths.
# No real Agent state, services, credentials or executables are changed.
awk '/^verify_existing_job_storage_compatibility\(\)\{/ {grab=1} grab {print} grab && /^}$/ {exit}' install.sh > "$TMP/job-install-preflight.sh"
awk '/^verify_downloaded_installer_job_storage_compatibility\(\)\{/ {grab=1} grab {print} grab && /^}$/ {exit}' update.sh > "$TMP/job-update-preflight.sh"
source "$TMP/job-install-preflight.sh"
source "$TMP/job-update-preflight.sh"
INSTALL_BIN="$TMP/new-agent"
mkdir -p "$TMP/job-state/jobs/claims"
chmod 0700 "$TMP/job-state/jobs/claims"
jq --arg state "$TMP/job-state" '.state_dir=$state' "$CONFIG_FILE" > "$TMP/storage-config.json"
CONFIG_FILE="$TMP/storage-config.json"
(verify_existing_job_storage_compatibility "$baseline/old-agent") >/dev/null
verify_downloaded_installer_job_storage_compatibility "$baseline/old-source/install.sh" "$CONFIG_FILE" "$INSTALL_BIN" >/dev/null
# A recorded nondefault ring survives a config reset. The preflight must
# reject the old target while allowing a compatible binary.
python3 - "$TMP/job-state/jobs/123.log" <<'PYJOB'
import struct,sys
with open(sys.argv[1],"wb") as f:
    f.write(struct.pack("<8sQQQ",b"AISAJL01",12*1024*1024,0,4))
    f.write(b"test")
PYJOB
before_ring="$(sha256sum "$TMP/job-state/jobs/123.log")"
(verify_existing_job_storage_compatibility "$TMP/new-agent") >/dev/null
if (verify_existing_job_storage_compatibility "$baseline/old-agent") >"$TMP/job-install-reject.out" 2>&1; then
  echo 'Incompatible Job storage accepted by installer' >&2; exit 1
fi
grep -Fq 'PREFLIGHT_REFUSED:' "$TMP/job-install-reject.out"
if verify_downloaded_installer_job_storage_compatibility "$baseline/old-source/install.sh" "$CONFIG_FILE" "$INSTALL_BIN" >"$TMP/job-update-reject.out" 2>&1; then
  echo 'Incompatible Job storage accepted by updater' >&2; exit 1
fi
grep -Fq 'UPDATE_REFUSED:' "$TMP/job-update-reject.out"
verify_downloaded_installer_job_storage_compatibility install.sh "$CONFIG_FILE" "$INSTALL_BIN"
[ "$(sha256sum "$TMP/job-state/jobs/123.log")" = "$before_ring" ]
echo 'Persisted Job storage installer/updater compatibility gate PASS'

# The historical retention implementation can expire an unresolved launch
# based on worker-owned terminal-looking status, even with default capacity.
# Use the same actual installer/updater gates, with a separate fixture state.
mkdir -p "$TMP/launch-state/jobs/claims"
chmod 0700 "$TMP/launch-state/jobs/claims"
jq --arg state "$TMP/launch-state" '.state_dir=$state' "$CONFIG_FILE" > "$TMP/launch-config.json"
CONFIG_FILE="$TMP/launch-config.json"
claim="$TMP/launch-state/jobs/claims/job-789.json"
printf '%s\n' '{"version":1,"job_id":"789","fingerprint":"test-recovery-identity","state":"launching","workspace":"/tmp","kind":"task","capture_bytes":8388608,"capture_streams":1}' > "$claim"
chmod 0600 "$claim"
printf '0\n' > "$TMP/launch-state/jobs/789.status"
before_claim="$(sha256sum "$claim")"
before_status="$(sha256sum "$TMP/launch-state/jobs/789.status")"
(verify_existing_job_storage_compatibility "$TMP/new-agent") >/dev/null
if (verify_existing_job_storage_compatibility "$baseline/old-agent") >"$TMP/launch-install-reject.out" 2>&1; then
  echo 'Unresolved launch accepted by legacy installer' >&2; exit 1
fi
grep -Fq 'unresolved launch' "$TMP/launch-install-reject.out"
if verify_downloaded_installer_job_storage_compatibility "$baseline/old-source/install.sh" "$CONFIG_FILE" "$INSTALL_BIN" >"$TMP/launch-update-reject.out" 2>&1; then
  echo 'Unresolved launch accepted by legacy updater' >&2; exit 1
fi
grep -Fq 'unresolved launch' "$TMP/launch-update-reject.out"
[ "$(sha256sum "$claim")" = "$before_claim" ]
[ "$(sha256sum "$TMP/launch-state/jobs/789.status")" = "$before_status" ]
# Model the protected record after native launch reconciliation, rather than
# requiring the operator to discard the operation identity.
jq '.state="started"' "$claim" > "$claim.tmp"
chmod 0600 "$claim.tmp"
mv "$claim.tmp" "$claim"
(verify_existing_job_storage_compatibility "$baseline/old-agent") >/dev/null
verify_downloaded_installer_job_storage_compatibility "$baseline/old-source/install.sh" "$CONFIG_FILE" "$INSTALL_BIN" >/dev/null
echo 'LEGACY_LAUNCH_PREFLIGHT_PASS unresolved=refused installer=verified updater=verified evidence=unchanged reconciled=allowed'
