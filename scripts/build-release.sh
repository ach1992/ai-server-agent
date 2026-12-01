#!/usr/bin/env bash
set -Eeuo pipefail

INSTALLER_ONLY=false
if [ "${1:-}" = --installer-only ]; then
  INSTALLER_ONLY=true
  shift
fi
VERSION="${1:?usage: build-release.sh VERSION | --installer-only VERSION OUTPUT}"
VERSION="${VERSION#v}"
[[ "$VERSION" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "VERSION must be a stable semantic version such as v0.1.2" >&2; exit 2; }
TAG="v$VERSION"
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# Both release packaging and the isolated security fixture use this renderer.
render_installer(){
  local output="$1"
  {
    printf '#!/usr/bin/env bash\n'
    printf 'export AI_SERVER_AGENT_VERSION=%q\n' "$TAG"
    printf 'export AI_SERVER_AGENT_REF=%q\n' "$TAG"
    tail -n +2 "$ROOT/install.sh"
  } > "$output"
  chmod 0755 "$output"
}
if [ "$INSTALLER_ONLY" = true ]; then
  [ "$#" -eq 2 ] || { echo 'usage: build-release.sh --installer-only VERSION OUTPUT' >&2; exit 2; }
  render_installer "$2"
  exit 0
fi
# The tar-based release build excludes .git. Capture revision before staging
# only when ROOT is exactly the Git checkout; never attribute a parent repo.
SOURCE_REVISION=""
if [ "$(git -C "$ROOT" rev-parse --show-toplevel 2>/dev/null || true)" = "$ROOT" ]; then
  SOURCE_REVISION="$(git -C "$ROOT" rev-parse HEAD)"
  if [ -n "$(git -C "$ROOT" status --porcelain --untracked-files=all -- . ':(exclude)dist/' )" ]; then
    SOURCE_REVISION="${SOURCE_REVISION}-dirty"
  fi
fi
DEV_VERSION="$(sed -n 's/.*const version = "\([0-9][0-9.]*-dev\)".*/\1/p' "$ROOT/internal/mcp/server.go" | head -n1)"
DIST="$ROOT/dist"
ARCH_FILE="$ROOT/scripts/release-arches.txt"
mapfile -t RELEASE_ARCHES < <(grep -Ev '^[[:space:]]*(#|$)' "$ARCH_FILE")
[ "${#RELEASE_ARCHES[@]}" -gt 0 ] || { echo "release architecture list is empty: $ARCH_FILE" >&2; exit 1; }
for arch in "${RELEASE_ARCHES[@]}"; do
  [[ "$arch" =~ ^[a-z0-9]+$ ]] || { echo "invalid release architecture: $arch" >&2; exit 1; }
done
[ "$(printf '%s\n' "${RELEASE_ARCHES[@]}" | sort -u | wc -l)" -eq "${#RELEASE_ARCHES[@]}" ] || { echo "duplicate release architecture" >&2; exit 1; }
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
SRC="$TMP/src"
mkdir -p "$SRC"

tar -C "$ROOT" --exclude='./.git' --exclude='./dist' -cf - . | tar -C "$SRC" -xf -
[ -n "$DEV_VERSION" ] || { echo "release development version marker not found" >&2; exit 1; }
grep -qF "const version = \"$DEV_VERSION\"" "$SRC/internal/mcp/server.go" || { echo "release development version marker '$DEV_VERSION' not found" >&2; exit 1; }
sed -i "s/const version = \"$DEV_VERSION\"/const version = \"$VERSION\"/" "$SRC/internal/mcp/server.go"
grep -qF "const version = \"$VERSION\"" "$SRC/internal/mcp/server.go"

rm -rf "$DIST"
mkdir -p "$DIST"
for ARCH in "${RELEASE_ARCHES[@]}"; do
  OUT="$DIST/ai-server-agent_${VERSION}_linux_${ARCH}"
  mkdir -p "$OUT"
  (
    cd "$SRC"
    CGO_ENABLED=0 GOOS=linux GOARCH="$ARCH" go build -trimpath -ldflags="-s -w -X github.com/ach1992/ai-server-agent/internal/mcp.buildRevision=$SOURCE_REVISION" -o "$OUT/ai-server-agent" ./cmd/ai-server-agent
  )
  cp "$ROOT/README.md" "$ROOT/LICENSE" "$ROOT/manage.sh" "$ROOT/update.sh" "$ROOT/uninstall.sh" "$ROOT/ensure-lifecycle-lock.sh" "$OUT/"
  tar -C "$DIST" -czf "$DIST/ai-server-agent_${VERSION}_linux_${ARCH}.tar.gz" "$(basename "$OUT")"
  rm -rf "$OUT"
done

render_installer "$DIST/install.sh"

(
  cd "$DIST"
  : > SHA256SUMS
  for ARCH in "${RELEASE_ARCHES[@]}"; do
    sha256sum "ai-server-agent_${VERSION}_linux_${ARCH}.tar.gz" >> SHA256SUMS
  done
)
