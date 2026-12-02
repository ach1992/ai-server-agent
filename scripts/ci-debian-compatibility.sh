#!/usr/bin/env bash
set -Eeuo pipefail
version="${1:?Debian version}"
maintained="${2:?maintained flag}"
docker run --rm \
  -e DEBIAN_MAINTAINED="$maintained" -e DEBIAN_VERSION="$version" \
  -v "$PWD:/repo:ro" "debian:$version" bash -lc '
    set -Eeuo pipefail
    cd /repo
    if [ "$DEBIAN_MAINTAINED" = true ]; then
      apt-get update -qq
      DEBIAN_FRONTEND=noninteractive apt-get install -y -qq \
        ca-certificates curl jq openssl tar xz-utils util-linux systemd >/dev/null
      AI_SERVER_AGENT_VERSION="$(cat scripts/release-candidate-version.txt)" bash install.sh --check
    else
      test "$(. /etc/os-release; printf %s "$ID")" = debian
      test "$(. /etc/os-release; printf %s "$VERSION_ID")" = "$DEBIAN_VERSION"
      bash install.sh --check-platform debian "$DEBIAN_VERSION" "$(uname -m)"
    fi
  '
