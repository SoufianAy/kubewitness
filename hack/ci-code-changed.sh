#!/usr/bin/env bash
# Decides whether a CI run must build and test: prints code=true|false to
# $GITHUB_OUTPUT. Changes that only touch documentation skip the expensive
# jobs; anything else, and every case that cannot be decided, runs them.
#
# The jobs are skipped, not removed, so required status checks still report.
set -euo pipefail

decide() {
  echo "code=$1" >> "${GITHUB_OUTPUT:-/dev/stdout}"
  echo "build and test: $1 ($2)"
  exit 0
}

case "${EVENT:-}" in
  pull_request|push) ;;
  *) decide true "event ${EVENT:-unknown} always runs everything" ;;
esac

if [[ -z "${BASE:-}" || "$BASE" =~ ^0+$ ]] ||
   ! changed=$(git diff --name-only "$BASE" "${HEAD:-HEAD}" 2>/dev/null) ||
   [[ -z "$changed" ]]; then
  decide true "no comparable base commit"
fi

echo "changed files:"
printf '  %s\n' $changed
docs_only='(\.md$|^docs/|^LICENSE$|^\.github/ISSUE_TEMPLATE/|^\.github/pull_request_template\.md$)'
if grep -Evq "$docs_only" <<<"$changed"; then
  decide true "code or configuration changed"
fi
decide false "documentation only"
