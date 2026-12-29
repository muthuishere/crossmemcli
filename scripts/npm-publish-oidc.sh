#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

if [[ "${GITHUB_ACTIONS:-}" != "true" || -z "${ACTIONS_ID_TOKEN_REQUEST_TOKEN:-}" ]]; then
  echo "error: npm OIDC publish must run inside GitHub Actions with id-token: write" >&2
  exit 1
fi

publish_package() {
  local dir="$1"
  local name version

  name="$(node -p "require('${dir}/package.json').name")"
  version="$(node -p "require('${dir}/package.json').version")"

  if npm view "${name}@${version}" version >/dev/null 2>&1; then
    echo "skip ${name}@${version}: already published"
    return 0
  fi

  echo "publish ${name}@${version}"
  (cd "$dir" && npm publish --access public --provenance)
}

# wait_for_tarball returns once the registry serves a published package, which
# can be minutes after publish succeeds. It gives up at DEADLINE.
wait_for_tarball() {
  local dir="$1"
  local name version url code

  name="$(node -p "require('${dir}/package.json').name")"
  version="$(node -p "require('${dir}/package.json').version")"
  url="https://registry.npmjs.org/${name}/-/${name##*/}-${version}.tgz"

  while true; do
    code="$(curl -sIL --max-time 20 -o /dev/null -w '%{http_code}' "$url" || true)"
    if [[ "$code" == "200" ]]; then
      echo "available ${name}@${version}"
      return 0
    fi
    if ((SECONDS >= DEADLINE)); then
      echo "error: ${url} still returns ${code}; the root package was not published. Re-run the job." >&2
      return 1
    fi
    sleep 10
  done
}

PLATFORMS=(darwin-arm64 darwin-x64 linux-arm64 linux-x64 windows-x64)

for platform in "${PLATFORMS[@]}"; do
  publish_package "${ROOT_DIR}/npm/platforms/${platform}"
done

# The root package is a launcher: published early, npm installs it without a
# binary. Fifteen minutes for all the platform tarballs together.
DEADLINE=$((SECONDS + 900))
for platform in "${PLATFORMS[@]}"; do
  wait_for_tarball "${ROOT_DIR}/npm/platforms/${platform}"
done

publish_package "${ROOT_DIR}/npm"
