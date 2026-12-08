#!/usr/bin/env bash
set -Eeuo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
SCOPE="$ROOT/scripts/ci-change-scope.sh"

# Each scenario states both the needed proof and the expensive unrelated proof
# that must not be selected. One classification per scenario.
check(){
  local expectations="$1" output pair
  shift
  output="$(bash "$SCOPE" --files "$@")"
  for pair in $expectations; do
    if ! grep -Fxq -- "$pair" <<<"$output"; then
      printf 'Unexpected scope for %s: expected %s\n%s\n' "$*" "$pair" "$output" >&2
      exit 1
    fi
  done
}
for path in README.md AGENTS.md SECURITY.md LICENSE .gitignore docs/ARCHITECTURE.md docs/nested/example.md; do
  output="$(bash "$SCOPE" --files "$path")"
  if grep -v '^install_docs_checks=' <<<"$output" | grep -q '=true$'; then
    printf 'Prose triggered product validation: %s\n%s\n' "$path" "$output" >&2
    exit 1
  fi
done
check 'runtime_changed=false automation_changed=false core_changed=false go_acceptance_changed=false install_docs_checks=true' README.md docs/TESTING.md
check 'runtime_changed=true go_changed=true go_targets=test:internal/audit core_changed=false native_test_changed=false root_trust_security_changed=false browser_flow_changed=false sql_changed=false' internal/audit/audit_test.go
check 'runtime_changed=true go_targets=source:internal/executor sql_changed=true go_acceptance_changed=true browser_flow_changed=false terminal_changed=false transfer_changed=false lsp_changed=false root_trust_security_changed=false cloudflare_security_changed=false stable_provenance_changed=false installed_lifecycle_changed=false' internal/executor/code_sql_select_alias.go
check 'go_targets=test:internal/executor sql_changed=true binary_changed=false' internal/executor/code_sql_select_alias_test.go
check 'go_targets=test:internal/executor sql_changed=true core_changed=false' internal/executor/code_sql_columns_test.go
check 'go_targets=test:internal/executor sql_changed=true core_changed=false' internal/executor/code_sql_dml_worker_test.go
check 'go_targets=test:internal/executor sql_changed=true core_changed=false' internal/executor/code_sql_constraints_test.go
check 'go_targets=test:internal/executor sql_changed=true core_changed=false' internal/executor/code_sql_navigation_test.go
check 'go_targets=test:internal/executor browser_flow_changed=true terminal_changed=true lsp_changed=true sql_changed=true core_changed=false cloudflare_security_changed=false stable_provenance_changed=false' internal/executor/sessions_test.go
check 'go_targets=test:internal/executor transfer_changed=true lsp_changed=true sql_changed=true' internal/executor/workspace_landlock_test.go
check 'go_targets=test:internal/executor root_execution_changed=true root_workspace_changed=true root_probe_changed=true shell_dap_changed=true installed_lifecycle_changed=true' internal/executor/dap_php_http_root_acceptance_test.go
check 'go_targets=test:internal/executor browser_flow_changed=true terminal_changed=true sql_changed=true root_probe_changed=true' internal/executor/unknown_fixture_test.go
check 'go_targets=source:internal/browser browser_flow_changed=true sql_changed=false cloudflare_security_changed=false root_trust_security_changed=false stable_provenance_changed=false' internal/browser/browser.go
check 'go_targets=source:internal/browser browser_flow_changed=true' internal/browser/runtime/package-lock.json
check 'go_targets=test:internal/managedincus go_changed=true' internal/managedincus/testdata/incus.py.tmpl
check 'go_targets=source:internal/executor terminal_changed=true root_trust_security_changed=false sql_changed=false browser_flow_changed=false' internal/executor/terminal.go
check 'go_targets=source:internal/executor transfer_changed=true sql_changed=true lsp_changed=true' internal/executor/workspace_landlock.go
check 'go_targets=source:internal/executor lsp_changed=true sql_changed=true browser_flow_changed=false' internal/executor/lsp_client.go
for path in internal/executor/foundation.go internal/executor/executor.go internal/executor/sessions.go internal/executor/pinned_group.go internal/mcp/server.go cmd/ai-server-agent/main.go; do
  check 'runtime_changed=true go_changed=true browser_flow_changed=true lsp_changed=true terminal_changed=true transfer_changed=true sql_changed=true root_trust_security_changed=true installed_lifecycle_changed=true cloudflare_security_changed=false stable_provenance_changed=false stable_update_trust_changed=false' "$path"
done
check 'runtime_changed=true release_artifact_changed=true core_changed=true stable_provenance_changed=false go_changed=false browser_flow_changed=false sql_changed=false platform_changed=false root_trust_security_changed=false stable_update_trust_changed=false' scripts/release-candidate-version.txt
check 'runtime_changed=true go_changed=true stable_provenance_changed=false root_trust_security_changed=true' scripts/release-candidate-version.txt internal/executor/foundation.go
check 'platform_changed=true arm64_lifecycle_changed=true root_trust_security_changed=true stable_provenance_changed=true stable_update_trust_changed=true installed_lifecycle_changed=true' install.sh
check 'cloudflare_security_changed=true root_trust_security_changed=true stable_provenance_changed=false operator_changed=true' manage.sh
check 'root_trust_security_changed=true stable_update_trust_changed=true cloudflare_security_changed=false' update.sh
check 'platform_policy_changed=true platform_changed=false debian_changed=false arm64_lifecycle_changed=false go_changed=false' tests/platform_compatibility.sh
check 'debian_changed=true platform_changed=false platform_policy_changed=false arm64_lifecycle_changed=false' scripts/ci-debian-compatibility.sh
check 'stable_provenance_changed=true platform_policy_changed=true platform_changed=false debian_changed=false root_trust_security_changed=false' scripts/install-stable.sh
check 'stable_provenance_changed=true platform_policy_changed=false root_trust_security_changed=false' tests/stable_bootstrap.sh
check 'cloudflare_security_changed=true root_trust_security_changed=false go_changed=false' tests/cloudflare_transaction.sh
check 'cloudflare_security_changed=false root_trust_security_changed=true root_cloudflare_handoff_changed=true root_install_changed=false' tests/fresh_cloudflare_handoff.sh
check 'root_trust_security_changed=true' tests/root_trust_boundary.sh
check 'stable_provenance_changed=true' tests/stable_bootstrap.sh
check 'credential_activation_changed=true credential_changed=false installed_lifecycle_changed=false root_trust_security_changed=false' tests/credential_activation_response.sh
check 'credential_compatibility_changed=true credential_rollback_changed=false credential_changed=false installed_lifecycle_changed=false root_trust_security_changed=false' tests/credential_version_compatibility.sh
check 'credential_rollback_changed=true credential_compatibility_changed=false credential_changed=false installed_lifecycle_changed=false root_trust_security_changed=false' tests/credential_installed_rollback.sh
check 'credential_compatibility_changed=true credential_rollback_changed=true installed_lifecycle_changed=false' tests/credential_baseline.sh
check 'browser_client_changed=true core_changed=true go_changed=false' tests/test_installed_browser_auth_smoke.py
check 'runtime_changed=true browser_flow_changed=true stable_provenance_changed=false cloudflare_security_changed=false' README.md internal/browser/browser.go
check 'runtime_changed=false core_changed=false automation_changed=true go_changed=false scope_checks=true reuse_checks=false package_plan_checks=false' tests/ci_change_scope.sh scripts/dev-check.sh
check 'runtime_changed=false automation_changed=true scope_checks=false reuse_checks=true package_plan_checks=false' tests/ci_pr_validation_reuse.sh
check 'runtime_changed=false automation_changed=true scope_checks=false reuse_checks=false package_plan_checks=true' scripts/ci-go-packages.py
check 'runtime_changed=false automation_changed=true scope_checks=true reuse_checks=false package_plan_checks=false' scripts/dev-check.sh
check 'resource_manifest_changed=true go_changed=true go_targets=test:internal/systemexec binary_changed=false browser_flow_changed=false lsp_changed=false root_trust_security_changed=false' resources/optional-adapters/profiles/linux-amd64/rust-lsp.json
for path in tests/integrated_data_path.py tests/job_plan_acceptance.py tests/rust_native_acceptance.py tests/rust_native_baseline.py tests/browser_cli_acceptance.sh scripts/optional-adapter-smoke.py; do
  check 'manual_fixture_checks=true runtime_changed=false core_changed=false go_changed=false shell_changed=false root_trust_security_changed=false' "$path"
done
check 'go_targets=test:internal/executor root_execution_changed=true root_trust_security_changed=true core_changed=false' internal/executor/program_test.go
# The external installed consumer launches the Executor test executable
# through TestMain, including its Local MCP fixture and reachable helpers.
for path in internal/executor/local_mcp_test.go internal/executor/dap_php_http_root_acceptance_test.go; do
  check 'go_targets=test:internal/executor installed_runtime_changed=true installed_acceptance=true root_execution_changed=true root_trust_security_changed=true core_changed=true root_install_changed=false credential_changed=false platform_changed=false stable_provenance_changed=false' "$path"
done
for path in internal/localmcp/client.go internal/executor/local_mcp.go; do
  check "go_targets=source:${path%/*} binary_changed=true installed_runtime_changed=true root_execution_changed=true root_trust_security_changed=true browser_flow_changed=false lsp_changed=false sql_changed=false terminal_changed=false transfer_changed=false installed_lifecycle_changed=false credential_changed=false root_install_changed=false platform_changed=false" "$path"
done
check 'go_targets=source:internal/mcp installed_runtime_changed=true root_execution_changed=false root_trust_security_changed=false browser_flow_changed=false lsp_changed=false sql_changed=false installed_lifecycle_changed=false credential_changed=false' internal/mcp/local_mcp.go
# A mixed change to the shared broker must not inherit Local MCP's narrower route.
check 'browser_flow_changed=true lsp_changed=true terminal_changed=true transfer_changed=true sql_changed=true root_trust_security_changed=true installed_lifecycle_changed=true' internal/localmcp/client.go internal/executor/sessions.go
check 'runtime_changed=true automation_changed=true go_changed=true go_targets=all lsp_changed=true browser_flow_changed=true platform_changed=true arm64_lifecycle_changed=true cloudflare_security_changed=true root_trust_security_changed=true stable_provenance_changed=true stable_update_trust_changed=true' scripts/ci-change-scope.sh
for path in .github/workflows/ci.yml docs/executable.sh new-unknown-root-file.conf internal/new-security-unknown/file.go; do
  check 'runtime_changed=true go_changed=true browser_flow_changed=true platform_changed=true root_trust_security_changed=true stable_provenance_changed=true' "$path"
done

# Native Tunnel proof follows the actual privileged lifecycle, not menu
# presentation or unrelated runtime acceptance.
for path in update.sh uninstall.sh install.sh tunnel.sh manage.sh ensure-lifecycle-lock.sh tests/openai_tunnel.sh tests/openai_tunnel_native.py tests/openai_tunnel_installed.py; do
  check 'tunnel_lifecycle_changed=true installed_lifecycle_changed=true arm64_lifecycle_changed=true core_changed=true' "$path"
done
for path in update.sh uninstall.sh tests/openai_tunnel_installed.py; do
  check 'operator_menu_changed=false installed_runtime_changed=false installed_console_changed=false' "$path"
done
for path in README.md docs/OPERATIONS.md tests/operator_menu.sh tests/operator_presentation.sh tests/installed_runtime_settings.sh internal/localmcp/client.go; do
  check 'tunnel_lifecycle_changed=false' "$path"
done

# Scope independence: each bounded fixture selects its own evidence.
check 'go_targets=test:internal/browser browser_flow_changed=false core_changed=false' internal/browser/browser_test.go
check 'go_targets=test:internal/executor installed_runtime_changed=false installed_acceptance=false browser_flow_changed=false terminal_changed=false lsp_changed=false sql_changed=false core_changed=false' internal/executor/capacity_regression_test.go
check 'go_targets=test:internal/mcp lsp_changed=true sql_changed=true browser_flow_changed=false core_changed=false' internal/mcp/server_test.go
check 'go_targets=test:internal/browser browser_flow_changed=true' internal/browser/session_runner_test.go
check 'root_workspace_changed=true root_install_changed=false root_runtime_changed=false installed_acceptance=false' internal/executor/workspace_root_acceptance_test.go
check 'root_probe_changed=true root_install_changed=false root_execution_changed=false installed_go_changed=true installed_runtime_changed=false installed_profile_changed=false credential_changed=false' internal/executor/environment_version.go
check 'installed_acceptance=true installed_runtime_changed=true installed_console_changed=false installed_profile_changed=false installed_go_changed=false installed_lifecycle_changed=false root_trust_security_changed=false' tests/installed_runtime_settings.sh
check 'installed_acceptance=true installed_profile_changed=true installed_runtime_changed=false installed_console_changed=false installed_lifecycle_changed=false' tests/installed_environment_profiles.sh
check 'installed_acceptance=true installed_profile_changed=true installed_runtime_changed=false installed_console_changed=false installed_lifecycle_changed=false' tests/installed_first_run.py
check 'installed_acceptance=true installed_profile_changed=true installed_runtime_changed=false installed_console_changed=false installed_lifecycle_changed=false' tests/test_installed_first_run.py
check 'installed_acceptance=true installed_console_changed=true installed_runtime_changed=false installed_profile_changed=false installed_lifecycle_changed=false' tests/installed_operator_console.sh
for path in internal/cachemaintenance/cache.go internal/cachemaintenance/maintenance.go; do
  check 'go_targets=source:internal/cachemaintenance installed_acceptance=true installed_console_changed=true installed_runtime_changed=false installed_profile_changed=false installed_lifecycle_changed=false browser_flow_changed=false cloudflare_security_changed=false' "$path"
done
check 'go_targets=test:internal/cachemaintenance installed_acceptance=false installed_console_changed=false' internal/cachemaintenance/maintenance_test.go
check 'installed_acceptance=true installed_go_changed=true credential_changed=false installed_lifecycle_changed=false' tests/installed_go_environment.sh
check 'operator_runtime_changed=true operator_profile_changed=false operator_menu_changed=false operator_presentation_changed=false installed_acceptance=false root_trust_security_changed=false' tests/runtime_settings.sh
check 'operator_profile_changed=true operator_runtime_changed=false operator_menu_changed=false installed_acceptance=false' tests/environment_profiles.sh
check 'operator_presentation_changed=true operator_menu_changed=false installed_acceptance=false' tests/operator_presentation.sh
check 'root_runtime_changed=true root_install_changed=false root_workspace_changed=false installed_acceptance=false' tests/runtime_settings_root.sh
check 'cloudflare_guidance_changed=true cloudflare_pagination_changed=false cloudflare_security_changed=false root_trust_security_changed=false' tests/cloudflare_conflict_guidance.sh
check 'cloudflare_pagination_changed=true cloudflare_guidance_changed=false cloudflare_security_changed=false root_trust_security_changed=false' tests/cloudflare_rulesets_pagination.sh
check 'stable_bootstrap_changed=true stable_installer_changed=false release_artifact_changed=false' tests/stable_bootstrap.sh
check 'stable_bootstrap_changed=false stable_installer_changed=true release_artifact_changed=true release_source_checks=true' scripts/build-release.sh
check 'runtime_changed=false automation_changed=true release_source_checks=true release_artifact_changed=false core_changed=false' tests/release_source_snapshot.sh
check 'runtime_changed=false automation_changed=true reuse_checks=true core_changed=false' scripts/ci-latest-main-run.sh
check 'go_changed=true go_targets=all automation_changed=false stable_provenance_changed=false cloudflare_security_changed=false installed_runtime_changed=true' go.mod
check 'go_targets=all automation_changed=false' unknown-runtime.file
for path in internal/executor/job_capacity.go internal/executor/runtime_page.go; do
  check 'go_targets=source:internal/executor installed_runtime_changed=true installed_profile_changed=false installed_console_changed=false credential_changed=false root_install_changed=false cloudflare_security_changed=false' "$path"
done

range_tmp="$(mktemp -d)"
trap 'rm -rf "$range_tmp"' EXIT
git -C "$range_tmp" init -q
git -C "$range_tmp" config user.name 'scope-test'
git -C "$range_tmp" config user.email 'scope-test@example.invalid'
mkdir -p "$range_tmp/docs"
printf 'base\n' > "$range_tmp/docs/base.md"
git -C "$range_tmp" add docs/base.md
git -C "$range_tmp" commit -q -m base
range_base="$(git -C "$range_tmp" rev-parse HEAD)"
printf 'docs  \n' > "$range_tmp/docs/change.md"
git -C "$range_tmp" add docs/change.md
git -C "$range_tmp" commit -q -m docs
range_output="$(cd "$range_tmp" && bash "$SCOPE" --range "$range_base" HEAD)"
[ "$(printf '%s\n' "$range_output" | sed -n 's/^runtime_changed=//p')" = false ] || {
  echo 'docs-only --range classification was not lightweight' >&2
  printf '%s\n' "$range_output" >&2
  exit 1
}

# A mode/symlink change is not ordinary documentation prose.
docs_head="$(git -C "$range_tmp" rev-parse HEAD)"
git -C "$range_tmp" update-index --chmod=+x docs/change.md
git -C "$range_tmp" commit -qm executable-doc
range_output="$(cd "$range_tmp" && bash "$SCOPE" --range "$docs_head" HEAD)"
grep -qx 'runtime_changed=true' <<<"$range_output"
git -C "$range_tmp" checkout -q -f --detach "$docs_head"
rm "$range_tmp/docs/change.md"
ln -s base.md "$range_tmp/docs/change.md"
git -C "$range_tmp" add docs/change.md
git -C "$range_tmp" commit -qm symlink-doc
range_output="$(cd "$range_tmp" && bash "$SCOPE" --range "$docs_head" HEAD)"
grep -qx 'runtime_changed=true' <<<"$range_output"
git -C "$range_tmp" checkout -q -f --detach "$docs_head"

mkdir -p "$range_tmp/internal/browser"
printf 'package browser\n' > "$range_tmp/internal/browser/renamed.go"
git -C "$range_tmp" add internal/browser/renamed.go
git -C "$range_tmp" commit -q -m runtime
rename_base="$(git -C "$range_tmp" rev-parse HEAD)"
git -C "$range_tmp" mv internal/browser/renamed.go docs/renamed.go
git -C "$range_tmp" commit -q -m rename
range_output="$(cd "$range_tmp" && bash "$SCOPE" --range "$rename_base" HEAD)"
[ "$(printf '%s\n' "$range_output" | sed -n 's/^runtime_changed=//p')" = true ] || {
  echo 'runtime-to-docs rename hid the runtime source path' >&2
  printf '%s\n' "$range_output" >&2
  exit 1
}

# A test-only addition with a real architecture constraint must select native CI.
native_base="$(git -C "$range_tmp" rev-parse HEAD)"
printf '//go:build arm64\n\npackage browser\n' > "$range_tmp/internal/browser/architecture_test.go"
git -C "$range_tmp" add internal/browser/architecture_test.go
git -C "$range_tmp" commit -qm native-test
range_output="$(cd "$range_tmp" && bash "$SCOPE" --range "$native_base" HEAD)"
grep -qx 'native_test_changed=true' <<<"$range_output"
grep -qx 'go_targets=test:internal/browser' <<<"$range_output"
range_output="$(cd "$range_tmp" && bash "$SCOPE" --range HEAD HEAD)"
! grep -q '=true$' <<<"$range_output"
if (cd "$range_tmp" && bash "$SCOPE" --range nonexistent HEAD); then
  echo 'Unknown ref must not produce a successful skip' >&2
  exit 1
fi

# Actual manager: label-only changes qualify, severity or mode changes do not.
cp "$ROOT/manage.sh" "$range_tmp/manage.sh"
git -C "$range_tmp" add manage.sh
git -C "$range_tmp" commit -qm manager-base
manager_base="$(git -C "$range_tmp" rev-parse HEAD)"
sed -i "s/ui_option 1 'Status and health'/ui_option 1 'View status and health'/" "$range_tmp/manage.sh"
git -C "$range_tmp" add manage.sh
git -C "$range_tmp" commit -qm menu-copy
range_output="$(cd "$range_tmp" && bash "$SCOPE" --range "$manager_base" HEAD)"
for expected in operator_presentation_changed=true operator_menu_changed=false tunnel_lifecycle_changed=false installed_acceptance=false root_trust_security_changed=false cloudflare_security_changed=false arm64_lifecycle_changed=false; do
  grep -Fxq "$expected" <<<"$range_output"
done
copy_head="$(git -C "$range_tmp" rev-parse HEAD)"
sed -i "s/ui_option 1 'View status and health'/ui_option 1 'View status and health' caution/" "$range_tmp/manage.sh"
git -C "$range_tmp" add manage.sh
git -C "$range_tmp" commit -qm menu-severity
range_output="$(cd "$range_tmp" && bash "$SCOPE" --range "$copy_head" HEAD)"
grep -Fxq 'root_install_changed=true' <<<"$range_output"
grep -Fxq 'installed_acceptance=true' <<<"$range_output"
git -C "$range_tmp" checkout -q --detach "$copy_head"
git -C "$range_tmp" update-index --chmod=+x manage.sh
git -C "$range_tmp" commit -qm manager-mode
range_output="$(cd "$range_tmp" && bash "$SCOPE" --range "$manager_base" HEAD)"
grep -Fxq 'root_install_changed=true' <<<"$range_output"

# Prove comment-only exemption with real committed blobs, not paths or
# textual diff guesses. The ordinary Go compiler token stream (including
# inserted semicolons) must remain identical.
mkdir -p "$range_tmp/internal/audit"
go_file="$range_tmp/internal/audit/comment_probe.go"
cat > "$go_file" <<'GO'
package audit

// Initial documentation.
func sample() string {
	return "value" // inline note
}
GO
gofmt -w "$go_file"
git -C "$range_tmp" add internal/audit/comment_probe.go
git -C "$range_tmp" commit -qm go-comment-base
go_base="$(git -C "$range_tmp" rev-parse HEAD)"
sed -i 's/Initial documentation./Updated documentation./;s/inline note/updated inline note/' "$go_file"
git -C "$range_tmp" commit -qam ordinary-comments
range_output="$(cd "$range_tmp" && bash "$SCOPE" --range "$go_base" HEAD)"
! grep -q '=true$' <<<"$range_output"
go_comment_head="$(git -C "$range_tmp" rev-parse HEAD)"
# A changed string on a line containing a comment is not a prose change.
sed -i 's/"value"/"changed"/' "$go_file"
git -C "$range_tmp" commit -qam go-value-change
range_output="$(cd "$range_tmp" && bash "$SCOPE" --range "$go_comment_head" HEAD)"
grep -qx 'binary_changed=true' <<<"$range_output"
grep -qx 'go_targets=source:internal/audit' <<<"$range_output"
# Special comments affect compilation or tool behavior.
git -C "$range_tmp" checkout -q --detach "$go_comment_head"
sed -i '1i//go:build arm64\n' "$go_file"
git -C "$range_tmp" commit -qam go-build-directive
range_output="$(cd "$range_tmp" && bash "$SCOPE" --range "$go_comment_head" HEAD)"
grep -qx 'go_changed=true' <<<"$range_output"
git -C "$range_tmp" checkout -q --detach "$go_comment_head"
sed -i '1i// +build arm64\n' "$go_file"
git -C "$range_tmp" commit -qam legacy-build-directive
range_output="$(cd "$range_tmp" && bash "$SCOPE" --range "$go_comment_head" HEAD)"
grep -qx 'go_changed=true' <<<"$range_output"
git -C "$range_tmp" checkout -q --detach "$go_comment_head"
sed -i '1i//line alternate.go:100' "$go_file"
git -C "$range_tmp" commit -qam line-directive
range_output="$(cd "$range_tmp" && bash "$SCOPE" --range "$go_comment_head" HEAD)"
grep -qx 'go_changed=true' <<<"$range_output"
git -C "$range_tmp" checkout -q --detach "$go_comment_head"
cat > "$go_file" <<'GO'
package audit

var raw = `
// This is a string, not a comment.
`
GO
git -C "$range_tmp" commit -qam raw-string-base
raw_base="$(git -C "$range_tmp" rev-parse HEAD)"
sed -i 's/This is a string/Changed runtime value/' "$go_file"
git -C "$range_tmp" commit -qam raw-string-change
range_output="$(cd "$range_tmp" && bash "$SCOPE" --range "$raw_base" HEAD)"
grep -qx 'go_changed=true' <<<"$range_output"
# A source-mode change must not inherit the ordinary-comment proof.
git -C "$range_tmp" checkout -q --detach "$go_comment_head"
git -C "$range_tmp" update-index --chmod=+x internal/audit/comment_probe.go
git -C "$range_tmp" commit -qm go-mode-change
range_output="$(cd "$range_tmp" && bash "$SCOPE" --range "$go_comment_head" HEAD)"
grep -qx 'go_changed=true' <<<"$range_output"

# A synthetic complete Browser proof inventory makes this a real graph
# regression, not a missing-root fallback. Ordinary tests remain narrow;
# transitive and removed helpers retain the relevant real acceptance.
graph_repo="$range_tmp/fixture-graph"
mkdir -p "$graph_repo/internal/browser"
git -C "$graph_repo" init -q
git -C "$graph_repo" config user.name scope-test
git -C "$graph_repo" config user.email scope-test@example.invalid
{
  printf 'package browser\n'
  GO111MODULE=off GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off go run "$ROOT/scripts/ci-go-test-scope.go" --inventory |
    awk '$1=="internal/browser" { printf "func %s() { middle() }\n", $2 }'
} > "$graph_repo/internal/browser/hosted_test.go"
# The root refers to a test-defined type, but not its method name.
# Include its method set so implicit interface dispatch in product code
# cannot hide a transitive dependency in a different test file.
printf 'package browser\ntype fixture struct{}\nfunc middle() { _ = fixture{} }\n' > "$graph_repo/internal/browser/middle_test.go"
printf 'package browser\nfunc (fixture) Run() { leaf() }\n' > "$graph_repo/internal/browser/method_test.go"
printf 'package browser\nfunc leaf() { _ = 1 }\n' > "$graph_repo/internal/browser/leaf_test.go"
printf 'package browser\nfunc TestOrdinary() { _ = 1 }\n' > "$graph_repo/internal/browser/ordinary_test.go"
git -C "$graph_repo" add .
git -C "$graph_repo" commit -qm complete-graph
graph_base="$(git -C "$graph_repo" rev-parse HEAD)"
sed -i 's/_ = 1/_ = 2/' "$graph_repo/internal/browser/ordinary_test.go"
git -C "$graph_repo" commit -qam ordinary-test
ordinary_head="$(git -C "$graph_repo" rev-parse HEAD)"
graph_output="$(cd "$graph_repo" && bash "$SCOPE" --range "$graph_base" HEAD)"
grep -qx 'go_changed=true' <<< "$graph_output"
grep -qx 'browser_flow_changed=false' <<< "$graph_output"
sed -i 's/_ = 1/_ = 2/' "$graph_repo/internal/browser/leaf_test.go"
git -C "$graph_repo" commit -qam shared-leaf
graph_output="$(cd "$graph_repo" && bash "$SCOPE" --range "$graph_base" HEAD)"
grep -qx 'browser_flow_changed=true' <<< "$graph_output"
grep -qx 'root_trust_security_changed=false' <<< "$graph_output"
leaf_head="$(git -C "$graph_repo" rev-parse HEAD)"
git -C "$graph_repo" rm -q internal/browser/leaf_test.go
sed -i 's/leaf()/_ = 2/' "$graph_repo/internal/browser/method_test.go"
git -C "$graph_repo" commit -qam removed-leaf
graph_output="$(cd "$graph_repo" && bash "$SCOPE" --range "$leaf_head" HEAD)"
grep -qx 'browser_flow_changed=true' <<< "$graph_output"

# Exercise the actual batched reader's failure paths through the classifier.
# Only this disposable repository's Git subprocess is mocked; all other
# commands delegate to the installed Git. An ordinary change with valid
# framing is narrow (above); every malformed response must retain the
# affected Browser proof without selecting unrelated Root/installation.
frame_bin="$range_tmp/frame-bin"
mkdir "$frame_bin"
real_git="$(command -v git)"
cat > "$frame_bin/git" <<'PYTHON'
#!/usr/bin/env python3
import os
import subprocess
import sys

git = os.environ["REAL_GIT"]
args = sys.argv[1:]
mode = os.environ["FRAME_FAULT"]
tree = args[:3] == ["ls-tree", "-r", "-z"]
batch = args == ["cat-file", "--batch"]
if (mode.startswith("tree-") and tree) or (not mode.startswith("tree-") and batch):
    data = subprocess.check_output([git, *args], input=sys.stdin.buffer.read() if batch else None)
    assert data
    if tree:
        assert data.endswith(b"\x00")
        data = data[:-1] if mode == "tree-nul" else b"\x00" + data
    else:
        header, payload = data.split(b"\n", 1)
        oid, kind, length = header.split()
        size = int(length)
        assert payload[size:size+1] == b"\n"
        if mode == "identity":
            oid = (b"1" if oid[:1] == b"0" else b"0") + oid[1:]
            data = b" ".join((oid, kind, length)) + b"\n" + payload
        elif mode == "truncated":
            # Keep the declared size valid relative to the complete
            # response length but leave the actual payload incomplete.
            data = header + b"\n" + payload[:max(0, size-1)]
        elif mode == "separator":
            data = header + b"\n" + payload[:size] + b"x" + payload[size+1:]
        elif mode == "trailing":
            data += b"x"
        else:
            raise AssertionError(mode)
    with open(os.environ["FRAME_WITNESS"], "a") as witness:
        witness.write(mode + "\n")
    sys.stdout.buffer.write(data)
else:
    os.execv(git, [git, *args])
PYTHON
chmod +x "$frame_bin/git"
for fault in tree-nul tree-empty identity truncated separator trailing; do
  witness="$range_tmp/frame-$fault"
  graph_output="$(cd "$graph_repo" && PATH="$frame_bin:$PATH" REAL_GIT="$real_git" FRAME_FAULT="$fault" FRAME_WITNESS="$witness" bash "$SCOPE" --range "$graph_base" "$ordinary_head")"
  grep -qx "$fault" "$witness"
  grep -qx 'go_targets=test:internal/browser' <<< "$graph_output"
  grep -qx 'browser_flow_changed=true' <<< "$graph_output"
  grep -qx 'root_trust_security_changed=false' <<< "$graph_output"
  grep -qx 'installed_runtime_changed=false' <<< "$graph_output"
done
echo 'Batched Git proof framing: 6 malformed-response fallbacks PASS'

# The external TestMain fixture root must follow transitive helpers on
# either side of a committed range, without selecting an ordinary test.
mkdir -p "$graph_repo/internal/executor"
{
  printf 'package executor\n'
  GO111MODULE=off GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off go run "$ROOT/scripts/ci-go-test-scope.go" --inventory |
    awk '$1=="internal/executor" && $2!="TestMain" { print $2 }' | sort -u |
    awk '{ printf "func %s() {}\n", $1 }'
} > "$graph_repo/internal/executor/hosted_test.go"
printf 'package executor\nfunc TestMain() { runLocalMCPFixture() }\n' > "$graph_repo/internal/executor/entry_test.go"
printf 'package executor\nfunc runLocalMCPFixture() { helper() }\n' > "$graph_repo/internal/executor/fixture_test.go"
printf 'package executor\nfunc helper() { _ = 1 }\n' > "$graph_repo/internal/executor/helper_test.go"
printf 'package executor\nfunc TestOrdinary() { _ = 1 }\n' > "$graph_repo/internal/executor/ordinary_test.go"
git -C "$graph_repo" add internal/executor
git -C "$graph_repo" commit -qm installed-executable-graph
installed_base="$(git -C "$graph_repo" rev-parse HEAD)"
sed -i 's/_ = 1/_ = 2/' "$graph_repo/internal/executor/ordinary_test.go"
git -C "$graph_repo" commit -qam unrelated-executor-test
graph_output="$(cd "$graph_repo" && bash "$SCOPE" --range "$installed_base" HEAD)"
grep -qx 'installed_runtime_changed=false' <<< "$graph_output"
grep -qx 'root_execution_changed=false' <<< "$graph_output"
sed -i 's/_ = 1/_ = 2/' "$graph_repo/internal/executor/helper_test.go"
git -C "$graph_repo" commit -qam installed-helper
graph_output="$(cd "$graph_repo" && bash "$SCOPE" --range "$installed_base" HEAD)"
grep -qx 'installed_runtime_changed=true' <<< "$graph_output"
grep -qx 'root_execution_changed=true' <<< "$graph_output"
grep -qx 'go_targets=test:internal/executor' <<< "$graph_output"
grep -qx 'root_install_changed=false' <<< "$graph_output"
grep -qx 'credential_changed=false' <<< "$graph_output"
grep -qx 'platform_changed=false' <<< "$graph_output"
installed_helper_head="$(git -C "$graph_repo" rev-parse HEAD)"
git -C "$graph_repo" rm -q internal/executor/helper_test.go
sed -i 's/helper()/_ = 2/' "$graph_repo/internal/executor/fixture_test.go"
git -C "$graph_repo" commit -qam installed-removed-helper
graph_output="$(cd "$graph_repo" && bash "$SCOPE" --range "$installed_helper_head" HEAD)"
grep -qx 'installed_runtime_changed=true' <<< "$graph_output"
grep -qx 'root_execution_changed=true' <<< "$graph_output"
# A missing native proof tool cannot omit the installed external consumer.
mkdir "$range_tmp/no-go"
printf '#!/usr/bin/env bash\nexit 1\n' > "$range_tmp/no-go/go"
chmod +x "$range_tmp/no-go/go"
graph_output="$(cd "$graph_repo" && PATH="$range_tmp/no-go:$PATH" bash "$SCOPE" --files internal/executor/ordinary_test.go)"
grep -qx 'installed_runtime_changed=true' <<< "$graph_output"
grep -qx 'root_execution_changed=true' <<< "$graph_output"
echo 'Installed executable entrypoint dependency: transitive, removed and fallback cases PASS'

# The local validator must not report no runtime checks if uncommitted
# work exists. A tiny isolated operator fixture proves actual execution.
local_repo="$range_tmp/local-check"
mkdir -p "$local_repo/scripts" "$local_repo/tests" "$local_repo/docs"
cp "$ROOT/scripts/dev-check.sh" "$ROOT/scripts/ci-change-scope.sh" "$ROOT/scripts/ci-run-automation.sh" "$local_repo/scripts/"
cp "$ROOT/tests/install_docs_contract.py" "$local_repo/tests/"
printf 'Operator documentation.\n' > "$local_repo/docs/OPERATIONS.md"
git -C "$local_repo" init -q
git -C "$local_repo" config user.name scope-test
git -C "$local_repo" config user.email scope-test@example.invalid
git -C "$local_repo" add scripts tests docs
git -C "$local_repo" commit -qm local-base
local_base="$(git -C "$local_repo" rev-parse HEAD)"
printf 'README\n' > "$local_repo/README.md"
git -C "$local_repo" add README.md
git -C "$local_repo" commit -qm docs
printf '#!/usr/bin/env bash\necho DIRTY_PRESENTATION_WITNESS\n' > "$local_repo/tests/operator_presentation.sh"
local_output="$(cd "$local_repo" && bash scripts/dev-check.sh --base "$local_base" --head HEAD)"
grep -Fxq 'operator_presentation_changed=true' <<< "$local_output"
grep -Fxq 'DIRTY_PRESENTATION_WITNESS' <<< "$local_output"
if (cd "$local_repo" && bash scripts/dev-check.sh --base "$local_base" --head "$local_base"); then
  echo 'Local validation accepted a non-checked-out target' >&2; exit 1
fi
(cd "$local_repo" && bash scripts/dev-check.sh --base "$local_base" --head "$local_base" --plan >/dev/null)

# The dirty classifier retains index and filesystem modes, including when
# the repository's usual core.filemode setting ignores exec-bit changes.
dirty_plan(){
  (cd "$local_repo" && bash scripts/ci-change-scope.sh --worktree "$local_base")
}
rm "$local_repo/tests/operator_presentation.sh"
local_docs="$(git -C "$local_repo" rev-parse HEAD)"
ordinary="$(dirty_plan)"
grep -qx 'runtime_changed=false' <<< "$ordinary"
grep -qx 'install_docs_checks=true' <<< "$ordinary"
git -C "$local_repo" config core.filemode false
chmod +x "$local_repo/README.md"
grep -qx 'runtime_changed=true' <<< "$(dirty_plan)"
git -C "$local_repo" update-index --chmod=+x README.md
chmod -x "$local_repo/README.md"
grep -qx 'runtime_changed=true' <<< "$(dirty_plan)"
git -C "$local_repo" update-index --chmod=-x README.md
rm "$local_repo/README.md"
ln -s docs/OPERATIONS.md "$local_repo/README.md"
grep -qx 'runtime_changed=true' <<< "$(dirty_plan)"
git -C "$local_repo" add README.md
grep -qx 'runtime_changed=true' <<< "$(dirty_plan)"
git -C "$local_repo" checkout "$local_docs" -- README.md
printf 'Ordinary untracked docs.\n' > "$local_repo/docs/new.md"
grep -qx 'runtime_changed=false' <<< "$(dirty_plan)"
chmod +x "$local_repo/docs/new.md"
grep -qx 'runtime_changed=true' <<< "$(dirty_plan)"
rm "$local_repo/docs/new.md"
ln -s OPERATIONS.md "$local_repo/docs/new.md"
grep -qx 'runtime_changed=true' <<< "$(dirty_plan)"
rm "$local_repo/docs/new.md"
# Untracked scripts are selected AND syntax-checked before expensive tests.
printf '#!/usr/bin/env bash\nif then\n' > "$local_repo/tests/untracked-broken.sh"
if broken="$(cd "$local_repo" && bash scripts/dev-check.sh --base "$local_base" --head HEAD 2>&1)"; then
  echo 'Local validation missed malformed untracked shell source' >&2; exit 1
fi
grep -Fq 'tests/untracked-broken.sh:' <<< "$broken"
grep -Fq 'syntax error' <<< "$broken"
rm "$local_repo/tests/untracked-broken.sh"
# Every real manual fixture is syntax-checked by the common consumer; changing only
# a fixture must not require a product build or a hosted behavioral suite.
for fixture in tests/browser_cli_acceptance.sh scripts/optional-adapter-smoke.py tests/integrated_data_path.py tests/job_plan_acceptance.py tests/rust_native_acceptance.py tests/rust_native_baseline.py; do
  cp "$ROOT/$fixture" "$local_repo/$fixture"
done
manual_plan="$(bash "$SCOPE" --files tests/rust_native_acceptance.py)"
(cd "$local_repo" && printf '%s\n' "$manual_plan" | bash scripts/ci-run-automation.sh)
printf 'def invalid(:\n' >> "$local_repo/tests/rust_native_acceptance.py"
if broken="$(cd "$local_repo" && printf '%s\n' "$manual_plan" | bash scripts/ci-run-automation.sh 2>&1)"; then
  echo 'Manual Rust syntax error was silently ignored' >&2; exit 1
fi
grep -Fq 'tests/rust_native_acceptance.py' <<< "$broken"
grep -Fq 'SyntaxError' <<< "$broken"
cp "$ROOT/tests/rust_native_acceptance.py" "$local_repo/tests/rust_native_acceptance.py"
# ast.parse accepts this, but Python compilation must reject it.
printf '\nreturn\n' >> "$local_repo/tests/rust_native_acceptance.py"
if broken="$(cd "$local_repo" && printf '%s\n' "$manual_plan" | bash scripts/ci-run-automation.sh 2>&1)"; then
  echo 'Manual Rust compilation-level syntax error was silently ignored' >&2; exit 1
fi
grep -Fq 'tests/rust_native_acceptance.py' <<< "$broken"
grep -Fq "'return' outside function" <<< "$broken"
cp "$ROOT/tests/rust_native_acceptance.py" "$local_repo/tests/rust_native_acceptance.py"
test -z "$(find "$local_repo" -type f -name '*.pyc' -print)"
printf 'if then\n' >> "$local_repo/tests/browser_cli_acceptance.sh"
if broken="$(cd "$local_repo" && printf '%s\n' "$manual_plan" | bash scripts/ci-run-automation.sh 2>&1)"; then
  echo 'Manual shell syntax error was silently ignored' >&2; exit 1
fi
grep -Fq 'tests/browser_cli_acceptance.sh' <<< "$broken"
grep -Fq 'syntax error' <<< "$broken"
echo 'Manual fixture validation: valid, parser-level, compilation-level and shell syntax cases PASS'

# The common lightweight consumer rejects newly emitted unhandled checks.
if { bash "$SCOPE" --files AGENTS.md; echo 'unknown_future_checks=false'; } |
     bash "$ROOT/scripts/ci-run-automation.sh"; then
  echo 'Unknown lightweight check was silently ignored' >&2; exit 1
fi

echo 'CI change-scope tests passed'
