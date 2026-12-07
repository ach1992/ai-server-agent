#!/usr/bin/env bash
# Shared local/hosted execution of the lightweight validation plan.
# Read the classifier's complete output; no separately maintained CI flag
# projection. An unknown check flag is a planning error, not a silent skip.
set -Eeuo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"
plan="$(cat)"
declare -A selected=()
while IFS='=' read -r key value; do
  case "$key" in
    *_checks)
      case "$key" in
        scope_checks|reuse_checks|package_plan_checks|workflow_checks|release_source_checks|install_docs_checks|manual_fixture_checks) ;;
        *) echo "No lightweight validation consumer for $key" >&2; exit 1 ;;
      esac
      [[ "$value" = true || "$value" = false ]] || { echo "Invalid $key: $value" >&2; exit 1; }
      [ -z "${selected[$key]+present}" ] || { echo "Duplicate plan flag $key" >&2; exit 1; }
      selected["$key"]="$value" ;;
    automation_changed)
      [[ "$value" = true || "$value" = false ]] || exit 1
      [ -z "${selected[$key]+present}" ] || { echo "Duplicate plan flag $key" >&2; exit 1; }
      selected["$key"]="$value" ;;
  esac
done <<<"$plan"
for key in automation_changed scope_checks reuse_checks package_plan_checks workflow_checks release_source_checks install_docs_checks manual_fixture_checks; do
  [ -n "${selected[$key]:-}" ] || { echo "Missing plan flag $key" >&2; exit 1; }
done
if [ "${selected[automation_changed]}" = true ]; then
  for source in scripts/ci-change-scope.sh scripts/dev-check.sh scripts/ci-reuse-pr-validation.sh scripts/ci-latest-main-run.sh scripts/ci-run-automation.sh tests/ci_change_scope.sh tests/ci_pr_validation_reuse.sh tests/release_source_snapshot.sh; do
    bash -n "$source"
  done
fi
if [ "${selected[scope_checks]}" = true ]; then
  bash tests/ci_change_scope.sh
  python3 -B tests/ci_fixture_inventory.py
fi
if [ "${selected[reuse_checks]}" = true ]; then bash tests/ci_pr_validation_reuse.sh; fi
if [ "${selected[package_plan_checks]}" = true ]; then
  python3 -B -m unittest discover -s tests -p 'test_ci_go_packages.py'
fi
if [ "${selected[release_source_checks]}" = true ]; then bash tests/release_source_snapshot.sh; fi
if [ "${selected[install_docs_checks]}" = true ]; then python3 -B tests/install_docs_contract.py; fi
if [ "${selected[manual_fixture_checks]}" = true ]; then
  bash -n tests/browser_cli_acceptance.sh
  python3 -B - <<'PYTHON'
from pathlib import Path
for name in ("scripts/optional-adapter-smoke.py", "tests/integrated_data_path.py",
             "tests/job_plan_acceptance.py", "tests/rust_native_acceptance.py", "tests/rust_native_baseline.py"):
    # Compile in memory, including scope checks absent from AST-only parsing.
    # Do not execute the fixture or write bytecode.
    compile(Path(name).read_bytes(), name, "exec")
PYTHON
fi
if [ "${selected[workflow_checks]}" = true ]; then
  bad=0
  refs="$(sed -nE 's/^[[:space:]]*- uses:[[:space:]]+([^[:space:]#]+).*/\1/p' .github/workflows/*.yml)"
  while IFS= read -r ref; do
    [ -n "$ref" ] || continue
    if [[ "$ref" == ./* ]]; then continue; fi
    if [[ ! "$ref" =~ @[0-9a-f]{40}$ ]]; then
      echo "GitHub Action is not pinned to a full commit SHA: $ref" >&2
      bad=1
    fi
  done <<<"$refs"
  test "$bad" -eq 0
fi
