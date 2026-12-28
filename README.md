# kubewitness

**Read-only Kubernetes diagnostics for Model Context Protocol (MCP) clients.**

Ask your agent *“Why did checkout start returning 503s after the last rollout?”*
kubewitness can compare revisions, check whether the Service has ready
endpoints and correlate pod events with logs, metrics and traces. Start with
the Kubernetes API alone and add the backends you use.

[Local setup](#install) · [Helm deployment](#run-in-the-cluster) ·
[Choose tools](#configuration) · [Tool reference](#tools) ·
[Security](#security-model) · [Roadmap](docs/roadmap.md)

> **Early development (v0.x).** Interfaces may change between minor versions.

## Why

- **Read-only access.** A guard below the Kubernetes clients blocks workload
  changes, Secret reads, exec, attach, port forwarding and proxy requests.
  Kubernetes RBAC determines what the server can see.
- **Evidence that fits in context.** The server groups repeated errors,
  summarises time series and caps output. Choose which tools your agent sees.
- **Audit trail.** By default, each tool call produces a JSON audit record.
  Your MCP client supplies the model. The server makes no LLM calls.

## Install

- **Binary**: download the archive for your platform (Linux, macOS, Windows;
  amd64 and arm64) from the [releases](https://github.com/SoufianAy/kubewitness/releases)
  and check it against `checksums.txt`.
- **Container image**: `ghcr.io/soufianay/kubewitness:0.5.0` (linux/amd64,
  linux/arm64, distroless, non-root). See [Run in the cluster](#run-in-the-cluster).
- **From source**:

  ```bash
  go install github.com/SoufianAy/kubewitness/cmd/kubewitness@latest
  ```

<details>
<summary>Verify release signatures, checksums and provenance</summary>

From v0.2.0 on, every release is signed without long-lived keys (Sigstore,
with the identity of the release workflow) and carries build provenance and
SBOMs:

```bash
# Archives: provenance via GitHub, or the cosign signature of checksums.txt
gh attestation verify kubewitness_0.5.0_linux_amd64.tar.gz --repo SoufianAy/kubewitness
cosign verify-blob checksums.txt --bundle checksums.txt.sigstore.json \
  --certificate-identity-regexp '^https://github.com/SoufianAy/kubewitness/\.github/workflows/release\.yml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
sha256sum --check --ignore-missing checksums.txt

# Image
cosign verify ghcr.io/soufianay/kubewitness:0.5.0 \
  --certificate-identity-regexp '^https://github.com/SoufianAy/kubewitness/\.github/workflows/release\.yml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
gh attestation verify oci://ghcr.io/soufianay/kubewitness:0.5.0 --repo SoufianAy/kubewitness
```

Each archive has an SPDX SBOM next to it (`*.sbom.json`); the image carries
an SBOM and provenance attestation in the registry.

</details>

## Use with an agent

kubewitness uses your kubeconfig. Use a [dedicated read-only identity](#rbac).

Replace `staging` with your kubeconfig context. For example, with Claude Code:

```bash
claude mcp add kubewitness -- kubewitness --context staging --toolsets core,diagnose
```

For clients that use a JSON server configuration:

```json
{
  "mcpServers": {
    "kubewitness": {
      "command": "kubewitness",
      "args": ["--context", "staging", "--toolsets", "core,diagnose"]
    }
  }
}
```

Then ask, for example: *"The checkout deployment in namespace shop keeps
restarting. Find out why."*

## Run in the cluster

For a shared HTTP endpoint, save this as `values.yaml`. This profile exposes
**eight tools** for troubleshooting workloads, including `cluster_info`.
It works without an external observability stack.

```yaml
config:
  toolsets: [diagnose]
  tools:
    enable: [cluster_info]
```

```bash
helm upgrade --install kubewitness oci://ghcr.io/soufianay/charts/kubewitness \
  --version 0.5.0 --namespace kubewitness --create-namespace -f values.yaml
```

The chart creates a read-only ServiceAccount, a ConfigMap and a bearer token
in a Secret. Follow the install notes to retrieve the token. Connect your
MCP client to `http://kubewitness.kubewitness.svc:8080/mcp` with the header
`Authorization: Bearer <token>`. Terminate TLS before exposing it outside the cluster.

By default, the NetworkPolicy admits clients in the release namespace.
Use `networkPolicy.allowedFrom` for other namespaces. To restrict what the
server can read, set `rbac.scope: namespaces` and list `rbac.namespaces` in
the [chart values](charts/kubewitness/values.yaml).

## Configuration

**Which tools should the agent see?** Start with a short list. Only selected
tools appear in MCP `tools/list` and can be called. Check that list after
reconnecting your client. Pick one profile, save it as `values.yaml` and
run the [Helm command](#run-in-the-cluster) above.

| Helm profile | Tools | External backends |
|---|---:|---|
| [Workload diagnosis](#run-in-the-cluster) | 8 | None |
| [Kubernetes and networking](#kubernetes-and-networking) | 15 | None |
| [GitOps and observability](#gitops-and-observability) | 20 | Prometheus, Loki and Tempo |

### Kubernetes and networking

Keep the Kubernetes tools and add route and network policy checks. Skip
Istio and cert-manager even though both belong to the same `platform` group.

```yaml
config:
  toolsets: [core, diagnose, platform]
  tools:
    disable: [diagnose_mesh, diagnose_certificate]
```

### GitOps and observability

Use Argo CD or Flux alongside Prometheus, Loki and Tempo. GitOps reads
Kubernetes resources directly. Replace the example Service names, namespace
and ports with yours, including the backend pod ports in the egress rule.

```yaml
config:
  toolsets: [core, diagnose, gitops, metrics, logs, traces]
  backends:
    prometheus:
      url: http://prometheus.monitoring.svc:9090
    loki:
      url: http://loki.monitoring.svc:3100
    tempo:
      url: http://tempo.monitoring.svc:3200

networkPolicy:
  egress:
    extraRules:
      - to:
          - namespaceSelector:
              matchLabels:
                kubernetes.io/metadata.name: monitoring
        ports:
          - {port: 9090, protocol: TCP}
          - {port: 3100, protocol: TCP}
          - {port: 3200, protocol: TCP}
```

### How selection works

- Missing or empty `toolsets` selects **all available groups**. Without
  backend URLs, the default omits `metrics`, `logs` and `traces`. Explicitly
  requesting one without its backend fails at startup.
- `tools.enable` adds individual tools. `tools.disable` takes precedence.
  Starting with v0.4.0, [optional discovery](docs/configuration.md#automatic-tool-discovery)
  can hide Istio, cert-manager and GitOps tools when their APIs are absent.
- Hiding a tool only changes the MCP interface. For example, `log_patterns`
  can still read pod logs and `investigate` can use configured backends.
  Use RBAC and backend credentials to control data access.
- With a namespace scope, free PromQL and both trace tools require explicit
  opt-in. See [backend access and scope](docs/configuration.md#metrics-backend).

Helm renders `config` into a ConfigMap and rolls the pods when it changes.
For a [manually mounted ConfigMap](docs/configuration.md#in-a-cluster-configmap),
put the fields **inside** `config` at the top level of `kubewitness.yaml`
alongside `apiVersion`, `kind` and the server settings. Restart the pod after
editing. Locally, use `--config` or flags such as `--toolsets core,diagnose`.
Flags override the file.

<details>
<summary>Common command-line flags</summary>

| Flag | Default | Description |
|---|---|---|
| `--context` | current context | kubeconfig context; one process serves one cluster |
| `--kubeconfig` | default rules | `$KUBECONFIG`, `~/.kube/config`, then in-cluster |
| `--namespaces` | all | comma-separated globs, e.g. `app-*,monitoring`. Focuses the agent; **not** a security boundary |
| `--toolsets` | all | `core`, `diagnose`, `metrics`, `logs`, `traces`, `gitops`, `platform`, `security`; fewer tools mean fewer tokens and a smaller surface |
| `--prometheus-url` | | Prometheus-compatible query API; enables the metric tools. Token, CA and headers via the config file |
| `--loki-url` | | Loki query API; enables `search_logs` |
| `--elasticsearch-url` | | Elasticsearch or OpenSearch with container logs, instead of Loki; index and fields in the config file |
| `--tempo-url` | | Tempo query API; enables `find_traces` and `get_trace` |
| `--jaeger-url` | | Jaeger Query (API v3), instead of Tempo |
| `--enable-tools`, `--disable-tools` | | single tools on top of or removed from the toolsets, e.g. `--disable-tools get_pod_logs` |
| `--audit-log` | `-` (stderr) | file path, `-` or `off` |
| `--max-output-bytes` | `65536` | cap per tool result |
| `--transport` | `stdio` | `stdio` or `http` |
| `--listen` | `127.0.0.1:8080` | HTTP listen address (endpoint `/mcp`, health `/healthz`) |
| `--http-token-file` | | bearer token for HTTP; or `KUBEWITNESS_HTTP_TOKEN`. Required for non-loopback addresses |
| `--log-level` | `info` | `debug`, `info`, `warn`, `error` |

</details>

<details>
<summary>Deploy without Helm</summary>

The plain manifests use the default tool selection. To customise it,
[mount a ConfigMap](docs/configuration.md#in-a-cluster-configmap).

```bash
kubectl apply -f deploy/rbac/
kubectl -n kubewitness create secret generic kubewitness-http-token \
  --from-literal=token="$(openssl rand -hex 32)"
kubectl apply -f deploy/kubernetes/kubewitness.yaml
```

</details>

## Tools

| Toolset | When to use it | Tools |
|---|---|---:|
| `core` | Inspect resources, permissions, events and pod logs | 6 |
| `diagnose` | Triage failures, compare revisions and group log patterns | 7 |
| `metrics` | Check alerts and resource usage with Prometheus | 3 |
| `logs` | Search Loki, Elasticsearch or OpenSearch | 1 |
| `traces` | Find slow or failing requests in Tempo or Jaeger | 2 |
| `gitops` | Inspect Argo CD and Flux sync status | 1 |
| `platform` | Diagnose routes, NetworkPolicies, certificates and Istio | 4 |
| `security` | Identify risky pod and namespace settings | 1 |

The existing tools also cover [OpenShift](docs/configuration.md#openshift)
and [EKS, AKS and GKE](docs/configuration.md#eks-aks-and-gke).

<details>
<summary>Browse all 25 tools and what they diagnose</summary>

| Tool | What it does |
|---|---|
| `cluster_info` | Cluster, context, Kubernetes version, identity, active limits. Start here. |
| `list_resources` | Any resource type incl. CRDs as a table with a status summary (phase, readiness, restarts, waiting reason, conditions). Selectors supported. |
| `get_resource` | One object as redacted YAML with spec and status. |
| `list_events` | Events, newest first, optionally for one object or only warnings. |
| `get_pod_logs` | Last lines of a container's logs, `previous=true` for crash loops. |
| `cluster_triage` | First look at a cluster or namespace: what is broken right now, most severe first. Unhealthy pods grouped by workload with their cause, nodes that are not Ready, workloads below their replicas, HorizontalPodAutoscalers (HPAs) with failed scaling or demand above their maximum, failed Jobs, Pending PVCs, older bound claims without Pod references, cert-manager expiry and renewal warnings, top warning events, on OpenShift degraded ClusterOperators and failing updates, and the call to investigate each. |
| `diagnose_workload` | "Why is this not working?" for a Deployment, StatefulSet, DaemonSet, ReplicaSet, Job, CronJob, Pod or OpenShift DeploymentConfig in one call: rollout revisions, container states with waiting messages and last exit codes (OOMKilled, crash loops), scheduling failures and candidate nodes, Pod template drift, HPA replica counts, utilization targets and scaling limits, quota rejections with current headroom, failing probes, node conditions, missing ConfigMaps/PVCs/StorageClasses/ServiceAccount, volume binding and CSI attachments, Services and their endpoints, credentials set as literal env values, OpenShift SCC rejections and missing ImageStream tags, recent events. Findings ordered by severity, then the evidence. |
| `diagnose_service` | "Why can nothing connect to this Service?": existence (with the list of existing Services), selector vs. pod labels, ready backends, EndpointSlices, target ports. Shows backend workloads, potential clients, related Services and incoming routes in the namespace. Accepts `db`, `db:5432` or `db.shop.svc.cluster.local`. Optional `sourcePod` and `sourceNamespace` inspect resolver configuration. |
| `node_capacity` | Allocatable vs. requested CPU, memory and pods per node, what is free, live usage from metrics-server, taints, pressure conditions, and the pods that cannot be scheduled with what they request. Optional `checkDrain` assesses disruption budgets, local storage and rescheduling constraints for a named node. |
| `log_patterns` | The logs of all pods of a workload grouped into patterns (numbers, IDs, IPs masked) with counts, pods, first and last occurrence; errors first, previous instances of restarted containers included. No log backend needed. |
| `investigate` | One call that correlates every configured signal for a workload: the diagnosis, alerts, usage, error log patterns and failing traces, with a UTC timeline of revisions, last HPA scale operations, previous container failures, events, metric trends, log patterns and failing traces. |
| `get_rollout_history` | Revisions of a Deployment, StatefulSet or DaemonSet, newest first, with what changed between them: images, env var names, resources, probes, volumes, scheduling. Env values are never shown. |
| `check_access` | What the identity may read in a namespace and which features that covers, so agents know their blind spots; warns when RBAC grants more than kubewitness needs, e.g. Secrets. Pass `operation` to explain a specific namespaced permission with readable bindings. |
| `workload_metrics` | CPU, memory, CPU throttling, restarts and network of a workload's containers from Prometheus, without writing PromQL: now, average, p95, max and trend, compared with requests and limits with a sampling-coverage check. For windows of at least 24h, flags potentially oversized requests across stable replicas. |
| `list_alerts` | Firing (or pending) Prometheus alerts grouped by name and severity, with the affected namespaces, workloads, pods and nodes. |
| `query_metrics` | Free PromQL, instant or range; range results are summarised per series instead of returning raw samples. |
| `search_logs` | Logs from Loki (LogQL) or Elasticsearch/OpenSearch (filters plus Lucene), also for pods that no longer exist: patterns by default, raw lines on request, summarised metric queries with Loki. |
| `find_traces` | The slowest or failing traces of a service in Tempo or Jaeger, by service name (or TraceQL with Tempo). |
| `get_trace` | One trace reduced to its failing spans (deepest first), the critical path, time per service and a compact span tree. |
| `gitops_status` | Argo CD Applications and Flux Kustomizations, HelmReleases and sources that are out of sync, degraded, failing or suspended, with the controller's message, revisions and the unhealthy resources. |
| `diagnose_certificate` | Why a cert-manager Certificate is not issued or renewed: Certificate, Issuer, CertificateRequest, ACME Order and Challenges, with expiry and renewal. Without a name, lists readiness problems, missing expiry dates, expiry within 14 days and overdue renewals. |
| `diagnose_route` | Why a host or path is not reachable from outside: Ingress, Gateway API HTTPRoute or OpenShift Route (router admission, HostAlreadyClaimed), class or Gateway, route conditions, backend Services with port and ready endpoints, TLS Certificate. Host searches respect the namespace scope and report incomplete backend checks. |
| `network_policies` | The NetworkPolicies that select a pod and what they allow, in plain words; with `fromPod` whether pod A may connect to pod B and which policy decides. Warns when egress blocks DNS. |
| `diagnose_mesh` | Istio: whether a Service's pods are in the mesh, the effective mTLS mode and clients without a sidecar, DestinationRule subsets without pods, VirtualService routes to missing subsets or Gateways, AuthorizationPolicies that deny; with Prometheus the response codes and Envoy flags (503 NR, UH, UF). |
| `security_findings` | Risky pod settings grouped by rule: privileged containers, host namespaces and paths, dangerous capabilities, root, missing limits, `:latest` images, namespaces without Pod Security admission. Reported, never fixed. |

</details>

### Why did a workload stop scaling?

Ask your agent to run `cluster_triage` for the namespace, then
`diagnose_workload` for the affected Deployment. For example, a Deployment
can have all five replicas ready while its HPA reports `TooManyReplicas`.
Check the utilization and configured maximum. If a controller reports
`FailedCreate` with an exceeded quota, the report compares the rejected
request with the current quota, which may have changed since the event.

Use `investigate` with `since: "30m"` to line up the last scale operation,
rollouts and previous failed container exits. The timeline only dates
observations that Kubernetes retained.

### What would an outage affect?

Ask for `diagnose_service` with `namespace: "shop"`, `name: "payments"`.
Follow the links to the backend workloads, other Services selecting the
same Pods and Ingress or OpenShift routes. A client inferred from a literal
connection setting is a lead. Confirm traffic with metrics or traces.

Run `diagnose_workload` on a backend to compare live Pods with the current
template. During a rollout, a different image can be expected. For a Pending
Pod, check the candidate nodes and reasons for exclusion. The estimate uses
a read-only snapshot and covers only part of the scheduler's rules.

### Where could I reduce resource requests?

Ask for `workload_metrics` with `kind: "Deployment"`, `namespace: "shop"`,
`name: "payments"` and `range: "7d"`. With enough Prometheus history, the
report compares the busiest replica with its requests and quantifies the
gap across all replicas. Check burst traffic, startup peaks and HPA targets
before changing requests. `cluster_triage` also flags bound claims at least
seven days old with no current Pod reference. Verify ownership and retention
requirements before reclaiming storage.

See [diagnostic coverage](docs/testing.md#placement-impact-and-early-warnings)
for thresholds, skipped checks and test cases.

## Save an investigation for offline review

Use the same configuration as your MCP server with `investigate` enabled.
This example captures the last hour for one deployment.

```bash
umask 077
kubewitness bundle collect Deployment shop checkout 1h --config kubewitness.yaml > checkout.json
kubewitness bundle inspect < checkout.json
```

Only collection needs cluster access. Review the report for operational
details before sharing it. Check **Not checked** and any truncation notice
before drawing conclusions. See [support bundles](docs/configuration.md#support-bundles).

## Compatibility

Tested end to end on every pull request against these Kubernetes versions
([ADR 0010](docs/adr/0010-test-environment-and-compatibility.md)):

| Kubernetes | Status |
|---|---|
| 1.37 | supported |
| 1.36 | supported |
| 1.35 | supported |

The OpenShift API fixture matrix covers 4.20, 4.21, 4.22 and 5.0.
The [testing guide](docs/testing.md#openshift-api-compatibility) describes
the separate real-cluster integration tests.

A weekly run adds metrics-server, cert-manager, Argo CD and
kube-prometheus-stack to cover CRD-heavy clusters.

## RBAC

[`deploy/rbac/clusterrole.yaml`](deploy/rbac/clusterrole.yaml) grants
`get`/`list`/`watch` on the resources kubewitness reads, without Secrets and
without `exec`/`attach`/`portforward`/`proxy`.
[`deploy/rbac/serviceaccount.yaml`](deploy/rbac/serviceaccount.yaml) binds it
to a ServiceAccount. For local use, create a short-lived token for it:

```bash
kubectl apply -f deploy/rbac/
kubectl -n kubewitness create token kubewitness --duration=8h
```

and put that token into a separate kubeconfig context.

## Security model

The [threat model](docs/threat-model.md) lists what kubewitness protects
against, what it does not, and how to deploy it for each trust level. Read
also [ADR 0004](docs/adr/0004-read-only-and-rbac.md) and
[ADR 0005](docs/adr/0005-redaction-and-output-budget.md). In short: RBAC is
authoritative, the read-only guard is defense in depth, redaction is best
effort. Logs, annotations and ConfigMaps are attacker-controllable text, so
treat what the agent reads as untrusted. Report vulnerabilities as described
in [SECURITY.md](SECURITY.md).

## Documentation

- [Architecture](docs/architecture.md)
- [Configuration](docs/configuration.md)
- [Threat model](docs/threat-model.md)
- [Architecture decision records](docs/adr/)
- [Testing and the e2e environment](docs/testing.md)
- [Roadmap](docs/roadmap.md)
- [Contributing](CONTRIBUTING.md)

## License

[Apache License 2.0](LICENSE)
