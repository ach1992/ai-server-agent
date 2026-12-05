#!/usr/bin/env bash
set -Eeuo pipefail

# Fail-closed, read-only admission for completed exact-PR CI/Security
# evidence. On main: same-tree squash/merge reuse. On PR synchronization:
# select the previous successful head as the validation base, so only newly
# affected inputs are retested. Missing/ambiguous proof retains normal scope.
# Exact-main release artifact preparation is independent of test reuse.
refuse(){
  printf 'reuse_validated_pr=false\n'
  printf 'CI reuse: normal change scope required (%s).\n' "$1" >&2
  exit 0
}

event="${GITHUB_EVENT_NAME:-}"
case "$event" in push|pull_request) ;; *) refuse 'unsupported event' ;; esac
[ -n "${GITHUB_EVENT_PATH:-}" ] && [ -r "$GITHUB_EVENT_PATH" ] || refuse 'missing event'
command -v gh >/dev/null 2>&1 || refuse 'GitHub API client unavailable'
command -v jq >/dev/null 2>&1 || refuse 'JSON parser unavailable'
[ -n "${GH_TOKEN:-}" ] || refuse 'read-only Actions token unavailable'

repo="${GITHUB_REPOSITORY:-}"
[[ "$repo" =~ ^[a-zA-Z0-9_.-]+/[a-zA-Z0-9_.-]+$ ]] || refuse 'invalid repository identity'
base_ref=main
current_head=''

if [ "$event" = push ]; then
[ "${GITHUB_REF:-}" = refs/heads/main ] || refuse 'not a main push'
sha="${GITHUB_SHA:-}"
[[ "$sha" =~ ^[0-9a-f]{40}$ ]] || refuse 'invalid main commit SHA'

# A push must introduce exactly one commit on top of the event's previous main.
# Accept either a squash commit or an ordinary two-parent PR merge whose second
# parent is subsequently proven to be the exact validated PR head. Refuse direct
# multi-commit pushes, octopus merges, rebases and ambiguous history transitions.
before="$(jq -r '.before // empty' "$GITHUB_EVENT_PATH" 2>/dev/null)" || refuse 'malformed push event'
after="$(jq -r '.after // empty' "$GITHUB_EVENT_PATH" 2>/dev/null)" || refuse 'malformed push event'
[ "$after" = "$sha" ] || refuse 'push SHA mismatch'
[[ "$before" =~ ^[0-9a-f]{40}$ ]] || refuse 'invalid before SHA'
[ "$before" != 0000000000000000000000000000000000000000 ] || refuse 'new branch push'
jq -e --arg repo "$repo" '.forced == false and .deleted == false and .created == false and .ref == "refs/heads/main" and .repository.full_name == $repo' "$GITHUB_EVENT_PATH" >/dev/null 2>&1 || refuse 'unsafe push event'
[ "$(git rev-parse HEAD 2>/dev/null)" = "$sha" ] || refuse 'checkout does not match push'
parents="$(git show -s --format='%P' "$sha" 2>/dev/null)" || refuse 'missing pushed commit'
read -r -a parent_shas <<< "$parents"
case "${#parent_shas[@]}" in
  1|2) [ "${parent_shas[0]}" = "$before" ] || refuse 'pushed commit is not based on previous main' ;;
  *) refuse 'not a single squash or two-parent PR merge commit' ;;
esac
main_tree="$(git rev-parse "$sha^{tree}" 2>/dev/null)" || refuse 'unreadable main tree'

# GitHub's associated-PR endpoint retains the merged PR linkage after branch
# deletion, but is PAGINATED. Uniqueness is meaningless over just page 1.
# Explicitly bound a single-page result (<100) and prove page 2 is empty.
# A full page, later-page entries, any bad shape or API error => full main CI.
# Even unrelated later-page PRs are conservatively refused; successful reuse
# is an optimization, not a reason to weaken the uniqueness trust anchor.
prs="$(gh api "repos/$repo/commits/$sha/pulls?per_page=100&page=1" 2>/dev/null)" || refuse 'merged PR page 1 lookup failed'
jq -se 'length == 1 and (.[0] | type == "array" and length < 100)' <<< "$prs" >/dev/null 2>&1 || refuse 'merged PR page 1 incomplete or malformed'
more_prs="$(gh api "repos/$repo/commits/$sha/pulls?per_page=100&page=2" 2>/dev/null)" || refuse 'merged PR page 2 completeness lookup failed'
jq -se 'length == 1 and (.[0] | type == "array" and length == 0)' <<< "$more_prs" >/dev/null 2>&1 || refuse 'merged PR inventory has additional pages or invalid evidence'

# We have proved the bounded PR inventory is complete; only NOW may a unique
# exact merge-commit association be selected. Reject conflicting associations.
pr="$(jq -er --arg repo "$repo" --arg sha "$sha" --arg base "$before" '
  select(type == "array")
  | [.[] | select(.merge_commit_sha == $sha)]
  | select(length == 1) | .[0]
  | select(.merged_at != null and .state == "closed"
       and .base.ref == "main" and .base.sha == $base
       and .head.repo.full_name == $repo
       and (.head.sha | type) == "string"
       and (.head.ref | type) == "string")
' <<< "$prs" 2>/dev/null)" || refuse 'no uniquely linked merged PR matching the main parent'
pr_number="$(jq -er '.number | select(type == "number" and . > 0 and . == floor)' <<< "$pr" 2>/dev/null)" || refuse 'missing exact merged PR number'
head="$(jq -r '.head.sha' <<< "$pr")"
branch="$(jq -r '.head.ref' <<< "$pr")"
merged_at="$(jq -r '.merged_at' <<< "$pr")"
[[ "$head" =~ ^[0-9a-f]{40}$ ]] || refuse 'invalid PR head'
if [ "${#parent_shas[@]}" -eq 2 ]; then
  [ "${parent_shas[1]}" = "$head" ] || refuse 'merge second parent is not the validated PR head'
fi
[ -n "$branch" ] && [ "$branch" != null ] || refuse 'invalid PR branch'
[[ "$merged_at" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$ ]] || refuse 'missing or invalid merge time'

head_tree="$(gh api "repos/$repo/git/commits/$head" --jq '.tree.sha' 2>/dev/null)" || refuse 'PR head tree lookup failed'
[ "$head_tree" = "$main_tree" ] || refuse 'main tree differs from validated PR head'

# If the previous main is an ancestor of the tested PR head, GitHub's PR
# synthetic merge tests exactly that head tree. This avoids guessing whether
# a stale PR merge-ref included additional base changes.
compare="$(gh api "repos/$repo/compare/$before...$head" 2>/dev/null)" || refuse 'PR ancestry lookup failed'
jq -e --arg base "$before" '
  .merge_base_commit.sha == $base and .behind_by == 0
  and (.status == "ahead" or .status == "identical")
' <<< "$compare" >/dev/null 2>&1 || refuse 'PR head not verified against merged main parent'

else
  # The GitHub synchronize payload binds the previous and current heads to
  # one open same-repository PR. Never accept a caller-provided arbitrary
  # SHA, a different PR, or evidence recorded against a changed base.
  pr="$(jq -cer --arg repo "$repo" '
    select(.action == "synchronize" and .repository.full_name == $repo)
    | select(.number == .pull_request.number
        and (.number | type) == "number" and .number > 0 and .number == (.number | floor))
    | select(.pull_request.state == "open"
        and .pull_request.base.repo.full_name == $repo
        and .pull_request.head.repo.full_name == $repo
        and .after == .pull_request.head.sha)
  ' "$GITHUB_EVENT_PATH" 2>/dev/null)" || refuse 'not an exact same-repository PR synchronization'
  pr_number="$(jq -r '.number' <<< "$pr")"
  [ "${GITHUB_REF:-}" = "refs/pull/$pr_number/merge" ] || refuse 'PR ref mismatch'
  before="$(jq -r '.pull_request.base.sha' <<< "$pr")"
  base_ref="$(jq -r '.pull_request.base.ref' <<< "$pr")"
  branch="$(jq -r '.pull_request.head.ref' <<< "$pr")"
  head="$(jq -r '.before' <<< "$pr")"
  current_head="$(jq -r '.after' <<< "$pr")"
  for value in "$before" "$head" "$current_head"; do
    [[ "$value" =~ ^[0-9a-f]{40}$ ]] && [ "$value" != 0000000000000000000000000000000000000000 ] || refuse 'invalid PR commit identity'
  done
  [ "$head" != "$current_head" ] || refuse 'no PR head transition'
  [ -n "$base_ref" ] && [ "$base_ref" != null ] && [ -n "$branch" ] && [ "$branch" != null ] || refuse 'invalid PR refs'
  [ "$(git rev-parse HEAD 2>/dev/null)" = "$current_head" ] || refuse 'checkout does not match current PR head'
  # A depth-two checkout normally already has the previous head. Fetch only
  # the specific missing object for a multi-commit update. No full clone.
  for value in "$before" "$head"; do
    if ! git cat-file -e "$value^{commit}" 2>/dev/null; then
      git fetch -q --no-tags --depth=1 origin "$value" >/dev/null 2>&1 || refuse 'previous/base commit unavailable'
    fi
  done
  # Do not make routine code changes pay for API lookups if their selected
  # scope is identical to the cumulative plan. The classifier owns the
  # actual test dependency selection for either exact range.
  scope="$(dirname "${BASH_SOURCE[0]}")/ci-change-scope.sh"
  cumulative="$(bash "$scope" --range "$before" "$current_head" 2>/dev/null)" || refuse 'cumulative range unavailable'
  # An optional, freshly allocated runner-local output avoids computing the
  # already proven exact cumulative plan a third time after a reuse refusal.
  # Do not replace it with the delta until all prior-run proofs have passed.
  if [ -n "${CI_SCOPE_PLAN_FILE:-}" ]; then
    printf '%s\n' "$cumulative" > "$CI_SCOPE_PLAN_FILE"
  fi
  delta="$(bash "$scope" --range "$head" "$current_head" 2>/dev/null)" || refuse 'incremental range unavailable'
  # Only reduce work: a revert may have a larger delta than its cumulative change.
  [ "$delta" != "$cumulative" ] || refuse 'incremental scope would not reduce work'
  while IFS= read -r flag; do
    if [[ "$flag" == *=true ]]; then
      grep -Fxq "$flag" <<< "$cumulative" || refuse 'incremental scope adds a gate'
    fi
  done <<< "$delta"
  cumulative_go="$(sed -n 's/^go_targets=//p' <<< "$cumulative")"
  delta_go="$(sed -n 's/^go_targets=//p' <<< "$delta")"
  if [ -n "$delta_go" ] && [[ ",$cumulative_go," != *,all,* ]]; then
    IFS=, read -r -a delta_targets <<< "$delta_go"
    for target in "${delta_targets[@]}"; do
      case ",$cumulative_go," in *",$target,"*) ;; *) refuse 'incremental scope adds a Go target' ;; esac
    done
  fi
  # A local ancestry proof is enough; shallow multi-commit updates may
  # require the same exact GitHub compare proof used by main merges.
  if ! git merge-base --is-ancestor "$head" "$current_head" 2>/dev/null; then
    compare="$(gh api "repos/$repo/compare/$head...$current_head" 2>/dev/null)" || refuse 'PR update ancestry lookup failed'
    jq -e --arg ancestor "$head" '.merge_base_commit.sha == $ancestor and .behind_by == 0 and .status == "ahead"' <<< "$compare" >/dev/null 2>&1 || refuse 'PR update does not descend from the prior head'
  fi
  merged_at="$(date -u +%FT%TZ)"
fi

# The trust decision has three states, not a Boolean filter:
#   exact      -- a run provably belongs to the uniquely merged PR;
#   foreign    -- a different, positively identified PR using this SHA/ref;
#   unresolved -- missing, malformed, ambiguous or contradictory evidence.
#
# IMPORTANT: classify ALL otherwise-relevant pre-merge runs BEFORE choosing
# the latest exact-PR attempt. Never drop an unresolved newer run: otherwise
# an older green would incorrectly masquerade as latest valid evidence.
# GitHub clears pull_requests metadata on some merged PR runs. In that one
# known case (an explicitly empty array), the canonical GitHub-event run-name
# provides the persisted PR/base/head identity; an absent array does not.
for workflow in ci.yml security.yml; do
  if [ "$workflow" = ci.yml ]; then kind=CI; else kind=Security; fi
  expected_title="$kind pull_request PR:$pr_number REF:$base_ref BASE:$before HEAD:$head"
  runs="$(gh api "repos/$repo/actions/workflows/$workflow/runs?head_sha=$head&event=pull_request&per_page=100" 2>/dev/null)" || refuse "$workflow PR run lookup failed"
  jq -e --arg repo "$repo" --arg head "$head" --arg branch "$branch" --arg base "$before" \
    --argjson number "$pr_number" --arg title "$expected_title" --arg kind "$kind" --arg base_ref "$base_ref" --arg mode "$event" --arg current_head "$current_head" \
    --arg merged "$merged_at" --arg path ".github/workflows/$workflow" '
      def is_sha: type == "string" and test("^[0-9a-f]{40}$");
      def timestamp_ok:
        type == "string" and test("^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$");
      def canonical_prefix: $kind + " pull_request PR:";
      def valid_attempt:
        (.run_attempt | type) == "number"
        and .run_attempt > 0
        and .run_attempt == (.run_attempt | floor);
      # The workflow/head/event query itself must not yield partially
      # identified records; those cannot be safely excluded as unrelated.
      def api_record_complete:
        .event == "pull_request" and .head_sha == $head
        and .head_repository.full_name == $repo and .repository.full_name == $repo
        and .path == $path and (.head_branch | type) == "string";
      def coarse_run: .head_branch == $branch;
      def classify:
        if (.pull_requests | type) != "array" then "unresolved"
        elif (.pull_requests | length) == 0 then
          if .display_title == $title then "exact" else "unresolved" end
        elif (.pull_requests | length) == 1 then
          .pull_requests[0] as $link
          | if $mode == "pull_request" and $link.number == $number then
              # The Actions API projects the live PR head into historical
              # pull_requests links. Require the persisted event title and
              # immutable run head, plus a coherent prior/current live link.
              if .display_title == $title
                 and $link.head.ref == $branch
                 and ($link.head.sha == $head or $link.head.sha == $current_head)
                 and $link.base.ref == $base_ref
                 and $link.base.sha == $base
              then "exact" else "unresolved" end
            elif ($link.number | type) != "number"
             or $link.number <= 0 or $link.number != ($link.number | floor)
             or $link.head.sha != $head or $link.head.ref != $branch
             or ($link.base.sha | is_sha | not)
             or ($link.base.ref | type) != "string"
             or ($link.base.ref | length) == 0
            then "unresolved"
            else
              # Any visible canonical title contradicting structured linkage
              # is unresolved. Legacy noncanonical PR titles are permitted
              # only when structured metadata proves the PR identity.
              ($kind + " pull_request PR:" + ($link.number | tostring)
                + " REF:" + $link.base.ref
                + " BASE:" + $link.base.sha
                + " HEAD:" + $link.head.sha) as $linked_title
              | if (.display_title | type) == "string"
                   and (.display_title | startswith(canonical_prefix))
                   and .display_title != $linked_title
                then "unresolved"
                elif $link.number == $number then
                  if $link.base.ref == $base_ref and $link.base.sha == $base
                  then "exact" else "unresolved" end
                else "foreign" end
            end
        else "unresolved" end;
      (.total_count | type) == "number"
      and (.total_count | floor) == .total_count
      and (.total_count >= 0)
      and (.workflow_runs | type) == "array"
      and (.total_count == (.workflow_runs | length))
      and all(.workflow_runs[]; api_record_complete)
      and (
        (.workflow_runs | map(select(coarse_run))) as $same
        | all($same[]; (.created_at | timestamp_ok) and valid_attempt)
          and ($mode == "push" or all($same[]; .created_at <= $merged))
          and (
            ($same | map(select(.created_at <= $merged) | . + {pr_identity: classify})) as $prior
            | ([$prior[] | select(.pr_identity == "unresolved")] | length) == 0
              and (
                ([$prior[] | select(.pr_identity == "exact")]
                | sort_by(.created_at, .run_attempt)) as $exact
                | ($exact | length) > 0
                  and ($exact[-1] as $latest
                    | ([$exact[] | select(.created_at == $latest.created_at
                           and .run_attempt == $latest.run_attempt)] | length) == 1
                      and ($latest.updated_at | timestamp_ok)
                      and $latest.updated_at <= $merged
                      and $latest.status == "completed"
                      and $latest.conclusion == "success")
              )
          )
      )
  ' <<< "$runs" >/dev/null 2>&1 || refuse "$workflow has unresolved or unsuccessful exact-PR workflow evidence"
done

if [ "$event" = push ]; then
  printf 'reuse_validated_pr=true\n'
  printf 'CI reuse: verified squash/merge topology, exact Git tree, merged PR base/head, and successful CI/Security runs.\n' >&2
else
  if [ -n "${CI_SCOPE_PLAN_FILE:-}" ]; then
    printf '%s\n' "$delta" > "$CI_SCOPE_PLAN_FILE"
  fi
  printf 'validated_pr_base=%s\n' "$head"
  printf 'CI reuse: verified prior exact PR head %s, unchanged base and successful CI/Security; validate only the new dependency scope.\n' "$head" >&2
fi
