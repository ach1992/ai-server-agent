#!/usr/bin/env bash
set -Eeuo pipefail

# One plan for local and hosted validation. Unknown/shared inputs stay conservative.
flags=(runtime_changed go_changed go_source_changed binary_changed native_test_changed lsp_changed browser_flow_changed
  terminal_changed transfer_changed sql_changed shell_changed platform_changed platform_policy_changed debian_changed
  arm64_lifecycle_changed cloudflare_security_changed root_trust_security_changed
  stable_provenance_changed stable_update_trust_changed operator_changed
  credential_changed credential_activation_changed shell_dap_changed browser_client_changed automation_changed scope_checks reuse_checks package_plan_checks workflow_checks fixture_changed resource_manifest_changed release_artifact_changed installed_lifecycle_changed)
for flag in "${flags[@]}"; do printf -v "$flag" false; done
go_targets=()

set_all(){
  local flag
  for flag in "${flags[@]}"; do printf -v "$flag" true; done
  go_targets=(all)
}

set_shared_runtime(){
  browser_flow_changed=true
  lsp_changed=true
  terminal_changed=true
  transfer_changed=true
  sql_changed=true
  root_trust_security_changed=true
  operator_changed=true
  credential_changed=true
  credential_activation_changed=true
  shell_dap_changed=true
  installed_lifecycle_changed=true
}

mark_go(){
  local path="$1" dir kind
  runtime_changed=true
  go_changed=true
  dir="${path%/*}"
  if [[ "$path" == *_test.go ]]; then
    kind=test
  else
    kind=source
    go_source_changed=true
    if [[ "$path" == internal/* || "$path" == cmd/* ]]; then binary_changed=true; fi
  fi
  if [[ "$path" == *_arm64_test.go || "$path" == *_linux_arm64_test.go ]]; then native_test_changed=true; fi
  if [[ "$dir" =~ ^(internal|cmd|examples|tests)(/[a-zA-Z0-9_.-]+)*$ ]]; then
    go_targets+=("$kind:$dir")
  else
    go_targets=(all)
  fi
}

emit_scope(){
  local flag targets
  for flag in "${flags[@]}"; do printf '%s=%s\n' "$flag" "${!flag}"; done
  # Core, Go acceptance and protected aggregate are separate execution paths.
  local core=false go_acceptance=false
  if [ "$binary_changed" = true ] || [ "$shell_changed" = true ] ||
     [ "$root_trust_security_changed" = true ] || [ "$operator_changed" = true ] ||
     [ "$credential_changed" = true ] || [ "$credential_activation_changed" = true ] ||
     [ "$installed_lifecycle_changed" = true ] || [ "$browser_client_changed" = true ] ||
     [ "$fixture_changed" = true ] || [ "$resource_manifest_changed" = true ] ||
     [ "$release_artifact_changed" = true ] || [ "$stable_provenance_changed" = true ] ||
     [ "$stable_update_trust_changed" = true ] || [ "$cloudflare_security_changed" = true ] ||
     [ "$platform_changed" = true ] || [ "$platform_policy_changed" = true ]; then core=true; fi
  if [ "$go_changed" = true ] || [ "$terminal_changed" = true ] ||
     [ "$transfer_changed" = true ] || [ "$sql_changed" = true ] ||
     [ "$lsp_changed" = true ]; then go_acceptance=true; fi
  printf 'core_changed=%s\ngo_acceptance_changed=%s\n' "$core" "$go_acceptance"
  if [ "$go_changed" = true ]; then
    targets="$(printf '%s\n' "${go_targets[@]}" | sort -u | paste -sd, -)"
    printf 'go_targets=%s\n' "$targets"
  else
    printf 'go_targets=\n'
  fi
}

classify_paths(){
  local path
  while IFS= read -r -d '' path; do
    case "$path" in
      README.md|AGENTS.md|SECURITY.md|LICENSE|.gitignore|docs/*.md)
        continue ;;
      # Unrecognized executable/data files, including in docs/, must not
      # inherit the prose exemption.
      internal/*.go|cmd/*.go|examples/*.go|tests/*.go)
        mark_go "$path" ;;
      scripts/dev-check.sh|tests/ci_change_scope.sh|tests/ci_pr_validation_reuse.sh|scripts/ci-reuse-pr-validation.sh) ;;
      *.sh) shell_changed=true ;;
    esac
    case "$path" in
      internal/browser/*_test.go|internal/executor/browser_*_test.go|internal/mcp/browser_*_test.go|internal/executor/terminal_test.go|internal/executor/terminal_wait_test.go|internal/executor/workspace_transfer_landlock_test.go|internal/executor/workspace_root_acceptance_test.go|internal/mcp/workspace_transfer_acceptance_test.go|internal/executor/code_sql_materialized_test.go|internal/executor/code_sql_relation_moves_test.go|internal/executor/code_sql_select_alias_test.go|internal/mcp/code_sql_select_alias_acceptance_test.go|internal/executor/code_inspect_test.go|internal/executor/lsp_client_test.go|internal/mcp/code_inspect_acceptance_test.go|internal/executor/dap_shell_installed_ci_test.go|internal/executor/dap_shell_ipc_test.go|internal/executor/environment_test.go|internal/executor/executor_test.go|internal/executor/*_root_test.go|internal/executor/shared_runtime_fixtures_test.go)
        # These files contain hosted opt-in proofs or shared fixture code.
        ;;
      internal/*_test.go|cmd/*_test.go|examples/*_test.go|tests/*_test.go)
        continue ;;
    esac
    case "$path" in
      resources/optional-adapters/*.json)
        runtime_changed=true; resource_manifest_changed=true
        go_changed=true; go_targets+=(test:internal/systemexec) ;;
      internal/executor/code_sql*|internal/mcp/code_sql*|internal/systemexec/sql_lsp*)
        sql_changed=true
        runtime_changed=true ;;
      internal/executor/lsp_*|internal/executor/code_inspect*|internal/mcp/code_inspect*|internal/executor/code_*acceptance_test.go|internal/systemexec/*lsp*|internal/systemexec/phpactor*|internal/systemexec/python_ty*|internal/systemexec/rust_analyzer*)
        lsp_changed=true
        sql_changed=true
        runtime_changed=true ;;
      internal/browser/runtime/*)
        mark_go internal/browser/browser.go
        browser_flow_changed=true ;;
      internal/browser/*|internal/executor/browser_*|internal/mcp/browser_*|internal/systemexec/javascript_browser*|tests/browser_flow_ci.sh)
        browser_flow_changed=true
        runtime_changed=true
        if [[ "$path" == internal/executor/browser_* || "$path" == *sandbox* || "$path" == *isolation* || "$path" == *credential* || "$path" == *host_uid* ]]; then
          root_trust_security_changed=true
        fi ;;
      internal/executor/terminal*|internal/mcp/terminal*|internal/executor/runtime_terminal*)
        terminal_changed=true
        root_trust_security_changed=true ;;
      internal/executor/workspace*|internal/mcp/workspace*|internal/executor/files*|internal/executor/worktree*)
        transfer_changed=true
        sql_changed=true
        lsp_changed=true
        root_trust_security_changed=true ;;
      internal/managedincus/testdata/*)
        runtime_changed=true; go_changed=true; go_targets+=(test:internal/managedincus) ;;
      internal/executor/dap_shell*|internal/executor/shell_dap*|internal/executor/dap_cgroup*|internal/executor/dap_debuggee*)
        root_trust_security_changed=true
        shell_dap_changed=true
        installed_lifecycle_changed=true ;;
      internal/executor/dap_*|internal/mcp/debug*|internal/systemexec/*dap*|internal/systemexec/python_debugpy*)
        # Debugger behavior has its own Go tests; shared broker inputs below
        # still select the other real acceptance paths.
        root_trust_security_changed=true ;;
      internal/executor/service_*|internal/serviceaccess/*|cmd/ai-server-agent/service_access*|internal/mcp/service_*)
        browser_flow_changed=true
        root_trust_security_changed=true
        ;;
      internal/managedincus/*|internal/mcp/managed*|internal/executor/managed_*)
        browser_flow_changed=true
        root_trust_security_changed=true ;;
      internal/cachemaintenance/*)
        root_trust_security_changed=true ;;
      internal/executor/php_index*|internal/executor/php_cache*)
        lsp_changed=true ;;
      internal/executor/repository*|internal/mcp/repository*|examples/*.go)
        # Go package tests cover these independent paths.
        ;;
      internal/executor/*_root_test.go|internal/executor/*_acceptance_test.go|internal/executor/environment_test.go|internal/executor/executor_test.go|internal/executor/shared_runtime_fixtures_test.go)
        # Unclassified opt-in fixtures cannot safely be inferred from a suffix.
        set_shared_runtime ;;
      internal/*_test.go|cmd/*_test.go|tests/*_test.go)
        # Ordinary test-only changes select the owning Go package.
        ;;
      internal/audit/*|internal/config/*|internal/credential/*|internal/executor/*|internal/mcp/*|internal/policy/*|internal/manifest/*|internal/secretoutput/*|internal/systemexec/*|cmd/*)
        set_shared_runtime
        # These common inputs can change the binary's lifecycle and
        # authorization, but not the shell-only Cloudflare transactions or
        # release HTTP/digest implementation.
        ;;
      install.sh)
        runtime_changed=true; shell_changed=true; platform_changed=true; platform_policy_changed=true; debian_changed=true
        arm64_lifecycle_changed=true; root_trust_security_changed=true
        stable_provenance_changed=true; stable_update_trust_changed=true
        release_artifact_changed=true
        operator_changed=true; credential_changed=true; credential_activation_changed=true; cloudflare_security_changed=true; installed_lifecycle_changed=true ;;
      manage.sh)
        runtime_changed=true; shell_changed=true; arm64_lifecycle_changed=true
        cloudflare_security_changed=true; root_trust_security_changed=true
        operator_changed=true; credential_changed=true; credential_activation_changed=true; stable_update_trust_changed=true; installed_lifecycle_changed=true ;;
      update.sh)
        runtime_changed=true; shell_changed=true; root_trust_security_changed=true
        stable_update_trust_changed=true; credential_changed=true; credential_activation_changed=true; installed_lifecycle_changed=true ;;
      uninstall.sh|ensure-lifecycle-lock.sh)
        runtime_changed=true; shell_changed=true; arm64_lifecycle_changed=true
        root_trust_security_changed=true; cloudflare_security_changed=true; installed_lifecycle_changed=true ;;
      scripts/release-candidate-version.txt)
        runtime_changed=true; release_artifact_changed=true; stable_provenance_changed=true ;;
      scripts/build-release.sh)
        runtime_changed=true; shell_changed=true; stable_provenance_changed=true
        release_artifact_changed=true ;;
      scripts/release-arches.txt)
        runtime_changed=true; platform_policy_changed=true
        arm64_lifecycle_changed=true; release_artifact_changed=true ;;
      scripts/install-stable.sh)
        runtime_changed=true; shell_changed=true; platform_policy_changed=true
        stable_provenance_changed=true ;;
      tests/stable_bootstrap.sh)
        runtime_changed=true; shell_changed=true; stable_provenance_changed=true ;;
      tests/fresh_cloudflare_handoff.sh)
        runtime_changed=true; shell_changed=true; root_trust_security_changed=true; cloudflare_security_changed=true ;;
      tests/cloudflare_*.sh)
        runtime_changed=true; shell_changed=true; cloudflare_security_changed=true ;;
      tests/root_trust_boundary.sh)
        runtime_changed=true; shell_changed=true; root_trust_security_changed=true
        arm64_lifecycle_changed=true ;;
      tests/root_trust_migration.sh|tests/privileged_install_paths.sh|tests/worker_home_migration.sh|tests/installed_manager_trust.sh|tests/browser_account_identity*.sh)
        runtime_changed=true; shell_changed=true; root_trust_security_changed=true ;;
      scripts/ci-debian-compatibility.sh)
        runtime_changed=true; shell_changed=true; debian_changed=true ;;
      tests/platform_compatibility.sh)
        runtime_changed=true; shell_changed=true; platform_policy_changed=true ;;
      tests/credential_activation_response.sh)
        runtime_changed=true; shell_changed=true; credential_activation_changed=true ;;
      tests/credential_*.sh|tests/installed_go_environment.sh)
        runtime_changed=true; shell_changed=true; credential_changed=true
        root_trust_security_changed=true; installed_lifecycle_changed=true ;;
      tests/runtime_settings*.sh|tests/environment_profiles.sh|tests/operator_*.sh|tests/installed_*.sh)
        runtime_changed=true; shell_changed=true; operator_changed=true
        root_trust_security_changed=true; installed_lifecycle_changed=true ;;
      tests/source_ref_resolution.sh)
        runtime_changed=true; shell_changed=true; stable_update_trust_changed=true ;;
      tests/installed_browser_auth_smoke.py|tests/test_installed_browser_auth_smoke.py)
        runtime_changed=true; browser_client_changed=true ;;
      scripts/dev-check.sh)
        automation_changed=true ;;
      tests/ci_change_scope.sh)
        automation_changed=true; scope_checks=true ;;
      scripts/ci-reuse-pr-validation.sh|tests/ci_pr_validation_reuse.sh)
        automation_changed=true; reuse_checks=true ;;
      scripts/ci-go-packages.py|tests/test_ci_go_packages.py)
        automation_changed=true; package_plan_checks=true ;;
      scripts/ci-change-scope.sh|scripts/ci-prepare-trusted-install-paths.sh|.github/workflows/*)
        # A routing/workflow edit can affect every gate. Validate it once.
        set_all ;;
      go.mod|go.sum)
        set_all ;;
      tests/browser_cli_acceptance.sh|scripts/optional-adapter-smoke.py|tests/integrated_data_path.py)
        runtime_changed=true; fixture_changed=true ;;
      *) set_all ;;
    esac
  done
  # A known empty tree diff needs no product tests. Missing/unknown event
  # identity is handled separately and remains a full-validation fallback.
  emit_scope
}

classify_range(){
  local base="$1" head="$2" sha
  for sha in "$base" "$head"; do
    git cat-file -e "$sha^{commit}" 2>/dev/null || {
      echo "unknown commit for validation scope: $sha" >&2
      exit 2
    }
  done
  local result native=false path ref
  result="$(git diff --no-renames --name-only -z "$base" "$head" | classify_paths)"
  if ! grep -qE "^[a-z_]+_changed=true$" <<<"$result"; then
    printf '%s\n' "$result"
    return
  fi
  git diff --check "$base" "$head" -- . \
    ':(exclude)README.md' \
    ':(exclude)AGENTS.md' \
    ':(exclude)SECURITY.md' \
    ':(exclude)LICENSE' \
    ':(exclude).gitignore' \
    ':(exclude)docs/**/*.md'
  while IFS= read -r -d '' path; do
    [[ "$path" == *_test.go ]] || continue
    for ref in "$base" "$head"; do
      if git cat-file -e "$ref:$path" 2>/dev/null &&
         git show "$ref:$path" | grep -E '^//(go:build| \+build)' >/dev/null; then
        native=true
      fi
    done
  done < <(git diff --no-renames --name-only -z "$base" "$head")
  if [ "$native" = true ]; then
    result="${result/native_test_changed=false/native_test_changed=true}"
  fi
  printf '%s\n' "$result"
}

if [ "${1:-}" = "--files" ]; then
  shift
  [ "$#" -gt 0 ] || { echo 'usage: ci-change-scope.sh --files PATH...' >&2; exit 2; }
  printf '%s\0' "$@" | classify_paths
  exit 0
fi

if [ "${1:-}" = "--range" ]; then
  [ "$#" -eq 3 ] || { echo 'usage: ci-change-scope.sh --range BASE HEAD' >&2; exit 2; }
  classify_range "$2" "$3"
  exit 0
fi

: "${GITHUB_EVENT_NAME:=}"
: "${GITHUB_EVENT_PATH:=}"
[ -n "$GITHUB_EVENT_PATH" ] && [ -r "$GITHUB_EVENT_PATH" ] || {
  set_all
  emit_scope
  exit 0
}

base=''
head=''
case "$GITHUB_EVENT_NAME" in
  pull_request)
    base="$(jq -r '.pull_request.base.sha // empty' "$GITHUB_EVENT_PATH")"
    head="$(jq -r '.pull_request.head.sha // empty' "$GITHUB_EVENT_PATH")"
    ;;
  push)
    base="$(jq -r '.before // empty' "$GITHUB_EVENT_PATH")"
    head="$(jq -r '.after // empty' "$GITHUB_EVENT_PATH")"
    ;;
  *)
    set_all
    emit_scope
    exit 0
    ;;
esac

if [ -z "$base" ] || [ -z "$head" ] || [[ "$base" =~ ^0+$ ]]; then
  set_all
  emit_scope
  exit 0
fi

for sha in "$base" "$head"; do
  if ! git cat-file -e "$sha^{commit}" 2>/dev/null; then
    git fetch --no-tags --depth=1 origin "$sha"
  fi
done

classify_range "$base" "$head"
