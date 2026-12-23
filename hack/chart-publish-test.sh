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
    if [[ $TEST_CASE == tag-fails || ( $TEST_CASE == tag-late && $(grep -c push "$TEST_CALLS") == 1 ) ]]; then
      echo 'failed to perform "Tag" on destination: manifest not found' >&2
      exit 1
    fi
    [[ $TEST_CASE != push-fails ]]
    ;;
  show)
    [[ $# == 5 && $2 == chart && $3 == oci://ghcr.io/example/charts/kubewitness && $4 == --version && $5 == 0.4.0 ]]
    if [[ $TEST_CASE == missing-tag || ( $TEST_CASE == visible-late && $(grep -c show "$TEST_CALLS") == 1 ) ]]; then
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
printf '#!/usr/bin/env bash\nexit 0\n' > "$mock_dir/sleep"
chmod +x "$mock_dir/helm" "$mock_dir/sleep"

publish() {
  bash hack/chart-publish.sh chart.tgz oci://ghcr.io/example/charts/kubewitness 0.4.0
}

export TEST_CASE=ok
[[ $(publish) == "$TEST_DIGEST" ]]
[[ $(cat "$TEST_CALLS") == $'push\nshow' ]]

for TEST_CASE in tag-late visible-late; do
  : > "$TEST_CALLS"
  [[ $(publish) == "$TEST_DIGEST" ]]
  if [[ $TEST_CASE == tag-late ]]; then
    [[ $(cat "$TEST_CALLS") == $'push\npush\nshow' ]]
  else
    [[ $(cat "$TEST_CALLS") == $'push\nshow\nshow' ]]
  fi
done

for TEST_CASE in push-fails tag-fails missing-tag wrong-digest; do
  : > "$TEST_CALLS"
  if output=$(publish 2>"$mock_dir/error"); then
    echo "chart publish unexpectedly succeeded: $TEST_CASE" >&2
    exit 1
  fi
  [[ -z $output ]]
  if [[ $TEST_CASE == tag-fails ]]; then
    [[ $(cat "$TEST_CALLS") == $'push\npush\npush' ]]
  elif [[ $TEST_CASE == missing-tag ]]; then
    [[ $(cat "$TEST_CALLS") == $'push\nshow\nshow\nshow' ]]
  elif [[ $TEST_CASE == push-fails ]]; then
    [[ $(cat "$TEST_CALLS") == push ]]
  else
    [[ $(cat "$TEST_CALLS") == $'push\nshow' ]]
  fi
done
echo "chart publish tests passed"
