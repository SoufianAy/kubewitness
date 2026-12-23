#!/usr/bin/env bash
# Push an OCI chart and print its digest once the remote version resolves to it.
set -euo pipefail

file=${1:?expected a packaged chart}
chart=${2:?expected a full OCI chart reference without a tag}
version=${3:?expected the chart version}

# Helm prints its registry digest on stderr. Capture both streams and check
# the exit status before accepting any digest, including one in an error.
# GHCR may briefly fail to resolve an uploaded manifest while tagging it.
# Reuse the exact archive and never treat a failed push as success.
for attempt in 1 2 3; do
  if pushed=$(helm push "$file" "${chart%/*}" 2>&1); then
    printf '%s\n' "$pushed" >&2
    break
  fi
  printf '%s\n' "$pushed" >&2
  if [[ $attempt == 3 || $pushed != *'failed to perform "Tag" on destination'*'not found'* ]]; then
    exit 1
  fi
  sleep "$((attempt * 3))"
done

digest_from_helm() {
  sed -nE 's/^Digest:[[:space:]]+(sha256:[0-9a-f]{64})[[:space:]]*$/\1/p' <<<"$1"
}

digest=$(digest_from_helm "$pushed")
if [[ ! $digest =~ ^sha256:[0-9a-f]{64}$ ]]; then
  echo "Helm push did not report a single valid digest" >&2
  exit 1
fi

for attempt in 1 2 3; do
  if remote=$(helm show chart "$chart" --version "$version" 2>&1); then
    break
  fi
  printf '%s\n' "$remote" >&2
  if [[ $attempt == 3 || $remote != *'not found'* ]]; then
    exit 1
  fi
  sleep "$((attempt * 3))"
done
resolved=$(digest_from_helm "$remote")
if [[ $resolved != "$digest" ]]; then
  printf 'Chart %s version %s resolved to %s; expected %s\n' "$chart" "$version" "${resolved:-no digest}" "$digest" >&2
  exit 1
fi
printf '%s\n' "$digest"
