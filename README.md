# kubewitness

**A read-only MCP server that lets AI agents investigate Kubernetes clusters safely.**

kubewitness gives Claude Code, Codex, Cursor and other MCP clients what they
need to analyse and troubleshoot a cluster: objects, events, logs, status.
It cannot change anything, cannot read Secrets, cannot exec into containers,
and records every call in an audit log.

> **Status: early development (v0.x).** Interfaces may change between minor versions.

## Why

Handing an agent `kubectl` and your admin kubeconfig works until it doesn't.
The agent can read every Secret, exec into production pods and change
workloads, and nobody can say afterwards what it looked at.

kubewitness takes a different approach:

- **Read-only by construction.** A guard under every Kubernetes client rejects
  mutating requests, Secrets, `exec`, `attach`, `port-forward` and `proxy`
  before they leave the process, however much your credentials allow.
- **RBAC stays the authority.** Use the shipped least-privilege ClusterRole.
  kubewitness tells the agent which identity it uses and what it cannot see.
- **Auditable.** One JSON line per tool call: who, which tool, which
  arguments, outcome. Useful for production and customer clusters.
- **Built for context windows.** Compact tables and YAML instead of raw API
  JSON, `managedFields` stripped, credentials redacted, output budgeted.
- **No GUI, no LLM of its own.** Your agent is the interface.

## Tools

| Tool | What it does |
|---|---|
| `cluster_info` | Cluster, context, Kubernetes version, identity, active limits. Start here. |
| `list_resources` | Any resource type incl. CRDs as a table with a status summary (phase, readiness, restarts, waiting reason, conditions). Selectors supported. |
| `get_resource` | One object as redacted YAML with spec and status. |
| `list_events` | Events, newest first, optionally for one object or only warnings. |
| `get_pod_logs` | Last lines of a container's logs, `previous=true` for crash loops. |
| `cluster_triage` | First look at a cluster or namespace: what is broken right now, most severe first. Unhealthy pods grouped by workload with their cause, nodes that are not Ready, workloads below their replicas, failed Jobs, Pending PVCs, top warning events, on OpenShift degraded ClusterOperators and failing updates, and the call to investigate each. |
| `diagnose_workload` | "Why is this not working?" for a Deployment, StatefulSet, DaemonSet, ReplicaSet, Job, CronJob, Pod or OpenShift DeploymentConfig in one call: rollout revisions, container states with waiting messages and last exit codes (OOMKilled, crash loops), scheduling failures, failing probes, node conditions, missing ConfigMaps/PVCs/StorageClasses/ServiceAccount, Services and their endpoints, credentials set as literal env values, OpenShift SCC rejections and missing ImageStream tags, recent events. Findings ordered by severity, then the evidence. |
| `diagnose_service` | "Why can nothing connect to this Service?": existence (with the list of existing Services), selector vs. pod labels, ready backends, EndpointSlices, target ports. Accepts `db`, `db:5432` or `db.shop.svc.cluster.local`. |
| `node_capacity` | Allocatable vs. requested CPU, memory and pods per node, what is free, live usage from metrics-server, taints, pressure conditions, and the pods that cannot be scheduled with what they request. |
| `log_patterns` | The logs of all pods of a workload grouped into patterns (numbers, IDs, IPs masked) with counts, pods, first and last occurrence; errors first, previous instances of restarted containers included. No log backend needed. |
| `investigate` | One call that correlates every configured signal for a workload: the diagnosis, alerts, usage, error log patterns and failing traces, with a timeline of rollouts, events, first errors and alerts. |
| `get_rollout_history` | Revisions of a Deployment, StatefulSet or DaemonSet, newest first, with what changed between them: images, env var names, resources, probes, volumes, scheduling. Env values are never shown. |
| `check_access` | What the identity may read in a namespace and which features that covers, so agents know their blind spots; warns when RBAC grants more than kubewitness needs, e.g. Secrets. |
| `workload_metrics` | CPU, memory, CPU throttling, restarts and network of a workload's containers from Prometheus, without writing PromQL: now, average, p95, max and trend, compared with requests and limits, plus findings like "memory at 94% of the limit". |
| `list_alerts` | Firing (or pending) Prometheus alerts grouped by name and severity, with the affected namespaces, workloads, pods and nodes. |
| `query_metrics` | Free PromQL, instant or range; range results are summarised per series instead of returning raw samples. |
| `search_logs` | Logs from Loki (LogQL) or Elasticsearch/OpenSearch (filters plus Lucene), also for pods that no longer exist: patterns by default, raw lines on request, summarised metric queries with Loki. |
| `find_traces` | The slowest or failing traces of a service in Tempo or Jaeger, by service name (or TraceQL with Tempo). |
| `get_trace` | One trace reduced to its failing spans (deepest first), the critical path, time per service and a compact span tree. |
| `gitops_status` | Argo CD Applications and Flux Kustomizations, HelmReleases and sources that are out of sync, degraded, failing or suspended, with the controller's message, revisions and the unhealthy resources. |
| `diagnose_certificate` | Why a cert-manager Certificate is not issued or renewed: Certificate, Issuer, CertificateRequest, ACME Order and Challenges, with expiry and renewal. Without a name, all Certificates that are not ready or expire soon. |
| `diagnose_route` | Why a host or path is not reachable from outside: Ingress, Gateway API HTTPRoute or OpenShift Route (router admission, HostAlreadyClaimed), class or Gateway, route conditions, backend Services with port and ready endpoints, TLS Certificate. Host searches respect the namespace scope and report incomplete backend checks. |
| `network_policies` | The NetworkPolicies that select a pod and what they allow, in plain words; with `fromPod` whether pod A may connect to pod B and which policy decides. Warns when egress blocks DNS. |
| `diagnose_mesh` | Istio: whether a Service's pods are in the mesh, the effective mTLS mode and clients without a sidecar, DestinationRule subsets without pods, VirtualService routes to missing subsets or Gateways, AuthorizationPolicies that deny; with Prometheus the response codes and Envoy flags (503 NR, UH, UF). |
| `security_findings` | Risky pod settings grouped by rule: privileged containers, host namespaces and paths, dangerous capabilities, root, missing limits, `:latest` images, namespaces without Pod Security admission. Reported, never fixed. |

The metric tools need a Prometheus-compatible backend (`--prometheus-url` or
`backends.prometheus`), `search_logs` needs Loki (`--loki-url`) or
Elasticsearch/OpenSearch (`--elasticsearch-url`), the trace tools need Tempo
(`--tempo-url`) or Jaeger (`--jaeger-url`). With Prometheus, `diagnose_workload` and `cluster_triage`
also report resource pressure and firing alerts.

The primitives work for every resource type including CRDs; the `diagnose_*`
tools answer a question deterministically and leave the reasoning to the agent.

## Install

- **Binary**: download the archive for your platform (Linux, macOS, Windows;
  amd64 and arm64) from the [releases](https://github.com/SoufianAy/kubewitness/releases)
  and check it against `checksums.txt`.
- **Container image**: `ghcr.io/soufianay/kubewitness:0.3.0` (linux/amd64,
  linux/arm64, distroless, non-root). See [Run in the cluster](#run-in-the-cluster).
- **From source**:

  ```bash
  go install github.com/SoufianAy/kubewitness/cmd/kubewitness@latest
  ```

### Verify a release

From v0.2.0 on, every release is signed without long-lived keys (Sigstore,
with the identity of the release workflow) and carries build provenance and
SBOMs:

```bash
# Archives: provenance via GitHub, or the cosign signature of checksums.txt
gh attestation verify kubewitness_<version>_linux_amd64.tar.gz --repo SoufianAy/kubewitness
cosign verify-blob checksums.txt --bundle checksums.txt.sigstore.json \
  --certificate-identity-regexp '^https://github.com/SoufianAy/kubewitness/\.github/workflows/release\.yml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
sha256sum --check --ignore-missing checksums.txt

# Image
cosign verify ghcr.io/soufianay/kubewitness:<version> \
  --certificate-identity-regexp '^https://github.com/SoufianAy/kubewitness/\.github/workflows/release\.yml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
gh attestation verify oci://ghcr.io/soufianay/kubewitness:<version> --repo SoufianAy/kubewitness
```

Each archive has an SPDX SBOM next to it (`*.sbom.json`); the image carries
an SBOM and provenance attestation in the registry.

## Compatibility

Tested end to end on every pull request against these Kubernetes versions
([ADR 0010](docs/adr/0010-test-environment-and-compatibility.md)):

| Kubernetes | Status |
|---|---|
| 1.37 | supported |
| 1.36 | supported |
| 1.35 | supported |

A weekly run adds metrics-server, cert-manager, Argo CD and
kube-prometheus-stack to cover CRD-heavy clusters.

## Use with an agent

kubewitness uses your kubeconfig. Use a dedicated read-only identity rather
than your admin context (see [RBAC](#rbac)).

**Claude Code**

```bash
claude mcp add kubewitness -- kubewitness --context staging
```

**Codex** (`~/.codex/config.toml`)

```toml
[mcp_servers.kubewitness]
command = "kubewitness"
args = ["--context", "staging", "--audit-log", "/home/you/.local/state/kubewitness/audit.jsonl"]
```

**Any MCP client (JSON config)**

```json
{
  "mcpServers": {
    "kubewitness": {
      "command": "kubewitness",
      "args": ["--context", "staging", "--namespaces", "app-*"]
    }
  }
}
```

Then ask, for example: *"The checkout deployment in namespace shop keeps
restarting. Find out why."*

## Configuration

Flags or a YAML file (`--config`, flags override it); see
[docs/configuration.md](docs/configuration.md) for the file format, the
toolsets and running with a ConfigMap. The most common flags:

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

## Run in the cluster

For agents that are not on your machine, run kubewitness as a pod with its
own read-only ServiceAccount and reach it over streamable HTTP. The Helm
chart comes with secure defaults: least-privilege RBAC without Secrets, a
generated bearer token, a NetworkPolicy, and a pod that fits the Pod Security
Standard `restricted`.

```bash
helm install kubewitness oci://ghcr.io/soufianay/charts/kubewitness --version 0.3.0 \
  -n kubewitness --create-namespace \
  --set 'config.toolsets={diagnose}' --set 'config.tools.enable={cluster_info}'
```

From a checkout, use `charts/kubewitness` instead of the OCI reference.
Values are documented in [`charts/kubewitness/values.yaml`](charts/kubewitness/values.yaml);
`rbac.scope=namespaces` with `rbac.namespaces` limits the identity to some
namespaces, `networkPolicy.allowedFrom` admits your agent's namespace. The
install notes show how to read the token.

Without Helm, plain manifests work too:

```bash
kubectl apply -f deploy/rbac/
kubectl -n kubewitness create secret generic kubewitness-http-token \
  --from-literal=token="$(openssl rand -hex 32)"
kubectl apply -f deploy/kubernetes/kubewitness.yaml
```

The endpoint is `http://kubewitness.kubewitness.svc:8080/mcp`; clients send
`Authorization: Bearer <token>`. Put TLS in front of it before exposing it
outside the cluster.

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
