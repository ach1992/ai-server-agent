#!/usr/bin/env bash
set -Eeuo pipefail

# One plan for local and hosted validation. Unknown/shared inputs stay conservative.
flags=(runtime_changed go_changed binary_changed native_test_changed lsp_changed browser_flow_changed
  terminal_changed transfer_changed sql_changed shell_changed platform_changed platform_policy_changed debian_changed
  arm64_lifecycle_changed tunnel_lifecycle_changed cloudflare_security_changed root_trust_security_changed
  stable_provenance_changed stable_update_trust_changed operator_changed
  credential_changed credential_compatibility_changed credential_rollback_changed credential_activation_changed shell_dap_changed browser_client_changed
  installed_profile_changed installed_runtime_changed installed_console_changed installed_go_changed
  operator_profile_changed operator_runtime_changed operator_menu_changed operator_presentation_changed
  root_install_changed root_runtime_changed root_execution_changed root_workspace_changed root_probe_changed root_cloudflare_handoff_changed
  stable_bootstrap_changed stable_installer_changed source_ref_changed cloudflare_guidance_changed cloudflare_pagination_changed automation_changed scope_checks reuse_checks package_plan_checks workflow_checks release_source_checks install_docs_checks manual_fixture_checks resource_manifest_changed release_artifact_changed installed_lifecycle_changed)
for flag in "${flags[@]}"; do printf -v "$flag" false; done
go_targets=()
menu_labels_only=false
declare -A go_comment_only=()
fixture_base=-
fixture_head=WORKTREE
force_full_runtime=false

set_all_runtime(){
  local flag
  for flag in "${flags[@]}"; do
    case "$flag" in
      automation_changed|scope_checks|reuse_checks|package_plan_checks|workflow_checks|release_source_checks|install_docs_checks) ;;
      *) printf -v "$flag" true ;;
    esac
  done
  go_targets=(all)
}

set_all(){
  set_all_runtime
  automation_changed=true
  scope_checks=true
  reuse_checks=true
  package_plan_checks=true
  workflow_checks=true
  release_source_checks=true
  install_docs_checks=true
}

# Independent acceptance surfaces, not a single "anything Go" switch.
set_operator(){
  operator_profile_changed=true
  operator_runtime_changed=true
  operator_menu_changed=true
  operator_presentation_changed=true
  installed_profile_changed=true
  installed_runtime_changed=true
  installed_console_changed=true
  root_runtime_changed=true
}

set_tunnel_lifecycle(){
  tunnel_lifecycle_changed=true
  arm64_lifecycle_changed=true
  installed_lifecycle_changed=true
}
set_installation(){
  root_install_changed=true
  root_cloudflare_handoff_changed=true
  root_workspace_changed=true
  installed_lifecycle_changed=true
  installed_go_changed=true
  credential_changed=true
  credential_activation_changed=true
  shell_dap_changed=true
  set_operator
}

set_shared_runtime(){
  browser_flow_changed=true
  lsp_changed=true
  terminal_changed=true
  transfer_changed=true
  sql_changed=true
  root_execution_changed=true
  root_workspace_changed=true
  root_probe_changed=true
  shell_dap_changed=true
  installed_lifecycle_changed=true
  installed_runtime_changed=true
  installed_go_changed=true
}

set_shared_control(){
  set_shared_runtime
  root_install_changed=true
  root_cloudflare_handoff_changed=true
  root_runtime_changed=true
  installed_profile_changed=true
  credential_changed=true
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
  if [ "$root_install_changed" = true ] || [ "$root_runtime_changed" = true ] ||
     [ "$root_execution_changed" = true ] || [ "$root_workspace_changed" = true ] ||
     [ "$root_probe_changed" = true ] || [ "$root_cloudflare_handoff_changed" = true ]; then
    root_trust_security_changed=true
  fi
  if [ "$operator_runtime_changed" = true ] || [ "$operator_profile_changed" = true ] ||
     [ "$operator_menu_changed" = true ] || [ "$operator_presentation_changed" = true ]; then
    operator_changed=true
  fi
  if [ "$stable_bootstrap_changed" = true ] || [ "$stable_installer_changed" = true ]; then
    stable_provenance_changed=true
  fi
  local installed_acceptance=false
  if [ "$installed_profile_changed" = true ] || [ "$installed_runtime_changed" = true ] ||
     [ "$installed_console_changed" = true ] || [ "$installed_go_changed" = true ]; then
    installed_acceptance=true
  fi
  # Credential migration follows its established clean-purge lifecycle.
  if [ "$credential_changed" = true ]; then
    installed_lifecycle_changed=true
    credential_compatibility_changed=true
    credential_rollback_changed=true
  fi
  printf 'installed_acceptance=%s\n' "$installed_acceptance"
  for flag in "${flags[@]}"; do printf '%s=%s\n' "$flag" "${!flag}"; done
  # Core, Go acceptance and protected aggregate are separate execution paths.
  local core=false go_acceptance=false
  if [ "$binary_changed" = true ] || [ "$shell_changed" = true ] ||
     [ "$root_install_changed" = true ] || [ "$operator_changed" = true ] ||
     [ "$credential_compatibility_changed" = true ] || [ "$credential_rollback_changed" = true ] || [ "$credential_activation_changed" = true ] ||
     [ "$installed_lifecycle_changed" = true ] || [ "$installed_acceptance" = true ] ||
     [ "$shell_dap_changed" = true ] || [ "$cloudflare_guidance_changed" = true ] || [ "$cloudflare_pagination_changed" = true ] || [ "$source_ref_changed" = true ] || [ "$browser_client_changed" = true ] ||
     [ "$resource_manifest_changed" = true ] ||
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

# The native declaration graph owns actual hosted test fixture dependencies.
# If the proof tool is unavailable, retain the affected package's hosted
# suites; ordinary unrelated packages never need this analysis.
select_test_fixtures(){
  local proof line path
  [ "$#" -gt 0 ] || return 0
  if command -v go >/dev/null 2>&1 &&
     proof="$(GO111MODULE=off GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off go run "$(dirname "${BASH_SOURCE[0]}")/ci-go-test-scope.go" "$fixture_base" "$fixture_head" "$@" 2>/dev/null)"; then
    while IFS= read -r line; do
      [ -n "$line" ] || continue
      case "$line" in
        browser_flow_changed=true|terminal_changed=true|transfer_changed=true|lsp_changed=true|sql_changed=true|shell_dap_changed=true|installed_lifecycle_changed=true|installed_runtime_changed=true|root_execution_changed=true|root_workspace_changed=true|root_probe_changed=true)
          printf -v "${line%=*}" true ;;
        *) echo 'invalid Go fixture scope output' >&2; return 1 ;;
      esac
    done <<<"$proof"
    return
  fi
  echo 'Go fixture dependency proof unavailable; retaining affected hosted suites' >&2
  for path in "$@"; do
    case "$path" in
      internal/browser/*) browser_flow_changed=true ;;
      internal/mcp/*) lsp_changed=true; sql_changed=true ;;
      internal/executor/*)
        browser_flow_changed=true; terminal_changed=true; transfer_changed=true
        lsp_changed=true; sql_changed=true; shell_dap_changed=true
        installed_lifecycle_changed=true; installed_runtime_changed=true
        root_execution_changed=true; root_workspace_changed=true; root_probe_changed=true ;;
    esac
  done
}

classify_paths(){
  local path
  local -a fixture_tests=()
  while IFS= read -r -d '' path; do
    if [ "${go_comment_only[$path]:-false}" = true ]; then continue; fi
    case "$path" in
      README.md|docs/OPERATIONS.md)
        install_docs_checks=true
        continue ;;
      AGENTS.md|SECURITY.md|LICENSE|.gitignore|docs/*.md)
        continue ;;
      tests/browser_cli_acceptance.sh|scripts/optional-adapter-smoke.py|tests/integrated_data_path.py|tests/job_plan_acceptance.py|tests/rust_native_acceptance.py|tests/rust_native_baseline.py)
        manual_fixture_checks=true
        continue ;;
      # Unrecognized executable/data files, including in docs/, must not
      # inherit the prose exemption.
      internal/*.go|cmd/*.go|examples/*.go|tests/*.go)
        mark_go "$path" ;;
      scripts/dev-check.sh|tests/ci_change_scope.sh|tests/ci_pr_validation_reuse.sh|scripts/ci-reuse-pr-validation.sh|scripts/ci-latest-main-run.sh|scripts/ci-run-automation.sh|tests/release_source_snapshot.sh) ;;
      *.sh) shell_changed=true ;;
    esac
    case "$path" in
      internal/browser/*_test.go|internal/executor/*_test.go|internal/mcp/*_test.go)
        fixture_tests+=("$path")
        # Retain existing adjacent feature/installed proof selection for
        # these test surfaces (some host-specific tests remain manual).
        case "$path" in
          internal/executor/terminal_wait_test.go) terminal_changed=true ;;
          internal/executor/workspace_text_search_test.go) sql_changed=true ;;
          internal/executor/workspace_transfer_landlock_test.go|internal/mcp/workspace_transfer_acceptance_test.go)
            transfer_changed=true; sql_changed=true; lsp_changed=true
            root_workspace_changed=true; installed_runtime_changed=true ;;
          internal/executor/code_inspect_test.go|internal/executor/lsp_client_test.go|internal/mcp/code_inspect_acceptance_test.go)
            lsp_changed=true; sql_changed=true ;;
          internal/executor/environment_test.go) root_probe_changed=true; installed_go_changed=true ;;
          internal/executor/shared_runtime_fixtures_test.go) set_shared_runtime ;;
        esac
        continue ;;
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
      internal/executor/lsp_*|internal/executor/code_inspect*|internal/mcp/code_inspect*|internal/executor/code_*acceptance_test.go)
        lsp_changed=true
        sql_changed=true
        runtime_changed=true ;;
      internal/browser/runtime/*)
        mark_go internal/browser/browser.go
        browser_flow_changed=true ;;
      internal/browser/*|internal/executor/browser_*|internal/mcp/browser_*|internal/systemexec/javascript_browser*|tests/browser_flow_ci.sh)
        browser_flow_changed=true
        runtime_changed=true
        # Host account/install identity is owned by install.sh; the real
        # Browser job exercises the broker, mapped UID and pinned runtime.
        ;;
      internal/executor/terminal*|internal/mcp/terminal*|internal/executor/runtime_terminal*)
        terminal_changed=true ;;
      internal/executor/workspace*|internal/mcp/workspace*|internal/executor/files*|internal/executor/worktree*)
        transfer_changed=true
        sql_changed=true
        lsp_changed=true
        root_workspace_changed=true
        installed_runtime_changed=true ;;
      internal/managedincus/testdata/*)
        runtime_changed=true; go_changed=true; go_targets+=(test:internal/managedincus) ;;
      internal/executor/dap_shell*|internal/executor/shell_dap*|internal/executor/dap_cgroup*|internal/executor/dap_debuggee*)
        shell_dap_changed=true
        installed_lifecycle_changed=true ;;
      internal/executor/dap_*|internal/mcp/debug*|internal/systemexec/*dap*|internal/systemexec/python_debugpy*)
        # Native optional DAP acceptance is host-specific; ordinary Go
        # tests retain broker/containment regressions.
        ;;
      internal/executor/service_*|internal/serviceaccess/*|cmd/ai-server-agent/service_access*|internal/mcp/service_*|internal/managedincus/*|internal/mcp/managed*|internal/executor/managed_*)
        browser_flow_changed=true ;;
      internal/cachemaintenance/*)
        # The installed manager and timer invoke this worker engine. A
        # source change invalidates installed maintenance evidence even when
        # incremental PR validation reuses the unchanged shell lifecycle.
        installed_console_changed=true ;;
      internal/executor/php_index*|internal/executor/php_cache*)
        lsp_changed=true ;;
      internal/executor/repository*|internal/mcp/repository*|internal/executor/environment*|internal/mcp/environment*)
        root_probe_changed=true
        installed_go_changed=true ;;
      internal/localmcp/*.go|internal/executor/local_mcp.go)
        # The local client is consumed by the worker-side MCP implementation,
        # not by the unrelated installer, Browser or SQL/LSP runtimes. Go's
        # import graph selects every downstream package; the real root proof
        # and installed MCP identity/catalog/call/cleanup prove its boundary.
        root_execution_changed=true
        installed_runtime_changed=true ;;
      internal/mcp/local_mcp.go)
        # Public Local MCP registration/forwarding is exercised by the
        # installed authenticated runtime fixture and affected Go tests.
        installed_runtime_changed=true ;;
      internal/executor/job_capacity*|internal/executor/worker_admission*|internal/executor/runtime_list*|internal/executor/runtime_page.go)
        installed_runtime_changed=true ;;
      internal/executor/jobs*|internal/executor/job_claims*|internal/executor/sync_output*|internal/executor/output*)
        root_execution_changed=true
        installed_runtime_changed=true
        installed_lifecycle_changed=true ;;
      internal/audit/*|internal/executor/audit.go)
        # Audit is shared by broker admissions and installed job lifecycle,
        # but has no dependency on profile, credential migration or UI.
        browser_flow_changed=true
        installed_lifecycle_changed=true ;;
      internal/manifest/*)
        browser_flow_changed=true
        installed_profile_changed=true ;;
      internal/mcp/tls.go)
        # Native TLS/bearer behavior is tested directly in the MCP package.
        ;;
      internal/credential/*)
        credential_changed=true
        credential_activation_changed=true
        browser_flow_changed=true
        installed_profile_changed=true
        installed_runtime_changed=true ;;
      internal/config/runtime.go)
        operator_runtime_changed=true
        root_runtime_changed=true
        installed_runtime_changed=true
        set_shared_runtime ;;
      internal/config/config.go|cmd/ai-server-agent/main.go)
        set_shared_control
        operator_runtime_changed=true
        operator_profile_changed=true
        installed_console_changed=true ;;
      internal/mcp/server.go|internal/mcp/control_plane.go)
        set_shared_control ;;
      internal/mcp/text_fallback.go|internal/mcp/prerequisite_guidance.go|examples/*.go)
        ;;
      internal/executor/executor.go|internal/executor/identity.go)
        set_shared_runtime
        root_install_changed=true ;;
      internal/executor/foundation.go|internal/executor/sessions.go|internal/executor/pinned_group.go|internal/executor/protocol.go|internal/policy/*|internal/secretoutput/*|internal/systemexec/binary.go|internal/systemexec/versioned_binary.go)
        set_shared_runtime ;;
      internal/systemexec/bash_lsp.go|internal/systemexec/phpactor.go|internal/systemexec/python_ty.go|internal/systemexec/rust_analyzer.go|internal/systemexec/typescript.go|internal/systemexec/web_lsp.go)
        # Optional native adapters have their own source and provisioned
        # acceptance; changing one does not change the pinned gopls proof.
        ;;
      internal/executor/*|internal/mcp/*|internal/systemexec/*|cmd/*)
        set_shared_control ;;
      install.sh)
        set_tunnel_lifecycle
        runtime_changed=true; shell_changed=true; platform_changed=true; platform_policy_changed=true; debian_changed=true
        arm64_lifecycle_changed=true; stable_installer_changed=true
        stable_update_trust_changed=true; source_ref_changed=true
        release_artifact_changed=true
        set_installation ;;
      manage.sh|tunnel.sh)
        runtime_changed=true; shell_changed=true
        if [ "$menu_labels_only" = true ]; then
          operator_presentation_changed=true
        else
          set_tunnel_lifecycle
          cloudflare_security_changed=true; cloudflare_guidance_changed=true; cloudflare_pagination_changed=true; stable_update_trust_changed=true
          set_installation
        fi ;;
      tests/openai_tunnel.sh|tests/openai_tunnel_native.py|tests/openai_tunnel_installed.py)
        runtime_changed=true; shell_changed=true
        set_tunnel_lifecycle ;;
      update.sh)
        set_tunnel_lifecycle
        runtime_changed=true; shell_changed=true
        stable_update_trust_changed=true; source_ref_changed=true
        root_install_changed=true; credential_changed=true
        credential_activation_changed=true ;;
      uninstall.sh|ensure-lifecycle-lock.sh)
        set_tunnel_lifecycle
        runtime_changed=true; shell_changed=true; arm64_lifecycle_changed=true
        root_install_changed=true
        installed_lifecycle_changed=true ;;
      scripts/release-candidate-version.txt)
        runtime_changed=true; release_artifact_changed=true ;;
      tests/install_docs_contract.py)
        automation_changed=true; install_docs_checks=true ;;
      tests/release_source_snapshot.sh)
        automation_changed=true; release_source_checks=true ;;
      scripts/build-release.sh)
        automation_changed=true; release_source_checks=true
        runtime_changed=true; shell_changed=true; stable_installer_changed=true
        release_artifact_changed=true ;;
      scripts/release-arches.txt)
        runtime_changed=true; platform_policy_changed=true
        arm64_lifecycle_changed=true; release_artifact_changed=true ;;
      scripts/install-stable.sh)
        runtime_changed=true; shell_changed=true; platform_policy_changed=true
        stable_bootstrap_changed=true ;;
      tests/stable_bootstrap.sh)
        runtime_changed=true; shell_changed=true; stable_bootstrap_changed=true ;;
      tests/fresh_cloudflare_handoff.sh)
        runtime_changed=true; shell_changed=true; root_cloudflare_handoff_changed=true ;;
      tests/cloudflare_conflict_guidance.sh)
        runtime_changed=true; shell_changed=true; cloudflare_guidance_changed=true ;;
      tests/cloudflare_rulesets_pagination.sh)
        runtime_changed=true; shell_changed=true; cloudflare_pagination_changed=true ;;
      tests/cloudflare_*.sh)
        runtime_changed=true; shell_changed=true; cloudflare_security_changed=true ;;
      tests/root_trust_boundary.sh)
        runtime_changed=true; shell_changed=true; root_install_changed=true
        installed_lifecycle_changed=true; arm64_lifecycle_changed=true ;;
      tests/root_trust_migration.sh|tests/privileged_install_paths.sh|tests/worker_home_migration.sh|tests/installed_manager_trust.sh|tests/browser_account_identity*.sh)
        runtime_changed=true; shell_changed=true; root_install_changed=true ;;
      scripts/ci-debian-compatibility.sh)
        runtime_changed=true; shell_changed=true; debian_changed=true ;;
      tests/platform_compatibility.sh)
        runtime_changed=true; shell_changed=true; platform_policy_changed=true ;;
      tests/credential_activation_response.sh)
        runtime_changed=true; shell_changed=true; credential_activation_changed=true ;;
      tests/credential_version_compatibility.sh)
        runtime_changed=true; shell_changed=true; credential_compatibility_changed=true ;;
      tests/credential_installed_rollback.sh)
        runtime_changed=true; shell_changed=true; credential_rollback_changed=true ;;
      tests/credential_baseline.sh)
        runtime_changed=true; shell_changed=true; credential_compatibility_changed=true; credential_rollback_changed=true ;;
      tests/credential_*.sh)
        runtime_changed=true; shell_changed=true; credential_changed=true ;;
      tests/installed_go_environment.sh)
        runtime_changed=true; shell_changed=true; installed_go_changed=true ;;
      tests/runtime_settings.sh)
        runtime_changed=true; shell_changed=true; operator_runtime_changed=true ;;
      tests/runtime_settings_root.sh)
        runtime_changed=true; shell_changed=true; root_runtime_changed=true ;;
      tests/environment_profiles.sh)
        runtime_changed=true; shell_changed=true; operator_profile_changed=true ;;
      tests/operator_menu.sh)
        runtime_changed=true; shell_changed=true; operator_menu_changed=true ;;
      tests/operator_presentation.sh)
        runtime_changed=true; shell_changed=true; operator_presentation_changed=true ;;
      tests/installed_runtime_settings.sh)
        runtime_changed=true; shell_changed=true; installed_runtime_changed=true ;;
      tests/installed_environment_profiles.sh|tests/installed_first_run.py|tests/test_installed_first_run.py)
        runtime_changed=true; shell_changed=true; installed_profile_changed=true ;;
      tests/installed_operator_console.sh|tests/installed_maintenance.sh)
        runtime_changed=true; shell_changed=true; installed_console_changed=true ;;
      tests/source_ref_resolution.sh)
        runtime_changed=true; shell_changed=true; source_ref_changed=true ;;
      tests/installed_browser_auth_smoke.py|tests/test_installed_browser_auth_smoke.py)
        runtime_changed=true; browser_client_changed=true ;;
      scripts/dev-check.sh)
        automation_changed=true; scope_checks=true ;;
      tests/ci_change_scope.sh)
        automation_changed=true; scope_checks=true ;;
      scripts/ci-reuse-pr-validation.sh|scripts/ci-latest-main-run.sh|tests/ci_pr_validation_reuse.sh)
        automation_changed=true; reuse_checks=true ;;
      scripts/ci-go-packages.py|tests/test_ci_go_packages.py)
        automation_changed=true; package_plan_checks=true ;;
      scripts/ci-change-scope.sh|scripts/ci-menu-labels.py|scripts/ci-go-comments.go|scripts/ci-go-test-scope.go|scripts/ci-run-automation.sh|tests/ci_fixture_inventory.py|scripts/ci-prepare-trusted-install-paths.sh|.github/workflows/*)
        # A routing/workflow edit can affect every gate. Validate it once.
        set_all ;;
      go.mod|go.sum)
        # Module dependencies affect the complete Go binary, not the
        # independent shell-only updater/bootstrap/Cloudflare fixtures.
        runtime_changed=true; go_changed=true; binary_changed=true
        go_targets=(all)
        set_shared_control
        operator_runtime_changed=true
        operator_profile_changed=true
        installed_console_changed=true ;;
      *) set_all_runtime ;;
    esac
  done
  if [ "$force_full_runtime" = true ]; then
    set_all_runtime
  elif [ "${#fixture_tests[@]}" -gt 0 ]; then
    select_test_fixtures "${fixture_tests[@]}"
  fi
  # A known empty tree diff needs no product tests. Missing/unknown event
  # identity is handled separately and remains a full-validation fallback.
  emit_scope
}

possible_go_comment_edit(){
  local base="$1" head="$2" path="$3"
  # These specific Go files are also read as raw source by existing CI
  # assertions or the release builder. Their comments are not proven inert.
  case "$path" in
    internal/executor/executor.go|internal/executor/foundation.go|internal/executor/jobs.go|internal/executor/job_storage.go|internal/executor/sync_output.go|internal/executor/protocol.go|internal/audit/audit.go|internal/browser/browser.go|internal/browser/runtimepin/paths.go|internal/mcp/server.go|cmd/ai-server-agent/main.go)
      return 1 ;;
  esac
  [[ "$path" =~ ^(internal|cmd|examples|tests)/[a-zA-Z0-9_./-]+\.go$ ]] || return 1
  git diff --no-ext-diff --no-textconv --unified=0 "$base" "$head" -- "$path" |
    awk '
      /^diff --git/ { hunk=0 }
      /^@@/ { hunk=1; next }
      hunk && /^[+-]/ {
        line=substr($0,2); changed++
        if (line !~ /\/\// && line !~ /^[[:space:]]*$/) bad=1
      }
      END { exit !(changed && !bad) }
    '
}

check_path_modes(){
  local path="$1" oldmode="$2" newmode="$3"
  case "$path" in
    README.md|AGENTS.md|SECURITY.md|LICENSE|.gitignore|docs/*.md)
      if [[ ! "$oldmode" =~ ^(000000|100644)$ || ! "$newmode" =~ ^(000000|100644)$ ]]; then
        force_full_runtime=true
      fi ;;
    *)
      if [[ ! "$oldmode" =~ ^(000000|100644|100755)$ || ! "$newmode" =~ ^(000000|100644|100755)$ ]]; then
        force_full_runtime=true
      fi ;;
  esac
}

classify_range() (
  local base="$1" head="$2" sha
  for sha in "$base" "$head"; do
    git cat-file -e "$sha^{commit}" 2>/dev/null || {
      echo "unknown commit for validation scope: $sha" >&2
      exit 2
    }
  done
  fixture_base="$base"; fixture_head="$head"
  local result native=false path ref raw oldmode newmode oldsha newsha status proof
  local -a comment_candidates=() paths=()
  local inventory
  inventory="$(mktemp)"
  trap 'rm -f -- "$inventory"' EXIT
  git diff --raw --no-renames -z "$base" "$head" > "$inventory"
  while IFS= read -r -d '' raw && IFS= read -r -d '' path; do
    read -r oldmode newmode oldsha newsha status <<< "${raw#:}"
    paths+=("$path")
    check_path_modes "$path" "$oldmode" "$newmode"
    case "$path" in
      *.go)
        if [ "$oldmode" = 100644 ] && [ "$newmode" = "$oldmode" ] &&
           [ "$status" = M ] && possible_go_comment_edit "$base" "$head" "$path"; then
          comment_candidates+=("$path")
        fi ;;
    esac
  done < "$inventory"
  if [ "${#paths[@]}" -eq 0 ]; then
    emit_scope
    return
  fi
  if [ "${#comment_candidates[@]}" -gt 0 ] && command -v go >/dev/null 2>&1; then
    # No setup-go, module download, product compilation or test is needed.
    # Toolchain/proof failures leave the ordinary validation plan intact.
    if proof="$(GO111MODULE=off GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off go run "$(dirname "${BASH_SOURCE[0]}")/ci-go-comments.go" "$base" "$head" "${comment_candidates[@]}" 2>/dev/null)"; then
      while IFS= read -r path; do
        [ -z "$path" ] || go_comment_only["$path"]=true
      done <<<"$proof"
    fi
  fi
  if ! git diff --quiet "$base" "$head" -- manage.sh &&
     python3 -B "$(dirname "${BASH_SOURCE[0]}")/ci-menu-labels.py" "$base" "$head"; then
    menu_labels_only=true
  fi
  result="$(printf '%s\0' "${paths[@]}" | classify_paths)"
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
    ':(exclude,glob)docs/**/*.md'
  for path in "${paths[@]}"; do
    [[ "$path" == *_test.go ]] || continue
    for ref in "$base" "$head"; do
      if git cat-file -e "$ref:$path" 2>/dev/null &&
         git show "$ref:$path" | grep -E '^//(go:build| \+build)' >/dev/null; then
        native=true
      fi
    done
  done
  if [ "$native" = true ]; then
    result="${result/native_test_changed=false/native_test_changed=true}"
  fi
  printf '%s\n' "$result"
)

classify_worktree() (
  local base="$1" inventory untracked raw path oldmode newmode ignored actual mode result native=false
  local -a paths=()
  local -A seen=()
  git cat-file -e "$base^{commit}"
  fixture_base="$base"; fixture_head=WORKTREE
  inventory="$(mktemp)"
  untracked="$(mktemp)"
  trap 'rm -f -- "$inventory" "$untracked"' EXIT
  git -c core.filemode=true diff --raw --no-renames -z "$base" -- . >"$inventory"
  git -c core.filemode=true diff --cached --raw --no-renames -z "$base" -- . >>"$inventory"
  git -c core.filemode=true diff --raw --no-renames -z -- . >>"$inventory"
  git ls-files --others --exclude-standard -z -- . >"$untracked"
  while IFS= read -r -d '' raw && IFS= read -r -d '' path; do
    read -r oldmode newmode ignored <<<"${raw#:}"
    check_path_modes "$path" "$oldmode" "$newmode"
    seen["$path"]=true
  done <"$inventory"
  while IFS= read -r -d '' path; do
    seen["$path"]=true
  done <"$untracked"
  for path in "${!seen[@]}"; do
    # Inspect the actual worktree object, not just the index mode. The
    # index can differ from the file read by local tests. Do not follow links.
    actual=000000
    if [ -L "$path" ]; then
      actual=120000
    elif [ -f "$path" ]; then
      mode="$(stat -c '%a' -- "$path")"
      actual=100644
      if (( (8#$mode & 0111) != 0 )); then actual=100755; fi
    elif [ -e "$path" ]; then
      actual=040000
    fi
    check_path_modes "$path" 000000 "$actual"
    paths+=("$path")
    if [[ "$path" == *_test.go ]]; then
      if { [ -f "$path" ] && [ ! -L "$path" ] &&
           grep -Eq '^//(go:build| \+build)' "$path"; } ||
         { git cat-file -e "$base:$path" 2>/dev/null &&
           git show "$base:$path" | grep -E '^//(go:build| \+build)' >/dev/null; }; then
        native=true
      fi
    fi
  done
  if [ "${#paths[@]}" -eq 0 ]; then
    emit_scope
    return
  fi
  result="$(printf '%s\0' "${paths[@]}" | classify_paths)"
  if [ "$native" = true ]; then
    result="${result/native_test_changed=false/native_test_changed=true}"
  fi
  printf '%s\n' "$result"
)

if [ "${1:-}" = "--worktree" ]; then
  [ "$#" -eq 2 ] || { echo 'usage: ci-change-scope.sh --worktree BASE' >&2; exit 2; }
  classify_worktree "$2"
  exit 0
fi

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
  set_all_runtime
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
  workflow_dispatch)
    # Default manual preparation is only the existing release artifact
    # contract, after both exact main-push validations are proven. It cannot
    # stand in for those push runs at publication. Preserve explicit full
    # regression when the operator actually requests it.
    full="$(jq -er '(.inputs // {}) | .full_validation as $v |
      if $v == true or $v == "true" then "true"
      elif $v == null or $v == false or $v == "false" then "false"
      else error("invalid full_validation input") end' "$GITHUB_EVENT_PATH")"
    if [ "$full" = true ]; then
      set_all_runtime
      emit_scope
      exit 0
    fi
    sha="${GITHUB_SHA:-}"
    if [ "${GITHUB_REF:-}" != refs/heads/main ] || ! [[ "$sha" =~ ^[0-9a-f]{40}$ ]] ||
       [ "$(git rev-parse HEAD)" != "$sha" ]; then
      echo 'Artifact-only preparation requires the exact checked-out main commit; select main or request full_validation.' >&2
      exit 2
    fi
    for workflow in ci.yml security.yml; do
      if ! run_id="$(bash "$(dirname "${BASH_SOURCE[0]}")/ci-latest-main-run.sh" "$workflow" "$sha")"; then
        printf 'Artifact-only preparation requires successful latest exact main-push %s for %s. Resolve that push validation first (full_validation remains available for deliberate regression).\n' "$workflow" "$sha" >&2
        exit 2
      fi
      printf 'Reusing successful exact main-push %s run %s for artifact preparation.\n' "$workflow" "$run_id" >&2
    done
    runtime_changed=true
    release_artifact_changed=true
    emit_scope
    exit 0
    ;;
  *)
    set_all_runtime
    emit_scope
    exit 0
    ;;
esac

if [ -z "$base" ] || [ -z "$head" ] || [[ "$base" =~ ^0+$ ]]; then
  set_all_runtime
  emit_scope
  exit 0
fi

for sha in "$base" "$head"; do
  if ! git cat-file -e "$sha^{commit}" 2>/dev/null; then
    git fetch --no-tags --depth=1 origin "$sha"
  fi
done

classify_range "$base" "$head"
