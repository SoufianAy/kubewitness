# Roadmap

kubewitness lets AI agents investigate Kubernetes clusters, including
production and customer clusters, **without any way to change or break
them**. The roadmap extends what an agent can see and conclude, never what it
can do.

This document describes direction and order, not dates or promises.
Discussion happens in GitHub issues; decisions that change the security model
or public interfaces are recorded as ADRs in [`docs/adr`](adr/).

## Principles

Every feature on this roadmap must satisfy all of these. A feature that cannot
is redesigned or dropped.

1. **Nothing an agent does can harm the cluster or its backends.** Read-only
   is enforced below every client, regardless of the credentials' RBAC. For
   observability backends "harmless" also means *bounded*: an unbounded query
   can take down Prometheus as surely as a delete. Every backend call has
   enforced limits on time range, resolution, result size, concurrency and
   duration.
2. **No secrets leave kubewitness.** Secrets are never read. Credentials are
   redacted in every output path: manifests, logs, metric labels, trace
   attributes.
3. **Token efficiency is a feature.** Agents get summaries with evidence, not
   raw data: statistics and trends instead of series, clustered patterns
   instead of log lines, the critical path instead of every span. Raw data is
   available on request, within the output budget.
4. **Only what is useful is visible.** Tool definitions cost context on every
   request. Toolsets are opt-in or opt-out per deployment, and tools whose
   backend is not configured or not reachable are not exposed.
5. **Everything is accountable.** Every tool call, including every query sent
   to a backend, is written to the audit log.
6. **Deterministic tools, agent reasoning.** Tools collect and correlate
   facts; the agent draws conclusions. kubewitness makes no LLM calls
   ([ADR 0002](adr/0002-scope-mcp-only-investigation.md)).

## v0.1.0 — Foundation and first diagnostics (released)

- [x] stdio and streamable HTTP transports; bearer token required off loopback
- [x] read-only guard below every Kubernetes client; Secrets, exec, attach,
      port-forward and proxy blocked
- [x] redaction, output budget, namespace scope, audit log
- [x] primitives: `cluster_info`, `list_resources`, `get_resource`,
      `list_events`, `get_pod_logs`
- [x] diagnostics: `diagnose_workload`, `diagnose_service`, `node_capacity`,
      `check_access`
- [x] least-privilege ClusterRole and in-cluster deployment manifest
- [x] e2e tests on kind for every supported Kubernetes version
- [x] signed release with binaries and a multi-arch container image

## v0.2.0 — Security foundation and configurable toolsets (released)

Before kubewitness talks to anything besides the Kubernetes API, the
guarantees and the configuration model have to be in place.

- [x] **Configuration file and toolsets.** A YAML configuration (file or
      ConfigMap) selects toolsets (`core`, `diagnose`, `metrics`, `logs`,
      `traces`, `gitops`), enables or disables single tools and sets limits per
      toolset. Flags remain for simple setups. A CRD is only considered if
      multi-tenant profiles require it.
- [x] **Backend guard.** The read-only guard generalised to HTTP backends:
      an allowlist of read and query endpoints per backend type. Admin, write,
      delete and snapshot APIs stay unreachable even with admin credentials.
- [x] **Query budgets.** Enforced limits for every backend query (time range,
      step, series and line count, timeout, concurrency), reported to the agent
      instead of failing silently.
- [x] **`cluster_triage`.** "What is wrong in this cluster right now?" in one
      call: the most severe problems across all visible namespaces, ranked, with
      a pointer to the right diagnose tool for each.
- [x] **Helm chart** with secure defaults: read-only ClusterRole, required
      token, NetworkPolicy, Pod Security `restricted`, configuration via values.
- [x] **Threat model** in the docs: what kubewitness protects against, what it
      does not (for example, a hosted agent's provider sees the data kubewitness
      returns), and how to deploy for each trust level.
- [x] **Supply chain.** cosign-signed images, SBOM and build provenance for
      every release; GitHub Actions pinned to commit SHAs.
- [x] **Guard hardening.** Fuzz and property tests that no request path,
      encoding or subresource bypasses the guard.
- [x] `get_rollout_history`: ReplicaSet and ControllerRevision revisions with image and template diffs.

## v0.3.0 — Observability and platform diagnostics (released)

### Metrics

- [x] **Prometheus-compatible backends** (Prometheus, Thanos, Mimir,
      VictoriaMetrics): query API only, behind the backend guard and query
      budgets; discovery of in-cluster endpoints, bearer token and TLS support.
- [x] **`workload_metrics`.** CPU, memory, throttling, restarts and network for
      a workload without writing PromQL. Output: current, average, max and p95
      values, trend, and distance to requests and limits.
- [x] **`query_metrics`.** Free PromQL for advanced use, with the same limits
      and summarised output.
- [x] **`list_alerts`.** Firing and pending Prometheus alerts grouped by
      name and severity and linked to the affected workloads.
- [x] **Metric-aware diagnosis.** `diagnose_workload` and `cluster_triage` add
      findings such as "memory at 95 % of the limit" or "CPU throttled 70 % of
      the time" when a metrics backend is configured.

### Logs

- [x] **Log patterns without a backend.** Logs of all replicas of a workload
      clustered into patterns with counts and first and last occurrence, for
      example "`connection refused db:5432` x1240 in 3 pods since 14:02".
- [x] **Loki** (`search_logs`): LogQL behind query budgets; patterns and counts
      by default, raw lines on request.
- [x] **Elasticsearch and OpenSearch** as further log backends.

### Traces and correlation

- [x] **Tempo.**
- [x] **Jaeger** as a further trace backend (API v3).
- [x] **`find_traces`**: the slowest and failing traces of a service in a time
      window, as a short list.
- [x] **`get_trace`**: a trace reduced to its critical path, the span that
      fails and where the time goes.
- [x] **`investigate`**: correlation across signals, from an alert to the
      affected metrics, traces, log patterns and pods, in one result.

### GitOps, networking and security

- [x] **Argo CD and Flux**: sync status, health and drift, read from their
      Kubernetes resources only.
- [x] **cert-manager**: why a certificate is not issued or renewed.
- [x] **Networking**: Ingress and Gateway API routes, NetworkPolicies that
      affect a pod.
- [x] **Istio service mesh**: sidecar injection, mTLS, DestinationRules,
      VirtualServices, AuthorizationPolicies, Envoy response flags.
- [x] **Security findings**: privileged containers, missing limits, `:latest`
      images and pods running as root.

### OpenShift and managed clusters

- [x] **OpenShift**: Routes, DeploymentConfigs, SCC rejections, ImageStreams,
      ClusterOperators and ClusterVersion, projects.
- [x] **Managed clusters** (EKS, AKS, GKE): node pools, Karpenter, cluster
      autoscaler, cloud load balancers and volumes, workload identity.

## v0.4.0 — Cluster diagnostics, incident investigation and compatibility (released)

### Automatic tool selection

- [x] **Optional tool discovery at startup.** Use Kubernetes API discovery
      to omit tools for absent integrations such as Istio, cert-manager
      and Argo CD or Flux. Keep GitOps available if either provider is
      present. Treat incomplete or forbidden discovery as unknown and
      report the gap. Respect explicit tool selection and backend
      requirements. Discovery must never enable an excluded tool or
      connect to an unconfigured backend.

### Cluster diagnostics

- [x] **Rollout comparison.** Compare the current revision with the last
      known healthy one. Show changes to images, configuration references
      and resource limits alongside changes in error rates and latency.
- [x] **Node drain diagnosis.** Identify pods that could block a drain and
      explain disruption budgets, local storage and scheduling constraints
      without attempting an eviction.
- [x] **Storage diagnosis.** Trace a pod's volume claims through PVCs, PVs,
      StorageClasses and CSI events to locate binding, attachment or mount
      failures.
- [x] **DNS diagnosis.** Check pod DNS settings, Service names, endpoints
      and CoreDNS health to explain likely resolution failures.

### Incident investigation

- [x] **Incident timeline.** Put rollouts, Kubernetes events, metric changes,
      log patterns and failing traces in time order. Cite the source of each
      observation and flag gaps in the available history.
- [x] **Support bundle.** Export a bounded, redacted diagnostic report for
      review before sharing, with the time window and collection scope.
- [x] **Offline investigation.** Analyse a saved bundle without cluster
      credentials or network access. Distinguish missing data from findings
      that were checked and ruled out.

### Operations and compatibility

- [x] **Resource rightsizing.** Compare requests and limits with historical
      usage, including peaks and throttling. Flag insufficient history.
- [x] **RBAC diagnosis.** Explain denied operations using visible roles and
      bindings. Identify any permissions that could not be verified.
- [x] **Upgrade readiness.** Flag deprecated APIs and known upgrade blockers
      for a selected target version, with the affected workloads.
- [x] **OpenShift compatibility matrix.** Target 4.20, 4.21, 4.22 and 5.0.
      Report automated API fixture tests separately from integration tests
      on real OpenShift clusters for each version.

## v0.4.1 — Helm publication (released)

- [x] Fail the release on a failed push and verify the remote version tag
      against the pushed chart digest before signing.

## v0.5.0 — Reliable incident reports (released)

An operator investigating a rollout should be able to tell which observations
belong to the incident, what evidence is missing and what a colleague can
verify offline. Keep the existing tool list and read-only permissions.

### Evidence from a changing cluster

- [x] Reuse one workload pod list for diagnosis, log collection and usage
      within an investigation. Test the API call count with metrics enabled.
- [x] Select the earliest overlapping warning per object and reason regardless
      of API order. Exclude old log lines and flag missing trace details.
- [x] Distinguish replacement pods with the same name by UID where available.
      Test a StatefulSet restart with events for both generations.
- [x] Surface collection gaps before long evidence sections exhaust the output
      budget. Test denied event access and a backend timeout in one report.

### Offline handoff

- [x] Check the saved target and window before displaying a v1 support bundle.
      Keep untrusted JSON fields out of error messages.
- [x] Exercise collection and offline inspection end to end on kind. Include
      a truncated report and a missing backend. Verify inspection with no
      kubeconfig and no network.

### Compatibility and release checks

- [x] Compare the MCP tool catalog and required inputs against the previous
      release in CI. Flag removed tools, new required arguments and changes
      to read-only annotations for review.
- [x] Test Helm publication against delayed registry tag visibility. Keep
      retries bounded, fail on a digest mismatch and never sign an unverified tag.

## v0.6.0 — Placement, dependencies and resource planning (in development)

### Workload and service diagnostics

- [x] Estimate which nodes could fit a pending Pod and explain exclusions
      with evidence from the current cluster snapshot.
- [x] Trace potential impact from a Service to its backend workloads,
      related Services and incoming routes.
- [x] Detect configuration drift between live Pods and the current workload
      template without exposing configuration values.
- [x] Explain HPA failures, replica ceilings and resource utilization targets.
- [x] Compare quota rejections with current headroom and correlate failed
      exits, scaling operations and creation failures in the incident window.

### Early warnings and resource use

- [x] Surface expired and soon-to-expire cert-manager Certificates and
      overdue renewals during triage. Keep Secret contents out of scope.
- [x] Identify potentially oversized requests using per-replica history and
      highlight bound storage with no current Pod reference for review.

## Backlog without a target release

Prioritise these options using reports from operators on their own clusters.

### Additional integrations

- [ ] **Secret existence, never contents** (needs an ADR first). Many
      incidents are a Secret that is missing or misnamed. kubewitness would
      ask only for metadata (`PartialObjectMetadataList`: names, labels,
      annotations) and the guard would let exactly this form of Secret request
      pass and nothing else. A plain `list` is not an option: it returns every
      value. Diagnose tools could then say "Secret db referenced but not
      found" instead of "not checked".
- [ ] Linkerd and other meshes.
- [ ] Managed Prometheus authentication (AWS SigV4 for Amazon Managed
      Prometheus; Azure and Google through their query proxies).
- [ ] **Helm releases**: requires an ADR first, because Helm stores release data
      in Secrets.

### Longer-term options

- [ ] **Stable tool interface**: names, inputs and output shapes covered by a
      compatibility promise; breaking changes only in a new major version.
- [ ] **Per-user identity in HTTP mode** (OIDC or impersonation): every user
      sees only what their own RBAC allows, and the audit log names the person.
- [ ] **Multiple clusters** in one session, with the same guarantees per cluster.
- [ ] **`kubewitness-runner`**: a separate binary, typically a CronJob, that
      sends a fixed investigation prompt to an OpenAI-compatible endpoint (for
      example a self-hosted model), uses kubewitness over HTTP as its only tool
      set, and publishes the report (file, Slack, Teams, ticket).
- [ ] **Distribution**: listings in the MCP registry and the Docker MCP
      Catalog, documentation site.

## Not planned

- **Write access.** Changing the cluster is out of scope. If it is ever added,
  then only as a separate, explicitly enabled capability with its own ADR;
  the read-only guarantee of the default mode never weakens
  ([ADR 0004](adr/0004-read-only-and-rbac.md)).
- **A GUI or LLM calls inside the server.** The agent is the interface.
