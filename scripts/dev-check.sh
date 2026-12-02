#!/usr/bin/env bash
set -Eeuo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
SCOPE="$ROOT/scripts/ci-change-scope.sh"
BASE=''
HEAD_REF=HEAD
PLAN_ONLY=false

usage(){
  cat <<'USAGE'
usage: scripts/dev-check.sh [--base REF] [--head REF] [--plan]

Runs safe local pre-push validation selected from the same conservative path
classifier used by GitHub Actions. Privileged/system lifecycle suites remain CI
or dedicated-test-environment responsibilities; this helper reports them.
USAGE
}

while [ "$#" -gt 0 ]; do
  case "$1" in
    --base)
      [ "$#" -ge 2 ] || { usage >&2; exit 2; }
      BASE="$2"
      shift 2
      ;;
    --head)
      [ "$#" -ge 2 ] || { usage >&2; exit 2; }
      HEAD_REF="$2"
      shift 2
      ;;
    --plan)
      PLAN_ONLY=true
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      usage >&2
      exit 2
      ;;
  esac
done

cd "$ROOT"

if [ -z "$BASE" ]; then
  if git rev-parse --verify --quiet refs/remotes/origin/main >/dev/null; then
    BASE=origin/main
  elif git rev-parse --verify --quiet refs/heads/main >/dev/null; then
    BASE=main
  else
    echo 'cannot infer base; pass --base REF' >&2
    exit 2
  fi
fi

git rev-parse --verify "$BASE^{commit}" >/dev/null
git rev-parse --verify "$HEAD_REF^{commit}" >/dev/null

if [ "$PLAN_ONLY" = false ] &&
   [ "$(git rev-parse "$HEAD_REF^{commit}")" != "$(git rev-parse HEAD)" ]; then
  echo 'Local execution uses the checked-out worktree. Check out --head first, or use --plan for an arbitrary commit.' >&2
  exit 2
fi
scope="$(bash "$SCOPE" --range "$BASE" "$HEAD_REF")"
if [ "$PLAN_ONLY" = false ] && [ -n "$(git status --porcelain --untracked-files=all)" ]; then
  inventory="$(mktemp)"
  trap 'rm -f -- "$inventory"' EXIT
  git diff --no-renames --name-only -z "$BASE" -- . > "$inventory"
  git ls-files --others --exclude-standard -z >> "$inventory"
  mapfile -d '' -t paths < "$inventory"
  rm -f -- "$inventory"
  trap - EXIT
  if [ "${#paths[@]}" -gt 0 ]; then
    scope="$(bash "$SCOPE" --files "${paths[@]}")"
  else
    scope="$(bash "$SCOPE" --range "$BASE" "$BASE")"
  fi
  echo 'Local validation includes the actual dirty worktree; it is not exact-commit evidence.' >&2
fi
printf '%s\n' "$scope"

flag(){
  local name="$1"
  printf '%s\n' "$scope" | sed -n "s/^$name=//p"
}

cat <<EOF_PLAN
local_plan:
  automation_checks=$(flag automation_changed)
  go_checks=$(flag go_changed)
  go_targets=$(flag go_targets)
  shell_checks=$(flag shell_changed)
  normal_ci=$(flag runtime_changed)
  platform_policy=$(flag platform_policy_changed)
  debian_platform=$(flag debian_changed)
  arm64_lifecycle=$(flag arm64_lifecycle_changed)
  security_cloudflare=$(flag cloudflare_security_changed)
  security_root_trust=$(flag root_trust_security_changed)
  security_stable_provenance=$(flag stable_provenance_changed)
  security_stable_update=$(flag stable_update_trust_changed)
EOF_PLAN

if [ "$PLAN_ONLY" = true ]; then
  exit 0
fi

if [ "$(flag automation_changed)" = true ]; then
  for source in scripts/ci-change-scope.sh scripts/dev-check.sh scripts/ci-reuse-pr-validation.sh tests/ci_change_scope.sh tests/ci_pr_validation_reuse.sh; do
    bash -n "$source"
  done
  if [ "$(flag scope_checks)" = true ]; then bash tests/ci_change_scope.sh; fi
  if [ "$(flag reuse_checks)" = true ]; then bash tests/ci_pr_validation_reuse.sh; fi
  if [ "$(flag package_plan_checks)" = true ]; then
    python3 -B -m unittest discover -s tests -p 'test_ci_go_packages.py'
  fi
  if [ "$(flag release_source_checks)" = true ]; then bash tests/release_source_snapshot.sh; fi
fi

if [ "$(flag go_changed)" = true ]; then
  selected="$(python3 -B scripts/ci-go-packages.py "$(flag go_targets)")"
  mapfile -t packages <<< "$selected"
  printf 'Affected Go packages:\n%s\n' "$selected"
  unformatted="$(go list -f '{{.Dir}}' "${packages[@]}" | while IFS= read -r dir; do gofmt -l "$dir"/*.go; done)"
  if [ -n "$unformatted" ]; then
    printf 'gofmt required for:\n%s\n' "$unformatted" >&2
    exit 1
  fi
  go vet "${packages[@]}"
  cc="${CC:-$(go env CC)}"
  if [ -n "$cc" ] && command -v "${cc%% *}" >/dev/null 2>&1; then
    CGO_ENABLED=1 go test -race -vet=off -count=1 "${packages[@]}"
  else
    go test -count=1 "${packages[@]}"
    echo "Local race tests deferred to CI: no C compiler is available."
  fi
fi

# Each safe operator test owns its own fixture.
if [ "$(flag operator_runtime_changed)" = true ] || [ "$(flag operator_profile_changed)" = true ]; then
  fixture="$(mktemp -d)"
  trap 'rm -rf -- "$fixture"' EXIT
  CGO_ENABLED=0 go build -trimpath -o "$fixture/ai-server-agent" ./cmd/ai-server-agent
  if [ "$(flag operator_runtime_changed)" = true ]; then
    ASA_RUNTIME_TEST_BINARY="$fixture/ai-server-agent" bash tests/runtime_settings.sh
  fi
  if [ "$(flag operator_profile_changed)" = true ]; then
    ASA_PROFILE_TEST_BINARY="$fixture/ai-server-agent" bash tests/environment_profiles.sh
  fi
fi
if [ "$(flag operator_menu_changed)" = true ]; then bash tests/operator_menu.sh; fi
if [ "$(flag operator_presentation_changed)" = true ]; then bash tests/operator_presentation.sh; fi

if [ "$(flag fixture_changed)" = true ]; then
  python3 -c 'import ast; from pathlib import Path; [ast.parse(Path(n).read_text(), filename=n) for n in ("scripts/optional-adapter-smoke.py", "tests/integrated_data_path.py")]'
fi
if [ "$(flag resource_manifest_changed)" = true ]; then
  python3 -c 'import json; from pathlib import Path; [json.loads(p.read_text()) for p in Path("resources/optional-adapters").rglob("*.json")]'
fi
if [ "$(flag platform_policy_changed)" = true ]; then
  bash tests/platform_compatibility.sh
fi

if [ "$(flag shell_changed)" = true ]; then
  while IFS= read -r -d '' source; do bash -n "$source"; done < <(git ls-files -z '*.sh')
fi

if [ "$(flag runtime_changed)" = false ] && [ "$(flag automation_changed)" = false ]; then
  echo 'No runtime or automation changes: no tests required.'
else
  echo 'Selected local development checks passed.'
  echo 'Privileged/platform/security suites shown in local_plan remain CI or dedicated-test-environment evidence.'
fi
