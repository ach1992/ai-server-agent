#!/usr/bin/env bash
# Exercise source staging, not Go compilation or publication.
set -Eeuo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
fixture="$(mktemp -d)"
trap 'rm -rf "$fixture"' EXIT
repo="$fixture/repo"
mkdir -p "$repo/scripts" "$repo/internal/mcp" "$fixture/bin"
cp "$ROOT/scripts/build-release.sh" "$repo/scripts/"
printf 'amd64\n' > "$repo/scripts/release-arches.txt"
printf 'package mcp\nconst version = "0.0.1-dev"\n' > "$repo/internal/mcp/server.go"
for name in README.md LICENSE manage.sh update.sh uninstall.sh ensure-lifecycle-lock.sh; do
  printf 'committed %s\n' "$name" > "$repo/$name"
done
printf '#!/usr/bin/env bash\necho committed-installer\n' > "$repo/install.sh"
printf '/dist/\nignored.go\n' > "$repo/.gitignore"
git -C "$repo" init -q
git -C "$repo" config user.name 'release-fixture'
git -C "$repo" config user.email 'release-fixture@example.invalid'
git -C "$repo" add .
git -C "$repo" commit -qm baseline
revision="$(git -C "$repo" rev-parse HEAD)"
printf 'ignored generated source\n' > "$repo/internal/mcp/ignored.go"
cat > "$fixture/bin/go" <<'GO'
#!/usr/bin/env bash
set -Eeuo pipefail
case "$FIXTURE_MODE" in
  clean) test ! -e internal/mcp/ignored.go ;;
  dirty) test -f internal/mcp/ignored.go ;;
esac
grep -qF 'const version = "0.0.2"' internal/mcp/server.go
out=''
while [ "$#" -gt 0 ]; do
  case "$1" in
    -ldflags=*) [[ "$1" == *"buildRevision=$EXPECTED_REVISION" ]] || exit 1 ;;
    -o) out="$2"; shift ;;
  esac
  shift
done
test -n "$out"
printf 'fixture revision=%s\n' "$EXPECTED_REVISION" > "$out"
GO
chmod +x "$fixture/bin/go"
PATH="$fixture/bin:$PATH" FIXTURE_MODE=clean EXPECTED_REVISION="$revision" bash "$repo/scripts/build-release.sh" v0.0.2
archive="$repo/dist/ai-server-agent_0.0.2_linux_amd64.tar.gz"
tar -xOzf "$archive" ai-server-agent_0.0.2_linux_amd64/ai-server-agent | grep -Fxq "fixture revision=$revision"
tar -xOzf "$archive" ai-server-agent_0.0.2_linux_amd64/README.md | grep -Fxq 'committed README.md'
grep -Fxq 'echo committed-installer' "$repo/dist/install.sh"
# Explicit local dirty builds retain their behavior and truthful identity.
printf 'dirty README\n' > "$repo/README.md"
PATH="$fixture/bin:$PATH" FIXTURE_MODE=dirty EXPECTED_REVISION="$revision-dirty" bash "$repo/scripts/build-release.sh" v0.0.2
tar -xOzf "$archive" ai-server-agent_0.0.2_linux_amd64/ai-server-agent | grep -Fxq "fixture revision=$revision-dirty"
tar -xOzf "$archive" ai-server-agent_0.0.2_linux_amd64/README.md | grep -Fxq 'dirty README'
echo 'Release source snapshot: exact clean source, ignored-file exclusion and dirty identity PASS'

printf "TEMPORARY_SNAPSHOT_PROBE_EXECUTED\n"

printf "INTENTIONAL_SNAPSHOT_FAILURE\n" >&2
exit 23
