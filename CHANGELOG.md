# Changelog

All notable changes are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the project uses
[Semantic Versioning](https://semver.org/). While on `0.x`, minor versions may
contain breaking changes; they are marked **Breaking**.

## [Unreleased]

### Added

- `diagnose_workload` and `investigate` estimate node placement for Pending
  Pods and explain exclusions. Both compare live Pods with the workload
  template and report changed fields without printing configuration values.
- `diagnose_service` shows backend workloads, shared Pods, possible clients
  and incoming Ingress and OpenShift routes in the same namespace.
- `cluster_triage` highlights cert-manager readiness, expiry and overdue
  renewal problems, plus older bound claims without current Pod references.
- `workload_metrics` and `investigate` flag potentially oversized CPU and
  memory requests when at least 24 hours of per-replica history support it.
- `cluster_triage` surfaces autoscaler failures and demand above the replica
  ceiling even when all pods are ready. `diagnose_workload` and `investigate`
  show matching HPAs, resource utilization targets and scaling conditions.
  Investigations also date the last scale operation within the window.
- Workload reports compare quota rejections with current usage and limits.
  The incident timeline includes the previous failed exit of each container.

### Fixed

- A pending certificate renewal no longer implies a missed renewal.
  Certificate queries with a namespace now use namespaced reads, and the
  overview redacts condition messages.
- Node capacity accounts for restartable init containers running alongside
  later init containers and for Pod-level requests.
- A ready container with earlier restarts no longer triggers a crash-loop
  error. A previous OOM kill still produces a warning.
- Reuse one event list per workload diagnosis and keep events from replaced
  pods out of current findings. Triage now selects the latest creation
  failure by time.

## [0.5.0] - 2026-12-23

### Added

- CI checks MCP compatibility against v0.4.1 and inspects support bundles
  without network access after collection on kind.

### Fixed

- Separate warning events from different pod UIDs in the incident timeline
  and show collection gaps before lengthy findings.
- Retry transient Helm tagging and lookup failures with the same archive.
  A digest mismatch still stops publication before signing.

- `investigate` selects warning events independently of API order, filters log
  patterns to the selected window and reports unavailable trace details.
  Diagnosis and metrics now reuse the workload pod list within a call.
- `bundle inspect` rejects malformed targets, empty reports and inconsistent
  time windows without echoing untrusted JSON fields in errors.

## [0.4.1] - 2026-12-22

### Fixed

- Fail the Helm release job if the registry rejects the push. Verify that
  the published chart tag resolves to the pushed digest before signing
  ([#36](https://github.com/SoufianAy/kubewitness/pull/36)).

## [0.4.0] - 2026-12-22

### Added

- GitHub Actions validates OpenShift API fixtures from pinned 4.20, 4.21,
  4.22 and 5.0 schema snapshots. Real OpenShift Local tests run separately.

- `get_rollout_history` compares the current revision with a healthy
  baseline, including configuration references and available Istio telemetry.
- `cluster_info` accepts `upgradeTarget` to check version skew, recorded
  manifest versions and observed use of removed Kubernetes APIs.

- `node_capacity` accepts `checkDrain` to assess disruption budgets, local
  volumes and rescheduling constraints for one node.
- `check_access` accepts an `operation` to explain the current identity's
  access using an authorizer decision and visible binding evidence.

- `kubewitness bundle collect` exports a bounded workload investigation.
  `kubewitness bundle inspect` reads its findings and collection gaps offline.

- `diagnose_workload` follows bound claims through PVs, StorageClasses and
  available CSI attachment state alongside workload events.
- `diagnose_service` reports DNS naming and resolver evidence, including
  kube-dns endpoints and optional source pod settings.

- `workload_metrics` reports rightsizing evidence from p95, peak usage,
  request and limit ratios, CPU throttling and sampling coverage.
- `investigate` includes dated Prometheus trends and retained controller
  revisions in an evidence timeline with source references and collection gaps.

- Optional `autoDiscovery` in the configuration file and Helm values.
  At startup, it limits Istio, cert-manager and GitOps tools to clusters
  serving the relevant Kubernetes API groups. Explicit tool overrides
  still apply.

## [0.3.0] - 2026-12-20

### Added

- Jaeger as a trace backend (`--jaeger-url` or `backends.jaeger`, API v3):
  `find_traces`, `get_trace` and `investigate` work with Tempo or Jaeger
  ([ADR 0017](docs/adr/0017-jaeger-and-elasticsearch.md)).
- Elasticsearch and OpenSearch as a log backend (`--elasticsearch-url` or
  `backends.elasticsearch`): `search_logs` with namespace, pod, container
  and Lucene query string filters, and error patterns in `investigate`.
  Configurable index pattern and field names (ECS by default), token file
  with Bearer, ApiKey or Basic.
- `find_traces` takes an `operation`.
- `diagnose_mesh` (toolset `platform`): Istio diagnosis of a Service or
  workload from the Istio resources and, with Prometheus,
  `istio_requests_total` ([ADR 0018](docs/adr/0018-service-mesh.md)).
- OpenShift support in the existing tools ([ADR 0019](docs/adr/0019-openshift.md)):
  Routes in `diagnose_route`, DeploymentConfigs in `diagnose_workload` and
  `cluster_triage`, SecurityContextConstraint rejections, missing
  ImageStream tags, ClusterVersion and ClusterOperators in
  `cluster_triage`, the OpenShift version in `cluster_info`, and projects
  for users who cannot list namespaces.
- `cluster_triage` explains workloads without pods by their FailedCreate
  events, for example pods rejected by SecurityContextConstraints.
- e2e profile against OpenShift Local (`hack/e2e-crc.sh`), run manually.
- Managed clusters (EKS, AKS, GKE): `cluster_info` names the provider,
  `node_capacity` groups nodes into node groups, node pools and Karpenter
  NodePools with instance types, zones and spot capacity. `cluster_triage`
  reports Karpenter NodePools and NodeClaims (not ready, limits reached,
  launch failures) and node groups in cluster-autoscaler backoff.
  `diagnose_workload` explains why no node is added for Pending pods,
  zonal volume conflicts, cloud volume attach errors, and workload
  identity that the pods did not get (IRSA, EKS Pod Identity, Azure, GKE).
  `diagnose_service` reports LoadBalancer Services without an address.

- `gitops_status` (toolset `gitops`): Argo CD Applications and Flux
  Kustomizations, HelmReleases and sources that are out of sync, degraded,
  failing or suspended, read from their Kubernetes resources
  ([ADR 0016](docs/adr/0016-platform-gitops-and-security-tools.md)).
- Toolset `platform`: `diagnose_certificate` (cert-manager chain from
  Certificate to ACME Challenge, expiry and renewal), `diagnose_route`
  (Ingress and Gateway API HTTPRoute to backends and TLS) and
  `network_policies` (what applies to a pod, and whether pod A may connect
  to pod B).
- `security_findings` (toolset `security`): risky pod settings grouped by
  rule and workload, most severe first.
- The ClusterRole and the Helm chart grant read access to the CRD groups of
  Argo CD, Flux, cert-manager and Gateway API.

### Changed

- `check_access` lists core resources before those of API groups.

- Tempo backend (`--tempo-url` or `backends.tempo`) with `find_traces` (the
  slowest or failing traces of a service, by name or TraceQL) and
  `get_trace` (failing spans deepest first with exceptions, critical path,
  self time per service, compact span tree with repeated calls collapsed).
  Under a namespace scope both need to be enabled by name
  ([ADR 0015](docs/adr/0015-traces-and-investigate.md)).
- `investigate`: correlates the diagnosis, alerts, usage, error log patterns
  and failing traces of one workload, with a timeline of rollouts, warning
  events, first errors and alerts, and lists what could not be checked.

- `log_patterns`: the logs of all pods of a workload grouped into patterns
  with counts, pods and first and last occurrence, errors first, including
  previous instances of restarted containers. Reads through the Kubernetes
  API; no backend needed. JSON, logfmt and klog lines are understood.
- Loki backend (`--loki-url` or `backends.loki`) and `search_logs`: LogQL
  with patterns by default, raw lines or summarised metric queries on
  request. Under a namespace scope every stream selector must name a
  namespace in the scope ([ADR 0014](docs/adr/0014-logs.md)).

- Metrics: a Prometheus-compatible backend (Prometheus, Thanos, Mimir,
  VictoriaMetrics) configured with `--prometheus-url` or `backends.prometheus`
  (bearer token file, CA file, headers, query budget). Every request passes
  the backend guard ([ADR 0013](docs/adr/0013-metrics-backend.md)).
- `workload_metrics`: usage of a workload's containers (CPU, memory,
  throttling, restarts, network) summarised as now, average, p95, max and
  trend, compared with requests and limits.
- `list_alerts`: firing and pending alerts grouped by name and severity,
  linked to the affected objects, scope-aware.
- `query_metrics`: free PromQL with summarised range results. Only exposed
  under a namespace scope when enabled by name.
- `diagnose_workload` reports memory close to the limit, CPU throttling and
  restarts; `cluster_triage` reports firing alerts; `cluster_info` shows the
  backend or suggests in-cluster Prometheus Services.
- Helm chart: `config.backends`, `networkPolicy.egress.extraRules`,
  `extraVolumes` and `extraVolumeMounts`.

### Fixed

- Route host searches list HTTPRoutes and OpenShift Routes within the selected
  namespaces. Backend checks that fail due to missing permissions surface as findings.
- Docker builds exclude local credentials and test state from the build context.

- Redaction is idempotent: redacting text twice no longer turns
  `password=[REDACTED]` into `password=[REDACTED]]`.

- The release workflow signs the Helm chart again: the signing step lacked
  registry credentials, so the 0.2.0 chart was published unsigned.

## [0.2.0] - 2026-12-20

Security foundation and configurable toolsets: a guard fuzzed in CI,
`cluster_triage` and `get_rollout_history`, a configuration file with
toolsets, a Helm chart with secure defaults, signed releases with SBOMs and
provenance, and the guard and query budgets for the coming observability
backends.

### Added

- Configuration file (`--config`, YAML, `kubewitness.io/v1alpha1`) with every
  flag setting plus the tool selection; flags override it. Unknown keys,
  toolsets and tools are startup errors. Example in `deploy/config/`,
  reference in `docs/configuration.md`.
- Toolsets `core` and `diagnose`, selectable with `toolsets` / `--toolsets`;
  single tools with `--enable-tools` and `--disable-tools`. Tools that are not
  selected are not registered, and the server instructions only mention
  enabled tools. `cluster_info` lists them when the selection is restricted.
- `limits.maxLogLines` is now configurable (file only).
- Helm chart (`charts/kubewitness`) with secure defaults: least-privilege
  ClusterRole without Secrets (or RoleBindings per namespace), a generated
  bearer token kept across upgrades, a NetworkPolicy for ingress and egress,
  a pod compatible with Pod Security `restricted`, and the configuration as a
  ConfigMap with a restart on change. The chart refuses extra RBAC rules with
  write verbs, Secrets or wildcards.

- `cluster_triage`: first look at a cluster or namespace. Lists what is broken
  right now, most severe first: unhealthy pods grouped by workload with their
  cause, nodes that are not Ready or under pressure, workloads below their
  desired replicas, failed Jobs, Pending PVCs and the most frequent warning
  events of the last hour. Each problem names the call that investigates it.
  With a namespace scope it covers the allowed namespaces and skips nodes.
- `get_rollout_history`: revisions of a Deployment, StatefulSet or DaemonSet,
  newest first, with what changed in the pod template between them (images,
  commands, env var names, resources, probes, volumes, scheduling, labels and
  annotations). Env values are never shown, only which variables changed.

- `internal/backend`: read-only guard and query budgets for the coming
  metrics, logs and traces toolsets (ADR 0012). Per backend kind only query
  endpoints pass; admin, write, delete, snapshot, push and reload APIs are
  refused, as are other hosts, redirects and non-canonical paths. Budgets
  limit time range, points per series, result limits, timeout and
  concurrency, with errors that say how to narrow the query. Fuzzed in CI.
- The Helm chart is published with every release as a signed OCI artifact:
  `oci://ghcr.io/soufianay/charts/kubewitness`.

### Fixed

- `diagnose_workload` reported a crash-looping container as merely
  "restarted before" when it was queried in the moment it runs between two
  crashes. Recent, repeated failures are now reported as a crash loop.

### Security

- Releases are signed keylessly with Sigstore (cosign): the image by digest
  and `checksums.txt` as a bundle. Archives and image carry SLSA build
  provenance (GitHub attestations); every archive has an SPDX SBOM and the
  image an SBOM attestation. See "Verify a release" in the README.
- All GitHub Actions are pinned to commit SHAs and the Dockerfile base images
  to digests; Dependabot keeps both current.
- The read-only guard refuses non-canonical request paths such as
  `/api/v1//namespaces/x/secrets` or `.../pods/../secrets`, which it could
  have interpreted differently than the API server. Found by the new fuzz
  test of the guard, which also runs for 30 seconds in every CI run.

## [0.1.0] - 2026-12-19

First release: read-only Kubernetes investigation for AI agents over MCP,
with primitives for any resource type and diagnostic tools that explain a
broken workload, Service or node capacity in one call.

### Added

- MCP server over stdio and streamable HTTP (bearer token required off loopback).
- Read-only guard under every Kubernetes client: blocks mutations, Secrets,
  exec, attach, port-forward and proxy.
- Tools: `cluster_info`, `list_resources`, `get_resource`, `list_events`, `get_pod_logs`.
- Redaction of credentials and noise, output budget, namespace scope.
- JSON Lines audit log of every tool call.
- Least-privilege ClusterRole and ServiceAccount manifests.
- Deployment manifest for running kubewitness in the cluster over HTTP.
- Diagnostic tools that answer a question in one call:
  - `diagnose_workload`: findings with evidence for Deployments,
    StatefulSets, DaemonSets, ReplicaSets, Jobs, CronJobs and Pods (crash
    loops with last exit code, OOMKills, image pulls, scheduling, readiness
    probes, missing ConfigMaps/PVCs/StorageClasses/ServiceAccounts, Services
    without ready endpoints, node conditions, literal credentials in env).
  - `diagnose_service`: Service existence, selector, ready backends,
    EndpointSlices and target ports.
  - `node_capacity`: allocatable vs. requested resources per node, live
    usage from metrics-server, taints, unschedulable pods.
  - `check_access`: the identity's effective read permissions and blind spots.
- Reproducible kind-based e2e environment with pinned Kubernetes 1.35-1.37
  node images, a full profile with common platform add-ons, and an e2e CI
  matrix over all supported versions.

### Fixed

- `list_resources` showed `ready 0/0` for pods that have no container
  statuses yet (Pending); it now counts the containers in the spec.

[Unreleased]: https://github.com/SoufianAy/kubewitness/compare/v0.5.0...HEAD
[0.5.0]: https://github.com/SoufianAy/kubewitness/compare/v0.4.1...v0.5.0
[0.4.1]: https://github.com/SoufianAy/kubewitness/compare/v0.4.0...v0.4.1
[0.4.0]: https://github.com/SoufianAy/kubewitness/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/SoufianAy/kubewitness/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/SoufianAy/kubewitness/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/SoufianAy/kubewitness/releases/tag/v0.1.0
