#!/usr/bin/env bash
# Push an OCI chart and print its digest once the remote version resolves to it.
set -euo pipefail

file=${1:?expected a packaged chart}
chart=${2:?expected a full OCI chart reference without a tag}
version=${3:?expected the chart version}

# Helm prints its registry digest on stderr. Capture both streams and check
# the exit status before accepting any digest, including one in an error.
if ! pushed=$(helm push "$file" "${chart%/*}" 2>&1); then
  printf '%s\n' "$pushed" >&2
  exit 1
fi
printf '%s\n' "$pushed" >&2

digest_from_helm() {
  sed -nE 's/^Digest:[[:space:]]+(sha256:[0-9a-f]{64})[[:space:]]*$/\1/p' <<<"$1"
}

digest=$(digest_from_helm "$pushed")
if [[ ! $digest =~ ^sha256:[0-9a-f]{64}$ ]]; then
  echo "Helm push did not report a single valid digest" >&2
  exit 1
fi

if ! remote=$(helm show chart "$chart" --version "$version" 2>&1); then
  printf '%s\n' "$remote" >&2
  exit 1
fi
resolved=$(digest_from_helm "$remote")
if [[ $resolved != "$digest" ]]; then
  printf 'Chart %s version %s resolved to %s; expected %s\n' "$chart" "$version" "${resolved:-no digest}" "$digest" >&2
  exit 1
fi
printf '%s\n' "$digest"
