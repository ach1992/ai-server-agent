#!/usr/bin/env bash
# Return the latest complete successful exact-SHA main push run, never an
# older green hidden behind a newer failed/pending attempt.
set -Eeuo pipefail
[ "$#" -eq 2 ] || { echo 'usage: ci-latest-main-run.sh WORKFLOW SHA' >&2; exit 2; }
workflow="$1" sha="$2" repo="${GITHUB_REPOSITORY:?}"
[[ "$workflow" = ci.yml || "$workflow" = security.yml ]]
[[ "$sha" =~ ^[0-9a-f]{40}$ && "$repo" =~ ^[a-zA-Z0-9_.-]+/[a-zA-Z0-9_.-]+$ ]]
gh api --paginate --slurp "repos/$repo/actions/workflows/$workflow/runs?branch=main&head_sha=$sha&event=push&per_page=100" |
  jq -er --arg repo "$repo" --arg sha "$sha" --arg path ".github/workflows/$workflow" '
    def integer: type == "number" and . > 0 and . == floor;
    def timestamp: type == "string" and test("^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$");
    select(type == "array" and length > 0)
    | .[0].total_count as $count
    | select(($count | integer) and all(.[]; .total_count == $count and (.workflow_runs | type) == "array"))
    | [.[].workflow_runs[]]
    | select(length == $count and (map(.id) | unique | length) == $count)
    | select(all(.[]; .head_sha == $sha and .head_branch == "main" and .event == "push"
                  and .path == $path and .repository.full_name == $repo and .head_repository.full_name == $repo
                  and (.id | integer) and (.run_attempt | integer) and (.created_at | timestamp)))
    | sort_by(.created_at)
    | .[-1] as $latest
    | select([.[] | select(.created_at == $latest.created_at)] | length == 1)
    | $latest
    | select(.status == "completed" and .conclusion == "success" and (.updated_at | timestamp))
    | .id'
