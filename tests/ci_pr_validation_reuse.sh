#!/usr/bin/env bash
set -Eeuo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
SCRIPT="$ROOT/scripts/ci-reuse-pr-validation.sh"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/repo" "$tmp/fakebin"
cd "$tmp/repo"
git init -q
git config user.name 'ci-evidence-fixture'
git config user.email 'ci-evidence@example.invalid'
printf 'baseline\n' > source.txt
git add source.txt
git commit -qm baseline
git branch -M main
base="$(git rev-parse HEAD)"
git switch -qc candidate
printf 'validated PR content\n' > source.txt
git add source.txt
git commit -qm candidate
candidate="$(git rev-parse HEAD)"
candidate_tree="$(git rev-parse HEAD^{tree})"
git switch -q main
git checkout -q "$candidate" -- source.txt
git add source.txt
git commit -qm 'squash merged candidate'
merged="$(git rev-parse HEAD)"
[ "$(git rev-parse HEAD^{tree})" = "$candidate_tree" ]

# Reproduce a GitHub merge commit: exact validated head as second parent.
git switch -qc merge-case "$base"
git merge --no-ff -qm 'merge validated PR' "$candidate"
[ "$(git rev-parse HEAD^{tree})" = "$candidate_tree" ]
[ "$(git show -s --format='%P' HEAD)" = "$base $candidate" ]

# Different second parent with an identical tree is not valid PR evidence.
git switch -qc foreign-head "$base"
git checkout -q "$candidate" -- source.txt
git add source.txt
git commit -qm 'foreign candidate with matching tree'
foreign_head="$(git rev-parse HEAD)"
[ "$foreign_head" != "$candidate" ]
git switch -qc mismatched-parent-case "$base"
git merge --no-ff -qm 'merge different second parent' "$foreign_head"
[ "$(git rev-parse HEAD^{tree})" = "$candidate_tree" ]

# A matching second parent still cannot cover additional merge edits.
git switch -qc changed-merge-case "$base"
git merge --no-ff --no-commit -q "$candidate"
printf 'untested merge edit\n' > extra.txt
git add extra.txt
git commit -qm 'merge with unreviewed content'
[ "$(git rev-parse HEAD^{tree})" != "$candidate_tree" ]

# Octopus commits do not represent a single validated PR merge.
octopus_commit="$(printf 'octopus fixture\n' | git commit-tree "$candidate_tree" -p "$base" -p "$candidate" -p "$foreign_head")"
git switch -qc octopus-case "$octopus_commit"
[ "$(git rev-list --parents -n1 HEAD | wc -w)" -eq 4 ]
git switch -q main

cat > "$tmp/fakebin/gh" <<'MOCK_GH'
#!/usr/bin/env bash
set -Eeuo pipefail
[ "${1:-}" = api ] || exit 3
path="${2:-}"
case "$path" in
  "repos/$GITHUB_REPOSITORY/commits/$TEST_MAIN/pulls"*)
    # Legacy selector used an unpaged URI. New selector must ask for page 1
    # explicitly and PROVE that page 2 is empty, or refuse reuse.
    case "$path" in
      "repos/$GITHUB_REPOSITORY/commits/$TEST_MAIN/pulls") page=1 ;;
      "repos/$GITHUB_REPOSITORY/commits/$TEST_MAIN/pulls?per_page=100&page=1") page=1 ;;
      "repos/$GITHUB_REPOSITORY/commits/$TEST_MAIN/pulls?per_page=100&page=2") page=2 ;;
      *) echo "unexpected commit-pulls API request $path" >&2; exit 3 ;;
    esac
    printf '%s\n' "$path" >> "$MOCK_API_LOG"
    [ "${MOCK_CASE:-}" != api_error ] || exit 7
    if [ "$page" -eq 2 ]; then
      case "${MOCK_CASE:-}" in
        duplicate_later_page)
          jq -n --arg main "$TEST_MAIN" '[{number:92,state:"closed",
            merge_commit_sha:$main,base:{ref:"main",sha:"another-base"},
            head:{sha:"another-head",ref:"another-branch"}}]';;
        page2_unrelated_with_first_match)
          echo '[{"number":92,"merge_commit_sha":"0000000000000000000000000000000000000000"}]';;
        page2_api_error) exit 7;;
        page2_malformed_json) echo 'not-json';;
        page2_nonarray) echo '{"items":[]}';;
        page2_multiple_documents) printf '[]\n[]\n';;
        *) echo '[]';;
      esac
      exit 0
    fi
    if [ "${MOCK_CASE:-}" = no_pr ]; then echo '[]';exit 0;fi
    repo="$GITHUB_REPOSITORY"
    if [ "${MOCK_CASE:-}" = fork ];then repo='other/fork';fi
    base="$TEST_BASE"
    if [ "${MOCK_CASE:-}" = stale_base ];then base="$TEST_HEAD";fi
    jq -n --arg main "$TEST_MAIN" --arg head "$TEST_HEAD" --arg base "$base" --arg repo "$repo" \
      '[{number:91,state:"closed",merged_at:"2026-10-09T05:33:15Z",merge_commit_sha:$main,
          base:{ref:"main",sha:$base},head:{sha:$head,ref:"candidate",repo:{full_name:$repo}}}]' |
      if [ "${MOCK_CASE:-}" = ambiguous_pr ]; then jq '. + .'
      elif [ "${MOCK_CASE:-}" = second_same_merge_wrong_base ]; then
        jq '. + [ (.[0] | .number=92 | .base.sha="0000000000000000000000000000000000000000") ]'
      elif [ "${MOCK_CASE:-}" = missing_pr_number ]; then jq '.[0] |= del(.number)'
      elif [ "${MOCK_CASE:-}" = page1_malformed_json ]; then echo 'not-json'
      elif [ "${MOCK_CASE:-}" = page1_nonarray ]; then jq '{items:.}'
      elif [ "${MOCK_CASE:-}" = page1_multiple_documents ]; then cat; echo '[]'
      elif [ "${MOCK_CASE:-}" = page1_full_100 ] || [ "${MOCK_CASE:-}" = page1_oversized_101 ] || [ "${MOCK_CASE:-}" = many_99_one_match ]; then
        count=100
        if [ "${MOCK_CASE:-}" = page1_oversized_101 ];then count=101;fi
        if [ "${MOCK_CASE:-}" = many_99_one_match ];then count=99;fi
        jq --argjson count "$count" '.[0] as $target |
          . + [range(1;$count) | . as $i |
          ($target | .number=($i+100) | .merge_commit_sha="0000000000000000000000000000000000000000")]'
      else cat;fi
    ;;
  "repos/$GITHUB_REPOSITORY/git/commits/$TEST_HEAD")
    [ "${MOCK_CASE:-}" != failed_tree_lookup ] || exit 6
    tree="$TEST_HEAD_TREE"
    if [ "${MOCK_CASE:-}" = changed_tree ];then tree="$TEST_BASE_TREE";fi
    if [ "${3:-}" = --jq ];then echo "$tree";else jq -n --arg tree "$tree" '{tree:{sha:$tree}}';fi
    ;;
  "repos/$GITHUB_REPOSITORY/compare/$TEST_BASE...$TEST_HEAD")
    if [ "${MOCK_CASE:-}" = bad_ancestry ];then
      jq -n --arg head "$TEST_HEAD" '{status:"diverged",behind_by:1,merge_base_commit:{sha:$head}}'
    else
      jq -n --arg base "$TEST_BASE" '{status:"ahead",behind_by:0,merge_base_commit:{sha:$base}}'
    fi
    ;;
  "repos/$GITHUB_REPOSITORY/actions/workflows/ci.yml/runs?"*|"repos/$GITHUB_REPOSITORY/actions/workflows/security.yml/runs?"*)
    case "$path" in
      */ci.yml/*) kind=CI; key=ci;;
      */security.yml/*) kind=Security; key=security;;
    esac
    [ "${MOCK_CASE:-}" != "failed_${key}_lookup" ] || exit 7
    if [ "${MOCK_CASE:-}" = "missing_${key}" ]; then echo '{"total_count":0,"workflow_runs":[]}';exit 0;fi
    conclusion=success
    [ "${MOCK_CASE:-}" != "failed_${key}" ] || conclusion=failure
    jq -n --arg sha "$TEST_HEAD" --arg base "$TEST_BASE" --arg repo "$GITHUB_REPOSITORY" --arg result "$conclusion" \
      --arg kind "$kind" --arg key "$key" \
      '{total_count:1,workflow_runs:[{
        event:"pull_request",head_sha:$sha,head_branch:"candidate",
        head_repository:{full_name:$repo},repository:{full_name:$repo},
        path:(".github/workflows/"+$key+".yml"),
        display_title:($kind+" pull_request PR:91 REF:main BASE:"+$base+" HEAD:"+$sha),
        pull_requests:[{number:91,head:{sha:$sha,ref:"candidate"},base:{sha:$base,ref:"main"}}],
        created_at:"2026-10-09T05:16:57Z",updated_at:"2026-10-09T05:20:51Z",
        status:"completed",conclusion:$result,run_attempt:1
      }]}' |
      case "${MOCK_CASE:-}" in
        latest_ci_failure)
          jq '.workflow_runs += [(.workflow_runs[0]|.created_at="2026-10-09T05:23:00Z"|.updated_at="2026-10-09T05:25:51Z"|.conclusion="failure")] | .total_count=2';;
        latest_ci_pending)
          jq '.workflow_runs += [(.workflow_runs[0]|.created_at="2026-10-09T05:23:00Z"|.updated_at="2026-10-09T05:35:51Z"|.status="in_progress"|.conclusion=null)] | .total_count=2';;
        missing_ci_timestamp)
          jq '.workflow_runs[0] |= del(.updated_at)';;
        missing_ci_link|missing_security_link)
          jq '.workflow_runs[0] |= del(.pull_requests,.display_title)';;
        empty_ci_link_without_name|empty_security_link_without_name)
          jq '.workflow_runs[0].pull_requests=[] | .workflow_runs[0].display_title="PR title without canonical identity"';;
        empty_ci_link_valid_title|empty_security_link_valid_title|both_cleared)
          jq '.workflow_runs[0].pull_requests=[]';;
        ambiguous_ci_link|ambiguous_security_link)
          jq '.workflow_runs[0].pull_requests += [(.workflow_runs[0].pull_requests[0]|.number=92)]';;
        wrong_number_ci|wrong_number_security)
          jq '.workflow_runs[0].pull_requests[0].number=92';;
        wrong_base_ci|wrong_base_security)
          jq --arg sha "$TEST_HEAD" '.workflow_runs[0].pull_requests[0].base.sha=$sha';;
        wrong_base_ref_ci|wrong_base_ref_security)
          jq '.workflow_runs[0].pull_requests[0].base.ref="not-main"';;
        live_pr_head)
          jq --arg sha "$TEST_CURRENT_HEAD" '.workflow_runs[0].pull_requests[0].head.sha=$sha';;
        live_pr_head_wrong_title)
          jq --arg sha "$TEST_CURRENT_HEAD" '.workflow_runs[0].pull_requests[0].head.sha=$sha | .workflow_runs[0].display_title="untrusted title"';;
        live_pr_head_wrong_base_title)
          jq --arg sha "$TEST_CURRENT_HEAD" '.workflow_runs[0].pull_requests[0].head.sha=$sha | .workflow_runs[0].display_title |= sub("BASE:[0-9a-f]+";"BASE:0000000000000000000000000000000000000000")';;
        live_pr_head_wrong_ref)
          jq --arg sha "$TEST_CURRENT_HEAD" '.workflow_runs[0].pull_requests[0].head.sha=$sha | .workflow_runs[0].pull_requests[0].head.ref="unrelated"';;
        live_pr_head_wrong_base)
          jq --arg sha "$TEST_CURRENT_HEAD" --arg prior "$TEST_HEAD" '.workflow_runs[0].pull_requests[0].head.sha=$sha | .workflow_runs[0].pull_requests[0].base.sha=$prior';;
        wrong_head_ci|wrong_head_security)
          jq --arg sha "$TEST_BASE" '.workflow_runs[0].pull_requests[0].head.sha=$sha';;
        foreign_ci_only|foreign_security_only)
          jq '.workflow_runs[0].pull_requests[0].number=92 | .workflow_runs[0].display_title |= sub("PR:91";"PR:92")';;
        foreign_ci_masks_failure|foreign_security_masks_failure)
          jq '.workflow_runs[0].conclusion="failure" | .workflow_runs += [(.workflow_runs[0]|.pull_requests[0].number=92|.display_title |= sub("PR:91";"PR:92")|.created_at="2026-10-09T05:23:00Z"|.updated_at="2026-10-09T05:25:51Z"|.conclusion="success")] | .total_count=2';;
        foreign_ci_newer|foreign_security_newer)
          jq '.workflow_runs += [(.workflow_runs[0]|.pull_requests[0].number=92|.display_title |= sub("PR:91";"PR:92")|.created_at="2026-10-09T05:23:00Z"|.updated_at="2026-10-09T05:25:51Z")] | .total_count=2';;
        foreign_ci_cleared|foreign_security_cleared)
          jq '.workflow_runs[0].pull_requests=[] | .workflow_runs[0].display_title |= sub("PR:91";"PR:92")';;
        ambiguous_ci_cleared|ambiguous_security_cleared)
          jq '.workflow_runs[0].pull_requests=[] | .workflow_runs[0].display_title |= sub("BASE:[0-9a-f]+";"BASE:other")';;
        wrong_ref_ci_cleared|wrong_ref_security_cleared)
          jq '.workflow_runs[0].pull_requests=[] | .workflow_runs[0].display_title |= sub("REF:main";"REF:develop")';;
        # All these cases begin with a real completed/successful merged-PR
        # run. A newer same-head run has unresolved evidence. The older green
        # MUST NOT win merely because the uncertainty got filtered out.
        newer_ci_missing_link|newer_security_missing_link)
          jq '.workflow_runs += [(.workflow_runs[0] | del(.pull_requests,.display_title)
            | .created_at="2026-10-09T05:23:00Z" | .updated_at="2026-10-09T05:26:00Z")]
            | .total_count=2';;
        newer_ci_malformed_link|newer_security_malformed_link)
          jq '.workflow_runs += [(.workflow_runs[0] | .pull_requests="not-an-array"
            | .created_at="2026-10-09T05:23:00Z" | .updated_at="2026-10-09T05:26:00Z")]
            | .total_count=2';;
        newer_ci_ambiguous_link|newer_security_ambiguous_link)
          jq '.workflow_runs += [(.workflow_runs[0] | .pull_requests += [(.pull_requests[0]|.number=92)]
            | .created_at="2026-10-09T05:23:00Z" | .updated_at="2026-10-09T05:26:00Z")]
            | .total_count=2';;
        newer_ci_noncanonical_title|newer_security_noncanonical_title)
          jq '.workflow_runs += [(.workflow_runs[0] | .pull_requests=[] | .display_title="untrusted free-form title"
            | .created_at="2026-10-09T05:23:00Z" | .updated_at="2026-10-09T05:26:00Z")]
            | .total_count=2';;
        newer_ci_contradictory_title|newer_security_contradictory_title)
          jq '.workflow_runs += [(.workflow_runs[0] | .pull_requests[0].number=92
            | .created_at="2026-10-09T05:23:00Z" | .updated_at="2026-10-09T05:26:00Z")]
            | .total_count=2';;
        newer_ci_mismatched_base|newer_security_mismatched_base)
          jq '.workflow_runs += [(.workflow_runs[0] | .pull_requests[0].base.sha="0000000000000000000000000000000000000000"
            | .created_at="2026-10-09T05:23:00Z" | .updated_at="2026-10-09T05:26:00Z")]
            | .total_count=2';;
        newer_ci_missing_creation|newer_security_missing_creation)
          jq '.workflow_runs += [(.workflow_runs[0] | del(.created_at)
            | .updated_at="2026-10-09T05:26:00Z")] | .total_count=2';;
        newer_ci_bad_attempt|newer_security_bad_attempt)
          jq '.workflow_runs += [(.workflow_runs[0] | .run_attempt="bad"
            | .created_at="2026-10-09T05:23:00Z" | .updated_at="2026-10-09T05:26:00Z")]
            | .total_count=2';;
        newer_ci_exact_failed_attempt|newer_security_exact_failed_attempt)
          jq '.workflow_runs += [(.workflow_runs[0] | .run_attempt=2 | .conclusion="failure"
            | .created_at="2026-10-09T05:16:57Z" | .updated_at="2026-10-09T05:26:00Z")]
            | .total_count=2';;
        newer_ci_missing_branch|newer_security_missing_branch)
          jq '.workflow_runs += [(.workflow_runs[0] | del(.head_branch)
            | .created_at="2026-10-09T05:23:00Z" | .updated_at="2026-10-09T05:26:00Z")]
            | .total_count=2';;
        newer_ci_missing_repo|newer_security_missing_repo)
          jq '.workflow_runs += [(.workflow_runs[0] | del(.head_repository)
            | .created_at="2026-10-09T05:23:00Z" | .updated_at="2026-10-09T05:26:00Z")]
            | .total_count=2';;
        newer_ci_missing_path|newer_security_missing_path)
          jq '.workflow_runs += [(.workflow_runs[0] | del(.path)
            | .created_at="2026-10-09T05:23:00Z" | .updated_at="2026-10-09T05:26:00Z")]
            | .total_count=2';;
        newer_ci_same_timestamp_tie|newer_security_same_timestamp_tie)
          jq '.workflow_runs = [(.workflow_runs[0]|.conclusion="failure"), .workflow_runs[0]]
            | .total_count=2';;
        newer_ci_other_branch|newer_security_other_branch)
          jq '.workflow_runs += [(.workflow_runs[0] | .head_branch="different-source-branch"
            | .created_at="2026-10-09T05:23:00Z" | .updated_at="2026-10-09T05:26:00Z")]
            | .total_count=2';;
        newer_ci_postmerge|newer_security_postmerge)
          jq '.workflow_runs += [(.workflow_runs[0] | .created_at="2026-10-09T05:40:00Z"
            | .updated_at="2026-10-09T05:45:00Z" | .conclusion="failure")]
            | .total_count=2';;
        truncated_ci_list|truncated_security_list)
          jq '.total_count=101';;
        *) cat;;
      esac
    ;;
  *) echo "unexpected gh mock request $path" >&2; exit 3;;
esac
MOCK_GH
chmod 700 "$tmp/fakebin/gh"

export GITHUB_EVENT_NAME=push GITHUB_REF=refs/heads/main GITHUB_REPOSITORY=test-owner/test-repo
export GITHUB_SHA="$merged" GH_TOKEN=offline-test TEST_MAIN="$merged" TEST_BASE="$base" TEST_HEAD="$candidate"
export TEST_HEAD_TREE="$candidate_tree" TEST_BASE_TREE="$(git rev-parse "$base^{tree}")"
export PATH="$tmp/fakebin:$PATH" GITHUB_EVENT_PATH="$tmp/push.json"
export MOCK_API_LOG="$tmp/gh-api-paths.log"
jq -n --arg before "$base" --arg after "$merged" --arg repo "$GITHUB_REPOSITORY" \
  '{before:$before,after:$after,ref:"refs/heads/main",repository:{full_name:$repo},forced:false,deleted:false,created:false}' > "$GITHUB_EVENT_PATH"

select_fixture(){
  git switch -q "$1"
  GITHUB_SHA="$(git rev-parse HEAD)"
  TEST_MAIN="$GITHUB_SHA"
  export GITHUB_SHA TEST_MAIN
  jq -n --arg before "$base" --arg after "$GITHUB_SHA" --arg repo "$GITHUB_REPOSITORY" \
    '{before:$before,after:$after,ref:"refs/heads/main",repository:{full_name:$repo},forced:false,deleted:false,created:false}' > "$GITHUB_EVENT_PATH"
}

cases_checked=0
check(){
  local what="$1" want="$2" got
  ((cases_checked += 1))
  export MOCK_CASE="$what"
  : > "$MOCK_API_LOG"
  got="$(bash "$SCRIPT" 2>"$tmp/last-stderr")" || { echo "reuse proof unexpectedly failed: $what" >&2;cat "$tmp/last-stderr" >&2;exit 1; }
  [ "$got" = "reuse_validated_pr=$want" ] || {
    echo "bad evidence selection: case=$what got=$got want=$want" >&2
    cat "$tmp/last-stderr" >&2
    exit 1
  }
}

check matching_squash true
# A regular successful merge requires a complete associated-PR inventory.
grep -qF '/pulls?per_page=100&page=1' "$MOCK_API_LOG" || { echo 'PR page 1 not requested' >&2; exit 1; }
grep -qF '/pulls?per_page=100&page=2' "$MOCK_API_LOG" || { echo 'PR page 2 completeness probe not requested' >&2; exit 1; }
# The old selector incorrectly accepted a second matching PR on page 2.
check duplicate_later_page false
check many_99_one_match true
# The required jobs, protected PR validations and exact-SHA main artifact are
# separate paths; ensure the proof output is consumed by both workflows.
grep -qF 'reuse_validated_pr: ${{ steps.reuse.outputs.reuse_validated_pr }}' "$ROOT/.github/workflows/ci.yml"
grep -qF 'reuse_validated_pr: ${{ steps.reuse.outputs.reuse_validated_pr }}' "$ROOT/.github/workflows/security.yml"
grep -qF "needs.change-scope.outputs.reuse_validated_pr != 'true'" "$ROOT/.github/workflows/ci.yml"
grep -qF "needs.change-scope.outputs.reuse_validated_pr != 'true'" "$ROOT/.github/workflows/security.yml"
grep -qF "needs.change-scope.outputs.reuse_validated_pr == 'true'" "$ROOT/.github/workflows/ci.yml"
# Failure must dominate reuse for every required check (including the
# aggregate). A classifier can emit outputs before a post-action fails.
for spec in "ci.yml:6" "security.yml:4"; do
  workflow="${spec%:*}"
  count="${spec#*:}"
  [ "$(grep -Fc "always() && (needs.change-scope.result != 'success' || (needs.change-scope.outputs.reuse_validated_pr != 'true'" "$ROOT/.github/workflows/$workflow")" -eq "$count" ] || {
    echo "Required check may mask classifier failure in $workflow" >&2
    exit 1
  }
done
grep -qF 'gh run download "$run_id"' "$ROOT/.github/workflows/release.yml"
# The branch-protected `test` check must aggregate every independently
# selected acceptance job. Parallelizing installed tests must not leave their
# success optional merely because they run in a separate Actions job.
[ "$(grep -Fc '      - name: Selected fresh installed acceptance' "$ROOT/.github/workflows/ci.yml")" -eq 1 ] || {
  echo 'Installed acceptance step must run exactly once' >&2; exit 1;
}
# Keep one shared fresh installed setup after any selected credential lifecycle.
awk '
  /^  core-test:$/ { in_core=1; next }
  in_core && /^  [a-z0-9_-]+:$/ { exit }
  in_core && /- name: Real named-credential migration and historical Stable rollback refusal$/ { migration=NR }
  in_core && /- name: Selected fresh installed acceptance$/ { first=NR }
  END { if (migration == 0 || first <= migration) exit 1 }
' "$ROOT/.github/workflows/ci.yml" || {
  echo 'Selected installed acceptance must follow any selected core credential lifecycle' >&2
  exit 1
}
awk '
  /^  test:$/ { in_gate=1; next }
  in_gate && /^  [a-z0-9_-]+:$/ { exit }
  in_gate && /^    name: test$/ { name++ }
  in_gate && /needs: \[change-scope, core-test, go-race, browser-e2e-acceptance\]/ { needs++ }
  in_gate && /test "\$CLASSIFIER_RESULT" = success/ { classifier++ }
  in_gate && /require_selected "\$CORE_CHANGED" "\$CORE_RESULT"/ { core++ }
  in_gate && /require_selected "\$GO_CHANGED" "\$GO_RACE_RESULT"/ { race++ }
  in_gate && /require_selected "\$BROWSER_CHANGED" "\$BROWSER_RESULT"/ { browser++ }
  END { if (name != 1 || needs != 1 || classifier != 1 || core != 1 || race != 1 || browser != 1) exit 1 }
' "$ROOT/.github/workflows/ci.yml" || {
  echo 'Protected test check must require all selected exact-candidate acceptance' >&2; exit 1;
}
# One ordinary race run, with the native import-graph plan.
[ "$(grep -Fc 'go test -race -vet=off -count=1 "${packages[@]}"' "$ROOT/.github/workflows/ci.yml")" -eq 1 ] || {
  echo 'Scoped Go race suite must run once through its selected job' >&2; exit 1;
}
grep -qF '  go-race:' "$ROOT/.github/workflows/ci.yml"
grep -qF '          GO_RACE_RESULT: ${{ needs.go-race.result }}' "$ROOT/.github/workflows/ci.yml"
# Keep the real selected Go worker tests with the race shard; otherwise
# moving them into another job could skip the non-skipped acceptance proofs.
awk '
  /^  go-race:$/ { in_go=1; next }
  in_go && /^  [a-z0-9_-]+:$/ { exit }
  in_go && /- name: Non-skipped real tmux long-paste acceptance$/ { tmux++ }
  in_go && /- name: Non-skipped real worker\/Landlock transfer acceptance$/ { transfer++ }
  in_go && /- name: Provision trusted ripgrep for source-search and SQL worker acceptance$/ { ripgrep++; rg_line=NR }
  in_go && /- name: Scoped Go format, vet and race tests$/ { race_line=NR }
  in_go && /REAL_SEARCH_WORKER_LANDLOCK_PROOF_PASS/ { search++ }
  in_go && /- name: Non-skipped materialized SQL real worker\/Landlock acceptance$/ { sql++ }
  in_go && /- name: Non-skipped ordinary PostgreSQL relation-move Worker\/Landlock acceptance$/ { sql2++ }
  in_go && /- name: Non-skipped SQL SELECT alias worker and direct MCP acceptance$/ { alias++ }
  in_go && /- name: Real pinned gopls large-Go semantic acceptance$/ { gopls++ }
  END { if (tmux != 1 || transfer != 1 || ripgrep != 1 || !race_line || rg_line >= race_line || search != 1 || sql != 1 || sql2 != 1 || alias != 1 || gopls != 1) exit 1 }
' "$ROOT/.github/workflows/ci.yml" || {
  echo 'Required real Go-worker acceptance steps must stay on the race shard' >&2
  exit 1
}
# The main-only artifact job runs on a separate disposable runner. The PR
# test job's preparation does not carry over to its root installer check.
awk '
  /^  main-release-artifact:$/ { in_job=1; next }
  in_job && /^  [a-z0-9_-]+:$/ { exit }
  in_job && /run: sudo env GITHUB_ACTIONS=true RUNNER_ENVIRONMENT="\$RUNNER_ENVIRONMENT" bash scripts\/ci-prepare-trusted-install-paths\.sh/ { prep=NR }
  in_job && /sudo bash dist\/install\.sh --check/ { check=NR }
  END { if (!prep || !check || prep >= check) exit 1 }
' "$ROOT/.github/workflows/ci.yml" || {
  echo 'main-only release artifact must prepare trusted disposable-runner paths before root install check' >&2
  exit 1
}
# Ensure the fallback's trusted GitHub-event run-name contract remains in both
# workflows. No editable PR title, free-form workflow input, or user text.
grep -qF 'run-name: "CI ${{ github.event_name }} PR:${{ github.event.pull_request.number || '"'"'none'"'"' }} REF:${{ github.event.pull_request.base.ref || '"'"'none'"'"' }} BASE:${{ github.event.pull_request.base.sha || '"'"'none'"'"' }} HEAD:${{ github.event.pull_request.head.sha || github.sha }}"' "$ROOT/.github/workflows/ci.yml"
grep -qF 'run-name: "Security ${{ github.event_name }} PR:${{ github.event.pull_request.number || '"'"'none'"'"' }} REF:${{ github.event.pull_request.base.ref || '"'"'none'"'"' }} BASE:${{ github.event.pull_request.base.sha || '"'"'none'"'"' }} HEAD:${{ github.event.pull_request.head.sha || github.sha }}"' "$ROOT/.github/workflows/security.yml"
# Distinguish foreign PRs sharing the SAME head SHA/branch/workflow from the
# actual merged PR. Later foreign green must not mask failed/missing matching.
check empty_ci_link_valid_title true
check empty_security_link_valid_title true
check both_cleared true
check foreign_ci_newer true
check foreign_security_newer true
check newer_ci_postmerge true
check newer_security_postmerge true
check newer_ci_other_branch true
check newer_security_other_branch true
for scenario in no_pr api_error fork ambiguous_pr second_same_merge_wrong_base missing_pr_number stale_base changed_tree failed_tree_lookup bad_ancestry \
  page2_unrelated_with_first_match page2_api_error page2_malformed_json page2_nonarray page2_multiple_documents \
  page1_full_100 page1_oversized_101 page1_malformed_json page1_nonarray page1_multiple_documents \
  missing_ci failed_ci latest_ci_failure latest_ci_pending missing_ci_timestamp \
  missing_security failed_security failed_security_lookup \
  foreign_ci_only foreign_security_only foreign_ci_masks_failure foreign_security_masks_failure \
  missing_ci_link missing_security_link empty_ci_link_without_name empty_security_link_without_name \
  ambiguous_ci_link ambiguous_security_link wrong_number_ci wrong_number_security \
  wrong_base_ci wrong_base_security wrong_base_ref_ci wrong_base_ref_security \
  wrong_head_ci wrong_head_security foreign_ci_cleared foreign_security_cleared \
  ambiguous_ci_cleared ambiguous_security_cleared wrong_ref_ci_cleared wrong_ref_security_cleared \
  truncated_ci_list truncated_security_list \
  newer_ci_missing_link newer_security_missing_link \
  newer_ci_malformed_link newer_security_malformed_link \
  newer_ci_ambiguous_link newer_security_ambiguous_link \
  newer_ci_noncanonical_title newer_security_noncanonical_title \
  newer_ci_contradictory_title newer_security_contradictory_title \
  newer_ci_mismatched_base newer_security_mismatched_base \
  newer_ci_missing_creation newer_security_missing_creation \
  newer_ci_bad_attempt newer_security_bad_attempt \
  newer_ci_exact_failed_attempt newer_security_exact_failed_attempt \
  newer_ci_missing_branch newer_security_missing_branch \
  newer_ci_missing_repo newer_security_missing_repo \
  newer_ci_missing_path newer_security_missing_path \
  newer_ci_same_timestamp_tie newer_security_same_timestamp_tie;do
  check "$scenario" false
done

jq '.forced=true' "$GITHUB_EVENT_PATH" > "$tmp/changed.json"
cp "$tmp/changed.json" "$GITHUB_EVENT_PATH"
check matching_squash false
jq 'del(.forced)' "$GITHUB_EVENT_PATH" > "$tmp/changed.json"
cp "$tmp/changed.json" "$GITHUB_EVENT_PATH"
check matching_squash false
jq '.forced=false | .before=.after' "$GITHUB_EVENT_PATH" > "$tmp/changed.json"
cp "$tmp/changed.json" "$GITHUB_EVENT_PATH"
check matching_squash false
jq --arg before "$base" '.before=$before | .after=.before' "$GITHUB_EVENT_PATH" > "$tmp/changed.json"
cp "$tmp/changed.json" "$GITHUB_EVENT_PATH"
check matching_squash false
jq --arg before "$base" --arg after "$merged" '.before=$before | .after=$after' "$GITHUB_EVENT_PATH" > "$tmp/changed.json"
cp "$tmp/changed.json" "$GITHUB_EVENT_PATH"
GITHUB_EVENT_NAME=pull_request check matching_squash false
GITHUB_REF=refs/heads/other check matching_squash false
GITHUB_SHA="$base" check matching_squash false
GH_TOKEN= check matching_squash false
GITHUB_REPOSITORY=wrong/repo check matching_squash false

# Preserve the same strict provenance gates for real two-parent PR merges.
select_fixture merge-case
check matching_merge true
for scenario in stale_base changed_tree latest_ci_failure failed_security \
  newer_ci_missing_link; do
  check "$scenario" false
done

select_fixture mismatched-parent-case
check matching_merge false
select_fixture changed-merge-case
check matching_merge false
select_fixture octopus-case
check matching_merge false
select_fixture main

# A prior green PR changes the selected range, not the validation contract.
git switch -q candidate
printf 'docs only\n' > README.md
git add README.md
git commit -qm 'documentation follow-up'
docs_head="$(git rev-parse HEAD)"
export GITHUB_EVENT_NAME=pull_request GITHUB_REF=refs/pull/91/merge
export GITHUB_SHA="$docs_head" TEST_HEAD="$candidate" TEST_BASE="$base" TEST_CURRENT_HEAD="$docs_head"
export GITHUB_EVENT_PATH="$tmp/synchronize.json"
write_sync(){
  jq -n --arg old "$1" --arg head "$2" --arg base "$3" --arg repo "$GITHUB_REPOSITORY" '
    {action:"synchronize",number:91,before:$old,after:$head,repository:{full_name:$repo},
      pull_request:{number:91,state:"open",head:{sha:$head,ref:"candidate",repo:{full_name:$repo}},
        base:{sha:$base,ref:"main",repo:{full_name:$repo}}}}' > "$GITHUB_EVENT_PATH"
}
check_sync(){
  local what="$1" want="$2" got
  ((cases_checked += 1))
  export MOCK_CASE="$what"
  : > "$MOCK_API_LOG"
  got="$(bash "$SCRIPT" 2>"$tmp/last-stderr")" || { cat "$tmp/last-stderr" >&2; exit 1; }
  [ "$got" = "$want" ] || {
    echo "bad incremental evidence: case=$what got=$got want=$want" >&2
    cat "$tmp/last-stderr" >&2
    exit 1
  }
}
write_sync "$candidate" "$docs_head" "$base"
# Reuse the exact plan already computed by the selector. On refusal after
# classification the emitted plan must remain cumulative, never the delta.
export CI_SCOPE_PLAN_FILE="$tmp/precomputed-plan"
check_sync matching_squash "validated_pr_base=$candidate"
[ "$(cat "$CI_SCOPE_PLAN_FILE")" = "$(bash "$ROOT/scripts/ci-change-scope.sh" --range "$candidate" "$docs_head")" ]
rm -f -- "$CI_SCOPE_PLAN_FILE"
check_sync latest_ci_failure reuse_validated_pr=false
[ "$(cat "$CI_SCOPE_PLAN_FILE")" = "$(bash "$ROOT/scripts/ci-change-scope.sh" --range "$base" "$docs_head")" ]
rm -f -- "$CI_SCOPE_PLAN_FILE"
GITHUB_REF=refs/pull/92/merge check_sync matching_squash reuse_validated_pr=false
[ ! -e "$CI_SCOPE_PLAN_FILE" ]
unset CI_SCOPE_PLAN_FILE
check_sync live_pr_head "validated_pr_base=$candidate"
for scenario in live_pr_head_wrong_title live_pr_head_wrong_base_title live_pr_head_wrong_ref live_pr_head_wrong_base wrong_head_ci; do
  check_sync "$scenario" reuse_validated_pr=false
done
for scenario in missing_ci latest_ci_failure latest_ci_pending failed_security wrong_base_ci wrong_base_ref_security wrong_number_ci newer_ci_missing_link truncated_ci_list newer_ci_exact_failed_attempt; do
  check_sync "$scenario" reuse_validated_pr=false
done
git switch -qc incremental-fixture "$candidate"
mkdir -p tests
printf '#!/bin/bash\ntrue\n' > tests/operator_presentation.sh
git add tests/operator_presentation.sh
git commit -qm 'independent presentation fixture'
fixture_head="$(git rev-parse HEAD)"
write_sync "$candidate" "$fixture_head" "$base"
check_sync matching_squash "validated_pr_base=$candidate"
scope="$(bash "$ROOT/scripts/ci-change-scope.sh" --range "$candidate" "$fixture_head")"
grep -qx 'operator_presentation_changed=true' <<< "$scope"
grep -qx 'go_changed=false' <<< "$scope"
grep -qx 'root_trust_security_changed=false' <<< "$scope"
write_sync "$candidate" "$fixture_head" "$docs_head"
check_sync matching_squash reuse_validated_pr=false
git switch -q candidate
write_sync "$candidate" "$docs_head" "$base"
for mutation in '.action="opened"' '.pull_request.head.repo.full_name="fork/other"' '.pull_request.base.repo.full_name="fork/other"' '.number=92' '.before=.after' '.after="0000000000000000000000000000000000000000"'; do
  jq "$mutation" "$GITHUB_EVENT_PATH" > "$tmp/mutated.json"
  GITHUB_EVENT_PATH="$tmp/mutated.json" check_sync matching_squash reuse_validated_pr=false
done
git switch -qc incremental-source "$candidate"
printf 'new runtime change\n' > source.txt
git add source.txt
git commit -qm 'new source'
write_sync "$candidate" "$(git rev-parse HEAD)" "$base"
check_sync matching_squash reuse_validated_pr=false
[ ! -s "$MOCK_API_LOG" ] || { echo 'Unchanged scope unnecessarily queried API' >&2; exit 1; }
git switch -qc incremental-revert "$candidate"
git checkout -q "$base" -- source.txt
git commit -qm 'revert source change'
write_sync "$candidate" "$(git rev-parse HEAD)" "$base"
check_sync matching_squash reuse_validated_pr=false
[ ! -s "$MOCK_API_LOG" ] || { echo 'Revert unnecessarily queried API' >&2; exit 1; }

# Real package-shaped test paths: only the newly changed owning package.
git switch -qc incremental-go "$base"
mkdir -p internal/audit internal/config
printf 'package audit\n' > internal/audit/audit_test.go
git add internal/audit/audit_test.go
git commit -qm 'first package test'
go_prior="$(git rev-parse HEAD)"
export TEST_HEAD="$go_prior"
printf 'package config\n' > internal/config/config_test.go
git add internal/config/config_test.go
git commit -qm 'independent package test'
write_sync "$go_prior" "$(git rev-parse HEAD)" "$base"
check_sync matching_squash "validated_pr_base=$go_prior"
scope="$(bash "$ROOT/scripts/ci-change-scope.sh" --range "$go_prior" HEAD)"
grep -qx 'go_targets=test:internal/config' <<< "$scope"
grep -qx 'core_changed=false' <<< "$scope"
# Divergent history cannot use the previous green run.
git switch -q candidate
write_sync "$go_prior" "$docs_head" "$base"
check_sync matching_squash reuse_validated_pr=false

# Valid GitHub squash/merge associations are also checked against real
# read-only API evidence during developer smoke validation.
# Release eligibility must inspect the latest exact push, not a filtered
# list of successful runs. Use the same production selector against paged
# offline responses, including a later failure or pending run.
mkdir -p "$tmp/release-bin"
cat > "$tmp/release-bin/gh" <<'GH'
#!/usr/bin/env bash
set -Eeuo pipefail
if [ -n "${RELEASE_DISPATCH_FIXTURES:-}" ]; then
  case "${@: -1}" in
    "repos/$GITHUB_REPOSITORY/actions/workflows/ci.yml/runs?branch=main&head_sha=$GITHUB_SHA&event=push&per_page=100")
      cat "$RELEASE_DISPATCH_FIXTURES/ci.json" ;;
    "repos/$GITHUB_REPOSITORY/actions/workflows/security.yml/runs?branch=main&head_sha=$GITHUB_SHA&event=push&per_page=100")
      cat "$RELEASE_DISPATCH_FIXTURES/security.json" ;;
    *) exit 1 ;;
  esac
else
  cat "$RELEASE_RUN_FIXTURE"
fi
GH
chmod +x "$tmp/release-bin/gh"
export RELEASE_RUN_FIXTURE="$tmp/release-runs.json"
release_run="$(jq -n --arg sha "$base" --arg repo "$GITHUB_REPOSITORY" '
  {id:123,event:"push",head_sha:$sha,head_branch:"main",path:".github/workflows/ci.yml",
   repository:{full_name:$repo},head_repository:{full_name:$repo},status:"completed",
   conclusion:"success",created_at:"2026-10-09T05:16:57Z",updated_at:"2026-10-09T05:20:51Z",run_attempt:1}')"
check_release(){
  local expected="$1" fixture="$2" result
  ((cases_checked += 1))
  printf '%s\n' "$fixture" > "$RELEASE_RUN_FIXTURE"
  if result="$(PATH="$tmp/release-bin:$PATH" bash "$ROOT/scripts/ci-latest-main-run.sh" ci.yml "$base" 2>/dev/null)"; then
    [ "$expected" = "$result" ] || { echo "Unexpected release evidence: $result" >&2; exit 1; }
  else
    [ "$expected" = refused ] || { echo "Expected valid release evidence: $expected" >&2; exit 1; }
  fi
}
check_release 123 "$(jq -n --argjson run "$release_run" '[{total_count:1,workflow_runs:[$run]}]')"
for outcome in failure pending; do
  check_release refused "$(jq -n --argjson run "$release_run" --arg outcome "$outcome" '
    [{total_count:2,workflow_runs:[$run]},
     {total_count:2,workflow_runs:[($run | .id=124 | .created_at="2026-10-09T06:16:57Z" | .updated_at="2026-10-09T06:20:51Z"
       | if $outcome == "pending" then .status="in_progress" | .conclusion=null else .conclusion=$outcome end)]}]')"
done
check_release refused "$(jq -n --argjson run "$release_run" '[{total_count:2,workflow_runs:[$run]}]')"
check_release refused "$(jq -n --argjson run "$release_run" '[{total_count:2,workflow_runs:[$run,($run|.id=124|.run_attempt=2)]}]')"
check_release refused "$(jq -n --argjson run "$release_run" '[{total_count:1,workflow_runs:[($run|.head_branch="other")]}]')"

# Artifact regeneration must not repeat functional or installed-host
# validation already proven by both exact-main push workflows. Test the
# production event selector, not a hand-written mock of its scope.
git switch -q --detach "$base"
export RELEASE_DISPATCH_FIXTURES="$tmp/dispatch"
mkdir -p "$RELEASE_DISPATCH_FIXTURES"
jq -n --argjson run "$release_run" '[{total_count:1,workflow_runs:[$run]}]' > "$RELEASE_DISPATCH_FIXTURES/ci.json"
jq '.[0].workflow_runs[0] |= (.path=".github/workflows/security.yml" | .id=456)' "$RELEASE_DISPATCH_FIXTURES/ci.json" > "$RELEASE_DISPATCH_FIXTURES/security.json"
cp "$RELEASE_DISPATCH_FIXTURES/security.json" "$tmp/valid-security.json"
cp "$RELEASE_DISPATCH_FIXTURES/ci.json" "$tmp/valid-ci.json"
export GITHUB_EVENT_NAME=workflow_dispatch GITHUB_REF=refs/heads/main GITHUB_SHA="$base"
export GITHUB_EVENT_PATH="$tmp/dispatch-event.json"
dispatch_plan(){
  PATH="$tmp/release-bin:$PATH" bash "$ROOT/scripts/ci-change-scope.sh"
}
check_dispatch(){
  local expected="$1" actual
  ((cases_checked += 1))
  if actual="$(dispatch_plan 2>"$tmp/last-stderr")"; then
    if [ "$expected" = refused ]; then
      echo 'Unproven artifact dispatch was accepted' >&2
      exit 1
    fi
    [ "$actual" = "$expected" ] || {
      printf 'Unexpected dispatch plan:\n%s\n' "$actual" >&2
      exit 1
    }
  else
    [ "$expected" = refused ] || { cat "$tmp/last-stderr" >&2; exit 1; }
  fi
}
artifact_scope="$(bash "$ROOT/scripts/ci-change-scope.sh" --files scripts/release-candidate-version.txt)"
printf '{"inputs":{"full_validation":"false"}}\n' > "$GITHUB_EVENT_PATH"
check_dispatch "$artifact_scope"
printf '{"inputs":{}}\n' > "$GITHUB_EVENT_PATH"
check_dispatch "$artifact_scope"
for workflow in ci security; do
  for mutation in '.[0].workflow_runs[0].conclusion="failure"' '.[0].workflow_runs[0].status="in_progress"' '.[0].workflow_runs[0].event="workflow_dispatch"' '.[0].workflow_runs[0].head_sha="wrong"' '.[0].total_count=2' '.[0].workflow_runs=[]'; do
    jq "$mutation" "$tmp/valid-$workflow.json" > "$RELEASE_DISPATCH_FIXTURES/$workflow.json"
    check_dispatch refused
  done
  cp "$tmp/valid-$workflow.json" "$RELEASE_DISPATCH_FIXTURES/$workflow.json"
done
GITHUB_REF=refs/heads/other check_dispatch refused
GITHUB_SHA="$candidate" check_dispatch refused
printf '{"inputs":{"full_validation":"invalid"}}\n' > "$GITHUB_EVENT_PATH"
check_dispatch refused
# Explicit full validation remains independent of API evidence.
printf '{"inputs":{"full_validation":"true"}}\n' > "$GITHUB_EVENT_PATH"
printf '[]\n' > "$RELEASE_DISPATCH_FIXTURES/ci.json"
full_scope="$(bash "$ROOT/scripts/ci-change-scope.sh" --files unknown-runtime.file)"
check_dispatch "$full_scope"

echo "CI PR evidence reuse tests passed ($cases_checked valid, adversarial and fail-closed scenarios)."
