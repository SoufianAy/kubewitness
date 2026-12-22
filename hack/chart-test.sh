#!/usr/bin/env bash
# Lints the Helm chart, renders it in its main variants and checks that the
# guardrails refuse unsafe values. Needs helm.
set -euo pipefail
chart=charts/kubewitness
helm lint --strict "$chart"

render() { helm template t "$chart" -n kubewitness "$@"; }
expect_fail() {
  local want=$1; shift
  if out=$(render "$@" 2>&1); then
    echo "FAIL: rendered although it should be refused: $*"; exit 1
  fi
  grep -q "$want" <<<"$out" || { echo "FAIL: wrong error for $*: $out"; exit 1; }
  echo "ok: refused $*"
}
expect() {
  local want=$1; shift
  render "$@" | grep -Eq "$want" || { echo "FAIL: '$want' missing for $*"; exit 1; }
  echo "ok: $want"
}

# Secure defaults
expect 'kind: NetworkPolicy'
expect 'readOnlyRootFilesystem: true'
expect 'runAsNonRoot: true'
expect 'kind: ClusterRoleBinding'
expect 'transport: http'
expect 'httpTokenFile: /var/run/kubewitness/token/token'
if render | grep -Eq '^\s+- secrets$|verbs: \[.*(create|update|patch|delete)'; then
  echo "FAIL: default RBAC grants secrets or write verbs"; exit 1
fi
echo "ok: default RBAC is read-only and without secrets"

# Variants
expect 'kind: RoleBinding' --set rbac.scope=namespaces --set 'rbac.namespaces={shop}'
expect '      - shop' --set rbac.scope=namespaces --set 'rbac.namespaces={shop}'
expect 'image: ghcr.io/soufianay/kubewitness@sha256:0{64}' --set image.digest=sha256:0000000000000000000000000000000000000000000000000000000000000000
expect '^    - diagnose$' --set 'config.toolsets={diagnose}'
expect 'secretName: mine' --set auth.existingSecret=mine
expect 'url: http://prom.monitoring:9090' --set config.backends.prometheus.url=http://prom.monitoring:9090
expect '^    - ports:$|port: 9090' --set 'networkPolicy.egress.extraRules[0].ports[0].port=9090'
expect 'mountPath: /etc/kubewitness/prometheus' --set 'extraVolumeMounts[0].name=prom' --set 'extraVolumeMounts[0].mountPath=/etc/kubewitness/prometheus'
expect 'secretName: prom-token' --set 'extraVolumes[0].name=prom' --set 'extraVolumes[0].secret.secretName=prom-token'
render --set auth.existingSecret=mine | grep -q '^kind: Secret' && { echo "FAIL: Secret created despite existingSecret"; exit 1; }
render --set networkPolicy.enabled=false | grep -q 'kind: NetworkPolicy' && { echo "FAIL: NetworkPolicy not disabled"; exit 1; }

# Guardrails
expect_fail 'may only grant get, list and watch' --set 'rbac.extraRules[0].apiGroups[0]=x' --set 'rbac.extraRules[0].resources[0]=y' --set 'rbac.extraRules[0].verbs[0]=delete'
expect_fail 'may only grant get, list and watch' --set 'rbac.extraRules[0].apiGroups[0]=x' --set 'rbac.extraRules[0].resources[0]=y' --set 'rbac.extraRules[0].verbs[0]=*'
expect_fail 'must not grant secrets' --set 'rbac.extraRules[0].apiGroups[0]=' --set 'rbac.extraRules[0].resources[0]=secrets' --set 'rbac.extraRules[0].verbs[0]=get'
expect_fail 'must not grant secrets' --set 'rbac.extraRules[0].apiGroups[0]=*' --set 'rbac.extraRules[0].resources[0]=*' --set 'rbac.extraRules[0].verbs[0]=get'
expect_fail 'must list at least one namespace' --set rbac.scope=namespaces
expect_fail 'must be "cluster" or "namespaces"' --set rbac.scope=everything
bash hack/chart-publish-test.sh
echo "chart tests passed"
