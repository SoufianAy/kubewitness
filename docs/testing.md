# Testing

kubewitness has two test layers. The reasoning behind the setup is in
[ADR 0010](adr/0010-test-environment-and-compatibility.md).

## Unit tests

```bash
make check   # go mod tidy -diff, gofmt, go vet, go test -race ./...
make lint    # golangci-lint
```

They need no cluster. Tools are tested through a real MCP client against fake
Kubernetes clients (`internal/tools/tools_test.go`).

## End-to-end tests against kind

Requirements: Docker, Go, [kind](https://kind.sigs.k8s.io/) (version in
`test/e2e/versions.env`), `kubectl`, `openssl`, and `helm` for the full profile.

```bash
make e2e                          # newest supported version, minimal profile
make e2e K8S=1.35                 # another version from the matrix
make e2e K8S=1.37 PROFILE=full    # with metrics-server, cert-manager, Argo CD, kube-prometheus-stack, Istio, Loki, Alloy, OpenSearch, Tempo, Jaeger, OpenShift CRDs
make e2e-down K8S=1.37            # delete the cluster and its local state
```

`make e2e` runs three steps you can also run alone:

| Target | What it does |
|---|---|
| `e2e-up` | creates `kubewitness-e2e-<version>`, installs RBAC, writes a ServiceAccount kubeconfig, installs the profile's add-ons and the test workloads, waits until every scenario shows its failure |
| `e2e-deploy` | builds the image, loads it into kind, runs kubewitness as a pod with a bearer token |
| `e2e-test` | runs `go test -tags e2e ./test/e2e/...` over stdio (ServiceAccount and cluster-admin) and over HTTP (if deployed) |

Clusters and credentials stay in `.e2e/<cluster>/` (gitignored); your
`~/.kube/config` is not touched. To poke around manually:

```bash
eval "$(hack/e2e.sh env 1.37)"
KUBECONFIG=$KUBEWITNESS_E2E_ADMIN_KUBECONFIG kubectl get pods -A
npx @modelcontextprotocol/inspector bin/kubewitness --kubeconfig "$KUBEWITNESS_E2E_SA_KUBECONFIG"
```

### Troubleshooting

- **`could not find a log line that matches "Reached target .*Multi-User System"`**
  when creating a second cluster: the host ran out of inotify instances.
  Delete other kind clusters (`make e2e-down K8S=...`) or raise the limits:

  ```bash
  sudo sysctl fs.inotify.max_user_instances=512 fs.inotify.max_user_watches=524288
  ```

- **Port conflicts**: the HTTP test uses a random local port for
  `kubectl port-forward`, so other services on your machine do not interfere.

### OpenShift API compatibility

GitHub Actions runs a separate kind job with pinned CRD schemas for
OpenShift 4.20, 4.21, 4.22 and 5.0. These jobs check API decoding, route
admission diagnostics and the ClusterVersion and ClusterOperator reports
with simulated status. They use hosted runners and public schemas, so
they require no Red Hat credentials and use no local disk.

The fixture setup retries transient CRD download failures up to three
times. It applies each manifest only after a successful download.

Run one fixture version on a development machine as follows.

```bash
export OPENSHIFT_API_MINOR=4.22
hack/e2e.sh up 1.37 openshift-api
hack/e2e.sh test 1.37 openshift-api
hack/e2e.sh down 1.37 openshift-api
```

OpenShift router behavior, SCC admission, Projects, ImageStreams and
DeploymentConfigs are covered by the separate OpenShift Local tests below.
A passing API fixture job does not establish a real-cluster pass.

### OpenShift Local

Route, SCC, ClusterVersion and ClusterOperator run in kind as CRDs with
fixture status. Real router admission, SCC admission, ImageStreams,
Projects and DeploymentConfigs need OpenShift itself. With
[OpenShift Local](https://developers.redhat.com/products/openshift-local)
(CRC, about 35 GB of disk, 4 vCPUs and 11 GB of memory, a free Red Hat
account for the pull secret):

```bash
crc setup                       # once, asks for sudo
crc start -p ~/.crc/pull-secret.txt
hack/e2e-crc.sh up              # RBAC, ServiceAccount kubeconfig, broken workloads in project kw-ocp
hack/e2e-crc.sh test            # TestOpenShiftLocal*
hack/e2e-crc.sh down            # remove the test projects; crc stop or crc delete afterwards
```

Keep the pull secret outside the repository. The profile runs manually,
not in CI.

### Test scenarios

`test/e2e/fixtures/shop.yaml` creates namespace `shop`:

| Workload | Failure |
|---|---|
| `checkout` | CrashLoopBackOff; credentials in env and log output |
| `catalog` | ImagePullBackOff (image does not exist) |
| `search` | Pending, requests more CPU than any node has |
| `payments` | Running but never ready (failing readiness probe) |
| `reports` | Pending, PVC with a nonexistent StorageClass |
| `cart` | healthy reference with a Service |

Values like `e2e-env-password` are fake credentials; tests fail if any of them
appears in kubewitness output.

## CI

- `ci.yml`: unit tests, lint, govulncheck, PR title on every PR.
- `e2e.yml`: minimal profile on every supported Kubernetes version for every
  PR and push to `main`; full profile weekly and on demand.

## Updating versions

All versions are pinned in [`test/e2e/versions.env`](../test/e2e/versions.env).

- **New kind release**: set `KIND_VERSION`, copy node images with digests
  from its release notes, keep the three newest minors in `K8S_VERSIONS`,
  update the compatibility table in the README.
- **Add-on charts**: bump the `*_CHART_VERSION` and run
  `make e2e PROFILE=full` locally before opening the PR.

## Incident report regression tests

The CI Go test job runs `TestMCPCompatibility` with fake backends enabled.
The [v0.4.1 baseline](../internal/tools/testdata/mcp-v0.4.1.json) records
the required argument names returned by MCP tools/list for all 25 tools.
Every tool must still advertise readOnlyHint. New tools and optional
arguments are allowed. Review removals and new required arguments before
updating the baseline. For a new release, run the helper `requiredInputs`
from the compatibility test against the signed release source and save
the resulting map as JSON under a new versioned filename.

The kind suite collects bundles using the restricted ServiceAccount.
`TestOfflineBundle` passes the JSON over stdin to the locally built
`kubewitness:e2e` Docker image with networking disabled and no mounts.
The scaled-down bundle-limit Deployment references missing ConfigMaps
to trigger truncation at 1024 bytes without starting a pod.

The chart job uses a fake Helm executable to simulate delayed tagging
and missing tags. Publication retries the known manifest tagging error
and missing version lookups up to twice each, after three and six seconds.
A digest mismatch fails immediately. Only a verified digest reaches signing.

## Scaling diagnostics

Run `go test -race ./internal/tools -run 'HorizontalScaling|Autoscaler'`
to exercise the MCP tools against fake Kubernetes clients. The tests cover
multiple autoscalers, API group and namespace collisions, stale conditions,
redaction, denied reads, normal minimum replicas and the incident window.

The kind fixture in `kw-scaling` has a zero-pod quota, a Deployment that
cannot create a pod, an HPA for that Deployment and an HPA with a missing
target. `TestScalingDiagnostics` checks triage, workload diagnosis and the
investigation report with the shipped ServiceAccount.

A quota lookup requires an active FailedCreate controller condition or a
recent FailedCreate event for a known owner UID. The event window is one
hour for workload diagnosis and the requested window for investigations.
Only the quota named in a standard exceeded-quota rejection is read. The
comparison uses the reported request and current quota status, so it
cannot predict whether admission would accept a future pod.

## Placement, impact and early warnings

Run the MCP tests with fake Kubernetes clients and a local Prometheus stub.

```bash
go test -race ./internal/tools -run 'Placement|Drift|ServiceImpact|Certificate|CostReview|BoundClaimReview'
```

- **Placement.** The kind `search` Deployment requests 500 CPUs per Pod.
  `TestDiagnostics` checks the exclusion reason and zero candidates.
  Up to three unscheduled Pods are assessed independently against one
  snapshot of up to 200 nodes and 2,000 assigned, unfinished Pods. Incomplete
  lists, denied reads or a namespace scope suppress the estimate. It checks
  readiness, cordons, hard taints, node selectors, required node affinity,
  requested resources and Pod slots. It omits Pod affinity, volume binding,
  topology spread, host ports, preemption and scheduler plugins.
- **Service impact.** The kind `payments` case links an unready backend to
  the `storefront` Ingress. Supplementary typed lists cover the first 500
  objects of each kind. The report shows up to 20 links. Client inference
  matches literal connection settings against exact Service names and
  standard DNS forms in the same namespace. It never dereferences environment
  sources. Disabling `diagnose_route` skips Ingress and OpenShift Route reads.
- **Template drift.** The kind setup changes a ReplicaSet's template after
  its Pod becomes ready. `TestPodTemplateDrift` checks both diagnostic paths
  and ensures neither environment value appears. Comparison covers declared
  container settings, volume sources and explicit service accounts. Extra
  injected containers and defaults are ignored. Admission and rolling
  updates can legitimately change a Pod.
- **Certificates.** With `diagnose_certificate` enabled, triage checks
  cert-manager status on demand. It flags expiry within 14 days, failed or
  missing readiness, unknown expiry on ready Certificates and renewal more
  than an hour overdue. No Secret is read. The full kind profile tests an
  unresolved issuer. Fake clocks cover the date boundaries.
- **Resource review.** For windows of at least 24h, the check requires
  stable, ready replicas, matching requests, no reported restarts and
  at least 80% sample count and time coverage per replica. CPU throttling
  at or above 10% in any interval suppresses the finding. For each resource,
  every replica must have a p95 below 30% and a peak below 50% of its request.
  The gap is the request minus the largest sampled peak, multiplied by the
  current replica count. Samples can miss spikes. No prices or replacement
  requests are inferred. For storage, the seven-day threshold applies to
  claim age. A single snapshot cannot establish how long a claim was idle.
