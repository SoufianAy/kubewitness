#!/usr/bin/env bash
# kubewitness e2e test environment.
#
# Usage: hack/e2e.sh <command> [k8s-minor] [profile]
#
#   up      create the kind cluster, RBAC, a ServiceAccount kubeconfig, the
#           profile's add-ons and the broken test workloads
#   deploy  build the image, load it into kind and run kubewitness as a pod
#   test    run the e2e Go tests (stdio, and HTTP if deployed)
#   all     up + deploy + test
#   down    delete the cluster and its local state
#   env     print the environment variables for manual testing
#
#   k8s-minor  one of K8S_VERSIONS in test/e2e/versions.env (default K8S_DEFAULT)
#   profile    minimal: Kubernetes + test workloads (default, used in CI)
#              full:    + metrics-server, cert-manager, Argo CD, kube-prometheus-stack,
#                         Loki and Alloy, Tempo with telemetrygen
#
# Cluster state (kubeconfigs, tokens) lives in .e2e/<cluster>/ (gitignored);
# ~/.kube/config is never touched.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=../test/e2e/versions.env
source "$ROOT/test/e2e/versions.env"

CMD="${1:-}"
K8S="${2:-$K8S_DEFAULT}"
PROFILE="${3:-${E2E_PROFILE:-minimal}}"

image_var="NODE_IMAGE_${K8S//./_}"
NODE_IMAGE="${!image_var:-}"
if [[ -z "$NODE_IMAGE" ]]; then
  echo "unsupported Kubernetes version '$K8S' (supported: $K8S_VERSIONS)" >&2
  exit 1
fi
case "$PROFILE" in minimal|full|openshift-api) ;; *) echo "unknown profile '$PROFILE' (minimal|full|openshift-api)" >&2; exit 1 ;; esac

CLUSTER="kubewitness-e2e-${K8S//./-}"
OPENSHIFT_API_MINOR="${OPENSHIFT_API_MINOR:-4.20}"
if [[ "$PROFILE" == full || "$PROFILE" == openshift-api ]]; then
  case " $OPENSHIFT_API_MINORS " in
    *" $OPENSHIFT_API_MINOR "*) ;;
    *) echo "unsupported OpenShift API fixture version '$OPENSHIFT_API_MINOR'" >&2; exit 1 ;;
  esac
  ref_var="OPENSHIFT_API_${OPENSHIFT_API_MINOR//./_}"
  OPENSHIFT_API_REF="${!ref_var}"
fi
OPENSHIFT_FIXTURE_VERSION="$OPENSHIFT_API_MINOR.0"
if [[ "$PROFILE" == openshift-api ]]; then
  CLUSTER="$CLUSTER-ocp-${OPENSHIFT_API_MINOR//./-}"
fi
STATE="$ROOT/.e2e/$CLUSTER"
export KUBECONFIG="$STATE/admin.kubeconfig"
SA_KUBECONFIG="$STATE/kubewitness.kubeconfig"
HTTP_TOKEN_FILE="$STATE/http-token"
IMAGE="kubewitness:e2e"

log() { printf '\n==> %s\n' "$*"; }

require() {
  for bin in "$@"; do
    command -v "$bin" >/dev/null || { echo "missing required tool: $bin" >&2; exit 1; }
  done
}

check_kind_version() {
  local have
  have="$(kind version | awk '{print $2}')"
  if [[ "$have" != "$KIND_VERSION" ]]; then
    echo "warning: kind $have installed, test environment pins $KIND_VERSION" >&2
  fi
}

cluster_exists() { kind get clusters 2>/dev/null | grep -qx "$CLUSTER"; }

create_cluster() {
  if cluster_exists; then
    log "cluster $CLUSTER exists"
    kind export kubeconfig --name "$CLUSTER" --kubeconfig "$KUBECONFIG" >/dev/null
    return
  fi
  log "creating cluster $CLUSTER ($NODE_IMAGE)"
  mkdir -p "$STATE"
  kind create cluster --name "$CLUSTER" --image "$NODE_IMAGE" \
    --config "$ROOT/test/e2e/kind/cluster.yaml" --kubeconfig "$KUBECONFIG" --wait 180s
}

install_rbac() {
  log "installing kubewitness RBAC"
  kubectl apply -f "$ROOT/deploy/rbac/" >/dev/null
}

# A kubeconfig that authenticates as the kubewitness ServiceAccount, so e2e
# tests run with exactly the shipped least-privilege permissions.
write_sa_kubeconfig() {
  log "writing ServiceAccount kubeconfig"
  local server ca token
  server="$(kubectl config view --minify -o jsonpath='{.clusters[0].cluster.server}')"
  ca="$(kubectl config view --minify --raw -o jsonpath='{.clusters[0].cluster.certificate-authority-data}')"
  token="$(kubectl -n kubewitness create token kubewitness --duration=24h)"
  umask 077
  cat >"$SA_KUBECONFIG" <<EOF
apiVersion: v1
kind: Config
clusters:
  - name: $CLUSTER
    cluster:
      server: $server
      certificate-authority-data: $ca
users:
  - name: kubewitness
    user:
      token: $token
contexts:
  - name: kubewitness@$CLUSTER
    context: {cluster: $CLUSTER, user: kubewitness}
current-context: kubewitness@$CLUSTER
EOF
}

helm_install() {
  local name="$1" chart="$2" version="$3" namespace="$4"; shift 4
  log "add-on $name $version"
  helm upgrade --install "$name" "$chart" --version "$version" \
    --namespace "$namespace" --create-namespace \
    --values "$ROOT/test/e2e/addons/$name.yaml" --wait --timeout 10m "$@" >/dev/null
}

install_addons() {
  [[ "$PROFILE" == full ]] || return 0
  require helm
  helm_install metrics-server metrics-server "$METRICS_SERVER_CHART_VERSION" kube-system \
    --repo https://kubernetes-sigs.github.io/metrics-server/
  helm_install cert-manager oci://quay.io/jetstack/charts/cert-manager "$CERT_MANAGER_CHART_VERSION" cert-manager
  helm_install argo-cd oci://ghcr.io/argoproj/argo-helm/argo-cd "$ARGOCD_CHART_VERSION" argocd
  kubectl apply -f "$ROOT/test/e2e/addons/argocd-apps.yaml" >/dev/null
  helm_install kube-prometheus-stack oci://ghcr.io/prometheus-community/charts/kube-prometheus-stack \
    "$KUBE_PROMETHEUS_STACK_CHART_VERSION" monitoring
  helm_install istio-base base "$ISTIO_CHART_VERSION" istio-system --repo https://blob.istio.io/istio-release/charts
  helm_install istiod istiod "$ISTIO_CHART_VERSION" istio-system --repo https://blob.istio.io/istio-release/charts
  # The mesh scenario needs the PodMonitor CRD of kube-prometheus-stack.
  kubectl apply -f "$ROOT/test/e2e/addons/istio-mesh.yaml" >/dev/null
  kubectl -n mesh rollout status deployment/orders deployment/frontend deployment/legacy --timeout=300s >/dev/null
  helm_install loki loki "$LOKI_CHART_VERSION" logging --repo https://grafana.github.io/helm-charts
  helm_install alloy alloy "$ALLOY_CHART_VERSION" logging --repo https://grafana.github.io/helm-charts
  log "add-on opensearch"
  kubectl apply -f "$ROOT/test/e2e/addons/opensearch.yaml" >/dev/null
  kubectl -n logging rollout status deployment/opensearch --timeout=400s >/dev/null
  kubectl -n logging create job es-logs-initial --from=cronjob/es-logs >/dev/null
  kubectl -n logging wait --for=condition=complete job/es-logs-initial --timeout=180s >/dev/null
  log "add-on tempo"
  kubectl create namespace tracing --dry-run=client -o yaml | kubectl apply -f - >/dev/null
  kubectl apply -f "$ROOT/test/e2e/addons/tempo.yaml" >/dev/null
  kubectl -n tracing rollout status deployment/tempo --timeout=300s >/dev/null
  kubectl -n tracing create job telemetrygen-initial --from=cronjob/telemetrygen >/dev/null
  log "add-on jaeger"
  kubectl apply -f "$ROOT/test/e2e/addons/jaeger.yaml" >/dev/null
  kubectl -n tracing rollout status deployment/jaeger --timeout=300s >/dev/null
  kubectl -n tracing create job telemetrygen-jaeger-initial --from=cronjob/telemetrygen-jaeger >/dev/null
}

# Wait until the broken workloads actually show their failure, so tests
# assert on stable state rather than racing the kubelet.
wait_for() {
  local what="$1" jsonpath="$2" pattern="$3" deadline=$((SECONDS + 240))
  until kubectl -n shop get pods -l "app=$what" -o jsonpath="$jsonpath" 2>/dev/null | grep -Eq "$pattern"; do
    if ((SECONDS > deadline)); then
      echo "timed out waiting for scenario '$what' ($pattern)" >&2
      kubectl -n shop get pods -o wide >&2
      exit 1
    fi
    sleep 5
  done
}

# OpenShift CRDs from openshift/api plus objects whose status kind cannot
# produce: an admitted and a rejected Route, a failing update and a
# degraded ClusterOperator.
install_openshift() {
  log "add-on OpenShift CRDs ($OPENSHIFT_API_REF)"
  local base="https://raw.githubusercontent.com/openshift/api/$OPENSHIFT_API_REF" f
  for f in route/v1/zz_generated.crd-manifests/routes.crd.yaml \
    security/v1/zz_generated.crd-manifests/0000_03_config-operator_01_securitycontextconstraints.crd.yaml \
    config/v1/zz_generated.crd-manifests/0000_00_cluster-version-operator_01_clusteroperators.crd.yaml \
    config/v1/zz_generated.crd-manifests/0000_00_cluster-version-operator_01_clusterversions-Default.crd.yaml; do
    # Retry transient HTTP failures before kubectl sees any partial response.
    curl -fsSL --retry 3 --connect-timeout 10 --max-time 30 --retry-max-time 60 \
      -o "$STATE/${f##*/}" "$base/$f"
    kubectl apply --server-side -f "$STATE/${f##*/}" >/dev/null
  done
  kubectl wait --for=condition=Established crd/routes.route.openshift.io crd/clusterversions.config.openshift.io \
    crd/clusteroperators.config.openshift.io --timeout=60s >/dev/null
  sed "s/stable-4.20/stable-$OPENSHIFT_API_MINOR/" "$ROOT/test/e2e/addons/openshift.yaml" |
    kubectl apply -f - >/dev/null
  local now; now="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  status() { kubectl patch "$@" --subresource=status --type=merge >/dev/null; }
  status -n shop route/cart -p '{"status":{"ingress":[{"routerName":"default","host":"cart.apps.example.test","conditions":[{"type":"Admitted","status":"True","lastTransitionTime":"'"$now"'"}]}]}}'
  status -n shop route/cart-copy -p '{"status":{"ingress":[{"routerName":"default","host":"cart.apps.example.test","conditions":[{"type":"Admitted","status":"False","reason":"HostAlreadyClaimed","message":"route cart already exposes cart.apps.example.test and is older","lastTransitionTime":"'"$now"'"}]}]}}'
  status clusterversion/version -p '{"status":{"desired":{"version":"'"$OPENSHIFT_FIXTURE_VERSION"'","image":"quay.io/openshift-release-dev/ocp-release:'"$OPENSHIFT_FIXTURE_VERSION"'-x86_64"},"observedGeneration":1,"versionHash":"x","availableUpdates":[],"conditions":[{"type":"Failing","status":"True","reason":"ClusterOperatorDegraded","message":"Cluster operator ingress is degraded","lastTransitionTime":"'"$now"'"},{"type":"Progressing","status":"True","message":"Working towards '"$OPENSHIFT_FIXTURE_VERSION"'","lastTransitionTime":"'"$now"'"}]}}'
  status clusteroperator/ingress -p '{"status":{"conditions":[{"type":"Available","status":"True","lastTransitionTime":"'"$now"'"},{"type":"Degraded","status":"True","reason":"IngressDegraded","message":"The default IngressController has 0 of 2 ready replicas","lastTransitionTime":"'"$now"'"}]}}'
  status clusteroperator/dns -p '{"status":{"conditions":[{"type":"Available","status":"True","lastTransitionTime":"'"$now"'"},{"type":"Degraded","status":"False","lastTransitionTime":"'"$now"'"}]}}'
}

install_fixtures() {
  log "installing test workloads"
  kubectl apply -f "$ROOT/test/e2e/fixtures/" >/dev/null
  if [[ "$PROFILE" == full ]]; then
    kubectl apply -f "$ROOT/test/e2e/addons/cert-manager-certs.yaml" >/dev/null
  fi
  if [[ "$PROFILE" == full || "$PROFILE" == openshift-api ]]; then
    install_openshift
  fi
  kubectl -n shop rollout status deployment/cart --timeout=180s >/dev/null
  wait_for checkout '{.items[*].status.containerStatuses[*].restartCount}' '[1-9]'
  wait_for catalog '{.items[*].status.containerStatuses[*].state.waiting.reason}' 'ErrImagePull|ImagePullBackOff'
  wait_for search '{.items[*].status.conditions[?(@.type=="PodScheduled")].reason}' 'Unschedulable'
  wait_for reports '{.items[*].status.phase}' 'Pending'
  wait_for notifier '{.items[*].status.containerStatuses[*].state.waiting.reason}' 'CreateContainerConfigError'
  kubectl -n shop rollout status deployment/hot --timeout=180s >/dev/null
  kubectl -n kw-drift wait --for=jsonpath='{.status.readyReplicas}'=1 rs/worker --timeout=120s >/dev/null
  kubectl -n kw-drift set env rs/worker MODE=updated-mode >/dev/null
  log "test workloads are in their expected states"
}

deploy_kubewitness() {
  require docker
  log "building $IMAGE"
  docker build -q -t "$IMAGE" --build-arg VERSION=e2e --build-arg COMMIT="$(git -C "$ROOT" rev-parse --short HEAD)" "$ROOT" >/dev/null
  kind load docker-image "$IMAGE" --name "$CLUSTER" >/dev/null
  if [[ ! -s "$HTTP_TOKEN_FILE" ]]; then
    (umask 077; openssl rand -hex 32 >"$HTTP_TOKEN_FILE")
  fi
  kubectl -n kubewitness create secret generic kubewitness-http-token \
    --from-file=token="$HTTP_TOKEN_FILE" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
  log "deploying kubewitness"
  # Same manifest users apply, with the locally built image swapped in.
  sed -e "s#image: ghcr.io/soufianay/kubewitness:.*#image: $IMAGE\n          imagePullPolicy: Never#" \
    "$ROOT/deploy/kubernetes/kubewitness.yaml" | kubectl apply -f - >/dev/null
  kubectl -n kubewitness rollout status deployment/kubewitness --timeout=120s
}

print_env() {
  echo "export KUBEWITNESS_E2E_PROFILE=$PROFILE"
  echo "export KUBEWITNESS_E2E_ADMIN_KUBECONFIG=$KUBECONFIG"
  echo "export KUBEWITNESS_E2E_SA_KUBECONFIG=$SA_KUBECONFIG"
  echo "export KUBEWITNESS_E2E_HTTP_TOKEN_FILE=$HTTP_TOKEN_FILE"
}

PF_PIDS=()
cleanup() { for pid in "${PF_PIDS[@]}"; do kill "$pid" 2>/dev/null || true; done; }
trap cleanup EXIT

# port_forward <namespace> <service> <port> <health path>: forwards to a free
# local port (fixed ports collide with whatever else runs on the developer's
# machine), waits until the health path answers and sets PF_PORT.
port_forward() {
  local ns=$1 svc=$2 remote=$3 health=$4 pf_log="$STATE/port-forward-$2.log"
  PF_PORT=""
  kubectl -n "$ns" port-forward "service/$svc" ":$remote" >"$pf_log" 2>&1 &
  PF_PIDS+=($!)
  for _ in $(seq 1 30); do
    PF_PORT="$(sed -n 's/^Forwarding from 127\.0\.0\.1:\([0-9]*\) .*/\1/p' "$pf_log" | head -1)"
    if [[ -n "$PF_PORT" ]] && curl -fsS -o /dev/null "http://127.0.0.1:$PF_PORT$health" 2>/dev/null; then
      return
    fi
    PF_PORT=""
    sleep 1
  done
  echo "port-forward to $ns/$svc did not come up:" >&2
  cat "$pf_log" >&2
  exit 1
}

run_tests() {
  if [[ "$PROFILE" == openshift-api ]]; then
    KUBEWITNESS_E2E_PROFILE="$PROFILE" \
    KUBEWITNESS_E2E_OPENSHIFT_VERSION="$OPENSHIFT_FIXTURE_VERSION" \
    KUBEWITNESS_E2E_SA_KUBECONFIG="$SA_KUBECONFIG" \
      go -C "$ROOT" test -tags e2e -count=1 -v -run '^TestOpenShift$' ./test/e2e/...
    return
  fi
  local http_url="" prometheus_url="" loki_url="" tempo_url="" jaeger_url="" es_url=""
  if kubectl -n kubewitness get deployment kubewitness >/dev/null 2>&1; then
    port_forward kubewitness kubewitness 8080 /healthz
    http_url="http://127.0.0.1:$PF_PORT/mcp"
  fi
  if kubectl -n monitoring get service kube-prometheus-stack-prometheus >/dev/null 2>&1; then
    port_forward monitoring kube-prometheus-stack-prometheus 9090 /-/ready
    prometheus_url="http://127.0.0.1:$PF_PORT"
  fi
  if kubectl -n logging get service loki >/dev/null 2>&1; then
    port_forward logging loki 3100 /ready
    loki_url="http://127.0.0.1:$PF_PORT"
  fi
  if kubectl -n logging get service opensearch >/dev/null 2>&1; then
    port_forward logging opensearch 9200 /_cluster/health
    es_url="http://127.0.0.1:$PF_PORT"
  fi
  if kubectl -n tracing get service tempo >/dev/null 2>&1; then
    port_forward tracing tempo 3200 /ready
    tempo_url="http://127.0.0.1:$PF_PORT"
  fi
  if kubectl -n tracing get service jaeger >/dev/null 2>&1; then
    port_forward tracing jaeger 16686 /
    jaeger_url="http://127.0.0.1:$PF_PORT"
  fi
  log "running e2e tests against $CLUSTER (profile $PROFILE)"
  KUBEWITNESS_E2E_PROFILE="$PROFILE" \
  KUBEWITNESS_E2E_OPENSHIFT_VERSION="$OPENSHIFT_FIXTURE_VERSION" \
  KUBEWITNESS_E2E_ADMIN_KUBECONFIG="$KUBECONFIG" \
  KUBEWITNESS_E2E_SA_KUBECONFIG="$SA_KUBECONFIG" \
  KUBEWITNESS_E2E_HTTP_URL="$http_url" \
  KUBEWITNESS_E2E_PROMETHEUS_URL="$prometheus_url" \
  KUBEWITNESS_E2E_LOKI_URL="$loki_url" \
  KUBEWITNESS_E2E_TEMPO_URL="$tempo_url" \
  KUBEWITNESS_E2E_JAEGER_URL="$jaeger_url" \
  KUBEWITNESS_E2E_ES_URL="$es_url" \
  KUBEWITNESS_E2E_HTTP_TOKEN_FILE="$HTTP_TOKEN_FILE" \
    go -C "$ROOT" test -tags e2e -count=1 -v ./test/e2e/...
}

case "$CMD" in
  up)
    require kind kubectl; check_kind_version
    create_cluster; install_rbac; write_sa_kubeconfig; install_addons; install_fixtures ;;
  deploy)
    require kind kubectl openssl; deploy_kubewitness ;;
  test)
    require kubectl go curl; write_sa_kubeconfig; run_tests ;;
  all)
    "$0" up "$K8S" "$PROFILE"; "$0" deploy "$K8S" "$PROFILE"; "$0" test "$K8S" "$PROFILE" ;;
  down)
    require kind
    log "deleting cluster $CLUSTER"
    kind delete cluster --name "$CLUSTER" --kubeconfig "$KUBECONFIG" || true
    rm -rf "$STATE" ;;
  env)
    print_env ;;
  *)
    sed -n '2,20p' "$0" | sed 's/^# \{0,1\}//'; exit 1 ;;
esac
