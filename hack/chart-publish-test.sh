#!/usr/bin/env bash
set -euo pipefail

mock_dir=$(mktemp -d)
trap 'rm -rf -- "$mock_dir"' EXIT
export PATH="$mock_dir:$PATH"
export TEST_DIGEST="sha256:$(printf '%064d' 1)"
export TEST_CALLS="$mock_dir/calls"
cat > "$mock_dir/helm" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
echo "$1" >> "$TEST_CALLS"
case "$1" in
  push)
    [[ $# == 3 && $2 == chart.tgz && $3 == oci://ghcr.io/example/charts ]]
    echo "Digest: $TEST_DIGEST" >&2
    [[ $TEST_CASE != push-fails ]]
    ;;
  show)
    [[ $# == 5 && $2 == chart && $3 == oci://ghcr.io/example/charts/kubewitness && $4 == --version && $5 == 0.4.0 ]]
    if [[ $TEST_CASE == missing-tag ]]; then
      echo 'chart tag not found' >&2
      exit 1
    fi
    if [[ $TEST_CASE == wrong-digest ]]; then
      printf 'Digest: sha256:%064d\n' 2 >&2
    else
      echo "Digest: $TEST_DIGEST" >&2
    fi
    ;;
  *) exit 99 ;;
esac
MOCK
chmod +x "$mock_dir/helm"

publish() {
  bash hack/chart-publish.sh chart.tgz oci://ghcr.io/example/charts/kubewitness 0.4.0
}

export TEST_CASE=ok
[[ $(publish) == "$TEST_DIGEST" ]]
[[ $(cat "$TEST_CALLS") == $'push\nshow' ]]

for TEST_CASE in push-fails missing-tag wrong-digest; do
  : > "$TEST_CALLS"
  if output=$(publish 2>"$mock_dir/error"); then
    echo "chart publish unexpectedly succeeded: $TEST_CASE" >&2
    exit 1
  fi
  [[ -z $output ]]
  if [[ $TEST_CASE == push-fails ]]; then
    [[ $(cat "$TEST_CALLS") == push ]]
  else
    [[ $(cat "$TEST_CALLS") == $'push\nshow' ]]
  fi
done
echo "chart publish tests passed"
