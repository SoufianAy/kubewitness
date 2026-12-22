#!/usr/bin/env bash
# kubewitness e2e tests against OpenShift Local (CRC).
#
# Usage: hack/e2e-crc.sh <up|test|down|env>
#
#   up    install RBAC, a ServiceAccount kubeconfig and the broken test
#         workloads in a running CRC cluster
#   test  run the OpenShift e2e tests (TestOpenShiftLocal*)
#   down  delete the test projects and the kubewitness namespace; CRC keeps running
#   env   print the environment variables for manual testing
#
# CRC itself is set up and started by you (crc setup, crc start). State
# lives in .e2e/crc/ (gitignored); ~/.kube/config is never touched.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
STATE="$ROOT/.e2e/crc"
export KUBECONFIG="$STATE/admin.kubeconfig"
SA_KUBECONFIG="$STATE/kubewitness.kubeconfig"
CMD="${1:-}"

log() { printf '\n==> %s\n' "$*"; }

admin_kubeconfig() {
  command -v crc >/dev/null || { echo "crc is not installed" >&2; exit 1; }
  local source="$HOME/.crc/machines/crc/kubeconfig"
  [[ -r "$source" ]] || { echo "CRC kubeconfig is missing: crc start" >&2; exit 1; }
  kubectl --kubeconfig "$source" --request-timeout=10s get --raw=/readyz >/dev/null ||
    { echo "CRC Kubernetes API is not ready: crc start" >&2; exit 1; }
  mkdir -p "$STATE"
  (umask 077; cp "$source" "$KUBECONFIG")
}

write_sa_kubeconfig() {
  local server ca token
  server="$(kubectl config view --minify -o jsonpath='{.clusters[0].cluster.server}')"
  ca="$(kubectl config view --minify --raw -o jsonpath='{.clusters[0].cluster.certificate-authority-data}')"
  token="$(kubectl -n kubewitness create token kubewitness --duration=24h)"
  umask 077
  cat >"$SA_KUBECONFIG" <<EOT
apiVersion: v1
kind: Config
clusters:
  - name: crc
    cluster:
      server: $server
      certificate-authority-data: $ca
users:
  - name: kubewitness
    user:
      token: $token
contexts:
  - name: kubewitness@crc
    context: {cluster: crc, user: kubewitness}
current-context: kubewitness@crc
EOT
}

project() {
  kubectl get namespace "$1" >/dev/null 2>&1 || kubectl create -f - >/dev/null <<EOT
apiVersion: project.openshift.io/v1
kind: ProjectRequest
metadata: {name: $1}
EOT
}

up() {
  admin_kubeconfig
  log "waiting for OpenShift APIs"
  kubectl wait --for=condition=Available \
    apiservice/v1.route.openshift.io apiservice/v1.image.openshift.io --timeout=180s
  log "installing kubewitness RBAC"
  kubectl apply -f "$ROOT/deploy/rbac/" >/dev/null
  write_sa_kubeconfig
  log "installing test workloads"
  project kw-ocp
  kubectl apply -f "$ROOT/test/e2e/openshift/fixtures.yaml" >/dev/null
  if kubectl api-resources --api-group=apps.openshift.io -o name | grep -q deploymentconfigs; then
    kubectl apply -f "$ROOT/test/e2e/openshift/deploymentconfig.yaml" >/dev/null
  fi
  kubectl -n kw-ocp rollout status deployment/web --timeout=300s >/dev/null
  sleep 2 # the older Route must be admitted first
  project kw-ocp-late
  kubectl apply -f "$ROOT/test/e2e/openshift/late.yaml" >/dev/null
  log "waiting for the expected failures"
  local deadline=$((SECONDS + 300))
  until kubectl -n kw-ocp get pods -l app=fromstream -o jsonpath='{.items[*].status.containerStatuses[*].state.waiting.reason}' 2>/dev/null |
    grep -Eq 'ErrImagePull|ImagePullBackOff'; do
    ((SECONDS < deadline)) || { echo "fromstream does not fail to pull" >&2; exit 1; }
    sleep 5
  done
  log "test workloads are in their expected states"
}

run_tests() {
  [[ -f "$SA_KUBECONFIG" ]] || { echo "run '$0 up' first" >&2; exit 1; }
  log "running OpenShift e2e tests"
  KUBEWITNESS_E2E_PROFILE=openshift \
  KUBEWITNESS_E2E_ADMIN_KUBECONFIG="$KUBECONFIG" \
  KUBEWITNESS_E2E_SA_KUBECONFIG="$SA_KUBECONFIG" \
    go -C "$ROOT" test -tags e2e -count=1 -v -run '^TestOpenShiftLocal' ./test/e2e/...
}

down() {
  admin_kubeconfig
  log "deleting test projects"
  kubectl delete namespace kw-ocp kw-ocp-late --ignore-not-found --wait=false >/dev/null
  kubectl delete -f "$ROOT/deploy/rbac/" --ignore-not-found --wait=false >/dev/null
  rm -rf "$STATE"
}

case "$CMD" in
  up) up ;;
  test) run_tests ;;
  down) down ;;
  env)
    echo "export KUBEWITNESS_E2E_PROFILE=openshift"
    echo "export KUBEWITNESS_E2E_ADMIN_KUBECONFIG=$KUBECONFIG"
    echo "export KUBEWITNESS_E2E_SA_KUBECONFIG=$SA_KUBECONFIG" ;;
  *) sed -n '2,13p' "$0" >&2; exit 1 ;;
esac
