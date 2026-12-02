#!/usr/bin/env bash
# Pinned real-browser acceptance on disposable GitHub-hosted CI only.
# Never run this on an installed Agent host or a production server.
set -euo pipefail
if [[ "${CI:-}" != true || -z "${RUNNER_TEMP:-}" || -z "${GITHUB_ACTIONS:-}" ]]; then
  echo "Refusing browser provisioning outside disposable GitHub Actions CI" >&2
  exit 2
fi
cd "$(dirname "$0")/.."
read -r node_version node_sha playwright_version chromium_revision < <(python3 - <<'PY'
import re
from pathlib import Path
source = Path('internal/browser/browser.go').read_text()
keys = ['browserNodeVersion', 'browserNodeSHA256X64', 'browserPlaywrightVersion']
values = []
for key in keys:
    m = re.search(r'^\s*'+key+r'\s*=\s*"([^"]+)"', source, flags=re.MULTILINE)
    if m is None:
        raise SystemExit('Missing pinned browser identity: '+key)
    values.append(m.group(1))
# The installer and the Executor share one pinned revision/path contract.
# Reject drift instead of silently resolving a different Playwright binary.
if not re.search(r'^\s*browserChromiumRevision\s*=\s*runtimepin\.ChromiumRevision\s*$',
                 source, flags=re.MULTILINE):
    raise SystemExit('Browser Chromium revision is not bound to runtimepin')
pins = Path('internal/browser/runtimepin/paths.go').read_text()
m = re.search(r'^\s*ChromiumRevision\s*=\s*"([^"]+)"', pins, flags=re.MULTILINE)
if m is None:
    raise SystemExit('Missing pinned browser identity: runtimepin.ChromiumRevision')
values.append(m.group(1))
print(' '.join(values))
PY
)
root="$(mktemp -d "$RUNNER_TEMP/asa-browser-e2e.XXXXXX")"
trap 'rm -rf -- "$root"' EXIT
mkdir -m 700 "$root/node" "$root/browsers"
cp internal/browser/runtime/package.json internal/browser/runtime/package-lock.json "$root/"
node_archive="node-$node_version-linux-x64.tar.xz"
curl --fail --location --silent --show-error --retry 2 \
  "https://nodejs.org/dist/$node_version/$node_archive" -o "$root/$node_archive"
printf '%s  %s\n' "$node_sha" "$root/$node_archive" | sha256sum --check --status
tar -xJf "$root/$node_archive" -C "$root/node" --strip-components=1
export PATH="$root/node/bin:$PATH"
export PLAYWRIGHT_BROWSERS_PATH="$root/browsers"
test "$(node --version)" = "$node_version"
node - "$root/package-lock.json" "$playwright_version" <<'JS'
const fs=require('node:fs');
const lock=JSON.parse(fs.readFileSync(process.argv[2],'utf8'));
const desired=process.argv[3];
for (const name of ['node_modules/playwright','node_modules/playwright-core']) {
 const entry=lock.packages[name];
 if (!entry || entry.version!==desired || !entry.integrity) {
   throw new Error('Playwright lock identity mismatch: '+name);
 }
}
JS
npm ci --prefix "$root" --ignore-scripts --no-audit --no-fund
"$root/node/bin/node" "$root/node_modules/playwright/cli.js" install --with-deps chromium
test -x "$root/browsers/chromium-$chromium_revision/chrome-linux64/chrome"
printf 'EXACT_BROWSER_ACCEPTANCE_HEAD=%s\n' "$(git rev-parse HEAD)"
printf 'PINNED_RUNTIME node=%s playwright=%s chromium_revision=%s\n' "$node_version" "$playwright_version" "$chromium_revision"
log="$root/browser-e2e-acceptance.log"
export AI_SERVER_AGENT_BROWSER_FLOW_RUNTIME="$root"
# One authoritative set of exact tests drives both execution and proof.
# The sandbox compatibility flag is only read by its named test.
browser_tests=(
  TestBrowserFlowPinnedRuntimeAcceptance
  TestBrowserFlowReviewAcceptance
  TestBrowserFlowRefLifecyclePinnedRuntime
  TestBrowserFlowSnapshotIssuanceRacePinnedRuntime
  TestBrowserFlowAccessibilityPrivacyPinnedRuntime
  TestManagedBrowserSessionRunnerPinnedRuntime
  TestManagedBrowserSessionCrashCleanupPinnedRuntime
  TestManagedBrowserSessionCapturePinnedRuntime
  TestManagedBrowserLargeImageContinuationPinnedChromium
  TestManagedBrowserNormalCloseDefersExecutorTraceCleanup
  TestIsolatedManagedBrowserRealProfileSeparation
  TestIsolatedBrowserProfileReclaimedAfterSIGKILLPinnedRuntime
  TestManagedCredentialLoginPinnedChromium
  TestIsolatedChromiumSandboxPinnedWorkerCompatibility
)
browser_pattern="$(IFS='|'; printf '%s' "${browser_tests[*]}")"
ASA_BROWSER_SANDBOX_PINNED_WORKER_TEST=1 go test ./internal/browser -run "^($browser_pattern)$" -v -count=1 | tee "$log"
# Build the executor test binary once. Run the actual Node-dependent lease
# test as the unprivileged runner, and the separate cross-UID fixture as root.
# No Agent service, OS account or host configuration is created/changed.
executor_tests=(
  TestBrowserSessionLeaseAndPrincipalBinding
  TestMappedBrowserSessionHostUIDAcrossPeers
)
go test -c -o "$root/browser-executor.test" ./internal/executor
(
  cd internal/executor
  "$root/browser-executor.test" -test.run "^${executor_tests[0]}$" -test.v -test.timeout=10m
) | tee -a "$log"
sudo env ASA_REQUIRE_BROWSER_MAPPED_HOST_UID=1 "$root/browser-executor.test" -test.run "^${executor_tests[1]}$" -test.v -test.timeout=10m | tee -a "$log"
for name in "${browser_tests[@]}" "${executor_tests[@]}"; do
  grep -Fq -- "--- PASS: $name (" "$log" || {
    echo "Missing pinned Browser gate result: $name" >&2
    exit 1
  }
done
printf 'PINNED_BROWSER_ACCEPTANCE_LOG_SHA256='
sha256sum "$log" | awk '{print $1}'
