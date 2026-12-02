#!/usr/bin/env bash
set -Eeuo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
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
