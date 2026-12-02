#!/usr/bin/env bash
set -Eeuo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# Fetch the real immutable historical release once, with the existing
# read-only Actions token. The installed updater tests replay these exact
# authenticated bytes at the transport boundary, not invented release data.
if [ "${1:-}" = --published-installer ]; then
  [ "$#" -eq 2 ] && [ -d "$2" ] || { echo 'Supply an existing private fixture directory' >&2; exit 2; }
  fixture="$(cd "$2" && pwd)"
  repo=ach1992/ai-server-agent
  tag=v0.1.14
  gh api -H 'X-GitHub-Api-Version: 2026-03-10' "repos/$repo/releases/tags/$tag" |
    jq -e --arg tag "$tag" --arg url "https://github.com/$repo/releases/download/$tag/install.sh" '
      select(.tag_name == $tag and .draft == false and .prerelease == false and .immutable == true)
      | .assets = [.assets[] | select(.name == "install.sh" and .state == "uploaded")]
      | select((.assets | length) == 1 and .assets[0].browser_download_url == $url
               and (.assets[0].digest | test("^sha256:[0-9a-f]{64}$")))
      | {tag_name,draft,prerelease,immutable,assets}
    ' > "$fixture/historical-release.json"
  gh release download "$tag" --repo "$repo" --pattern install.sh --dir "$fixture"
  digest="$(jq -r '.assets[0].digest' "$fixture/historical-release.json")"
  test "sha256:$(sha256sum "$fixture/install.sh" | awk '{print $1}')" = "$digest"
  if grep -Fq 'INSTALLED_PRIVILEGED_LIFECYCLE_TRUST_V1:' "$fixture/install.sh"; then
    echo 'Historical rollback fixture no longer lacks the trust contract' >&2
    exit 1
  fi
  printf 'HISTORICAL_PUBLISHED_INSTALLER_VERIFIED tag=%s digest=%s\n' "$tag" "$digest"
  exit 0
fi

# Immutable v0.1.14 source: pre-retirement named-credential schema.
BASE=6468d48b4ff5f1f82ad446531dff9951e86a0e3c
[ "$#" -eq 1 ] && [ -d "$1" ] || { echo 'Supply an existing private fixture directory' >&2; exit 2; }
fixture="$(cd "$1" && pwd)"
cd "$ROOT"
if ! git cat-file -e "$BASE^{commit}" 2>/dev/null; then
  git fetch -q --depth=1 origin refs/tags/v0.1.14
fi
git cat-file -e "$BASE^{commit}"
mkdir "$fixture/old-source"
git archive "$BASE" | tar -x -C "$fixture/old-source"
(cd "$fixture/old-source" && CGO_ENABLED=0 go build -trimpath -o "$fixture/old-agent" ./cmd/ai-server-agent)
