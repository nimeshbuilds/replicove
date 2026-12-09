#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
mkdir -p .cache
archive=.cache/vcluster-0.37.1.tgz
expected=afb57fb5f2e3088519ffa9112fa0bfc3543bc3465f86f7e7e655ba30aea0d969
if [[ ! -f "$archive" ]]; then
  curl --fail --location --max-time 60 https://charts.loft.sh/charts/vcluster-0.37.1.tgz --output "$archive.tmp"
  mv "$archive.tmp" "$archive"
fi
actual=$(shasum -a 256 "$archive" | cut -d ' ' -f 1)
if [[ "$actual" != "$expected" ]]; then
  echo "Pinned chart checksum mismatch; remove $archive and investigate." >&2
  exit 1
fi

# Second pinned entry (vcluster-0.37.8-* profiles). The 0.37.1 lines above are
# the default pin read by hack/check-vcluster-update.py; keep them first.
archive_0378=.cache/vcluster-0.37.8.tgz
expected_0378=c61e7d6c148a2a8aa405e48275dd60a302912c251273aa022621dcf2ef323a96
if [[ ! -f "$archive_0378" ]]; then
  curl --fail --location --max-time 60 https://charts.loft.sh/charts/vcluster-0.37.8.tgz --output "$archive_0378.tmp"
  mv "$archive_0378.tmp" "$archive_0378"
fi
actual=$(shasum -a 256 "$archive_0378" | cut -d ' ' -f 1)
if [[ "$actual" != "$expected_0378" ]]; then
  echo "Pinned chart checksum mismatch; remove $archive_0378 and investigate." >&2
  exit 1
fi
