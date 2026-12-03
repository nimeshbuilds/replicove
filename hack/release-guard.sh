#!/usr/bin/env bash
# Confirm a release version is a well-formed alpha tag, that GITHUB_SHA is
# on main, and that charts/replicove/Chart.yaml version matches the tag.
set -euo pipefail

repo_root="${REPO_ROOT:-$(cd "$(dirname "$0")/.." && pwd)}"
cd "$repo_root"

version="${RELEASE_VERSION:-}"
sha="${GITHUB_SHA:-}"
chart_path="${CHART_PATH:-charts/replicove/Chart.yaml}"
main_ref="${MAIN_REF:-origin/main}"

# Each numeric component is a decimal integer without leading zeros.
version_re='^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)-alpha\.(0|[1-9][0-9]*)$'
if [[ ! "$version" =~ $version_re ]]; then
  echo "Release version must match vMAJOR.MINOR.PATCH-alpha.N, got: ${version}" >&2
  exit 1
fi

if [[ ! "$sha" =~ ^[0-9a-fA-F]{40}$ ]]; then
  echo "GITHUB_SHA must be a 40-character commit SHA, got: ${sha}" >&2
  exit 1
fi

if ! git rev-parse --verify --quiet "${main_ref}^{commit}" >/dev/null; then
  echo "Missing ${main_ref}; fetching main from origin." >&2
  git fetch --no-tags origin refs/heads/main:refs/remotes/origin/main
fi

if ! git merge-base --is-ancestor "$sha" "$main_ref"; then
  echo "Commit ${sha} is not on main (${main_ref}); refusing to publish." >&2
  exit 1
fi

if [[ ! -f "$chart_path" ]]; then
  echo "Chart metadata not found: ${chart_path}" >&2
  exit 1
fi

chart_version=$(awk '/^version:[[:space:]]*/ { print $2; exit }' "$chart_path")
chart_version="${chart_version#\"}"
chart_version="${chart_version%\"}"
chart_version="${chart_version#\'}"
chart_version="${chart_version%\'}"
expected="${version#v}"
if [[ -z "$chart_version" || "$chart_version" != "$expected" ]]; then
  echo "Chart version ${chart_version} does not match release version ${expected}." >&2
  exit 1
fi
