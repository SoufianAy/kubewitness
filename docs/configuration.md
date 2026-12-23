# Configuration

kubewitness reads its settings from three layers, each overriding the one
before:

1. built-in defaults,
2. a configuration file given with `--config` (YAML),
3. flags given on the command line.

A flag that is not given does not touch the value from the file. Everything
is validated at startup: unknown keys, toolsets or tool names stop kubewitness
with an error instead of being ignored, so a typo can never expose or hide a
tool unnoticed.

## File format

A complete example with all defaults is in
[`deploy/config/kubewitness.yaml`](../deploy/config/kubewitness.yaml).

```yaml
apiVersion: kubewitness.io/v1alpha1
kind: Config

kubernetes:
  kubeconfig: ""        # default: $KUBECONFIG, ~/.kube/config, then in-cluster
  context: ""           # default: current context
  qps: 20
  burst: 40

scope:
  namespaces: [app-*, monitoring]   # globs; focuses agents, not a security boundary

limits:
  maxOutputBytes: 65536   # per tool result, at least 1024
  maxLogLines: 2000       # upper bound for get_pod_logs

toolsets: [core, diagnose]   # empty or missing: all available toolsets
autoDiscovery: false        # filter integration tools at startup

tools:
  enable: []     # single tools on top of the toolsets
  disable: []    # tools to hide; wins over toolsets and enable

audit:
  log: "-"       # file path, "-" for stderr, or "off"

server:
  transport: stdio          # stdio or http
  listen: 127.0.0.1:8080
  httpTokenFile: ""         # or KUBEWITNESS_HTTP_TOKEN

backends:
  prometheus:                # optional; enables the metrics toolset
    url: ""                  # e.g. http://kube-prometheus-stack-prometheus.monitoring.svc:9090
    bearerTokenFile: ""      # read on every request, so rotated tokens work
    caFile: ""               # PEM, in addition to the system roots
    headers: {}              # e.g. {X-Scope-OrgID: team-a} for Mimir
    budget:
      maxRange: 168h         # longest time range of one query
      maxPoints: 1000        # samples per series (range / step)
      maxSeries: 500         # series a query may return
      timeout: 30s
      maxConcurrent: 4
  loki:                      # optional; enables the logs toolset
    url: ""                  # e.g. http://loki-gateway.monitoring.svc
    bearerTokenFile: ""
    caFile: ""
    headers: {}              # e.g. {X-Scope-OrgID: team-a}
    namespaceLabel: namespace   # stream labels your collector sets
    podLabel: pod
    containerLabel: container
    budget:
      maxRange: 168h
      maxLines: 1000         # lines per query
      timeout: 30s
      maxConcurrent: 4
  elasticsearch:             # optional, instead of loki: Elasticsearch or OpenSearch
    url: ""                  # e.g. https://logs-es-http.logging.svc:9200
    tokenFile: ""            # read on every request
    authScheme: Bearer       # Bearer, ApiKey, or Basic (tokenFile holds user:password)
    caFile: ""
    headers: {}
    index: logs-*            # index pattern, data stream or alias; comma-separated
    fields:                  # Elastic Common Schema by default
      timestamp: "@timestamp"
      message: message
      namespace: kubernetes.namespace
      pod: kubernetes.pod.name
      container: kubernetes.container.name
    budget:
      maxRange: 168h
      maxLines: 1000
      timeout: 30s
      maxConcurrent: 4
  tempo:                     # optional; enables the traces toolset
    url: ""                  # e.g. http://tempo.monitoring.svc:3200
    bearerTokenFile: ""
    caFile: ""
    headers: {}              # e.g. {X-Scope-OrgID: team-a}
    budget:
      maxRange: 168h
      maxTraces: 50          # traces per search
      timeout: 30s
      maxConcurrent: 4
  jaeger:                    # optional, instead of tempo; same settings
    url: ""                  # Jaeger Query, e.g. http://jaeger-query.tracing.svc:16686

logLevel: info
```

`apiVersion` and `kind` are required, so the format can evolve without
guessing what a file means.

## Toolsets

| Toolset | Tools |
|---|---|
| `core` | `cluster_info`, `check_access`, `list_resources`, `get_resource`, `list_events`, `get_pod_logs` |
| `diagnose` | `cluster_triage`, `diagnose_workload`, `diagnose_service`, `node_capacity`, `get_rollout_history`, `log_patterns`, `investigate` |
| `metrics` | `list_alerts`, `workload_metrics`, `query_metrics` (needs `backends.prometheus`) |
| `logs` | `search_logs` (needs `backends.loki` or `backends.elasticsearch`) |
| `traces` | `find_traces`, `get_trace` (needs `backends.tempo` or `backends.jaeger`) |
| `gitops` | `gitops_status` (Argo CD and Flux, read from their resources) |
| `platform` | `diagnose_certificate`, `diagnose_route`, `network_policies`, `diagnose_mesh` |
| `security` | `security_findings` |

For `diagnose_route`, a host lookup lists Ingresses, HTTPRoutes and OpenShift
Routes in each selected namespace. If a backend cannot be verified, the
report flags the failed check even when the router has admitted the route.

A toolset whose backend is not configured is left out of the default
selection; naming it, or one of its tools, is an error that says which
setting is missing. The `gitops` and `platform` tools need read access to
the CRD groups of Argo CD, Flux, cert-manager, Gateway API, Istio and OpenShift, which the
shipped ClusterRole and the Helm chart grant; without an add-on installed
the tool says so ([ADR 0016](adr/0016-platform-gitops-and-security-tools.md),
[ADR 0018](adr/0018-service-mesh.md)).

### Automatic tool discovery

Set `autoDiscovery: true` in the configuration file or
`config.autoDiscovery: true` in Helm values. kubewitness reads the
Kubernetes API group list once at startup and hides:

- `diagnose_mesh` if neither Istio networking nor security APIs are served.
- `diagnose_certificate` if the cert-manager API is absent.
- `gitops_status` if neither Argo CD nor the supported Flux groups are served.

A served API group is enough to keep its tool available. Discovery does not
verify controller health or the identity's permission to read individual
objects. If the group list is unavailable, or filtering would leave the
server with no tools, kubewitness logs a warning and keeps the configured
selection. `tools.enable` can keep an individual tool visible, and
`tools.disable` still takes precedence. Observability tools continue to
require configured backend URLs. Restart the pod or local process to
refresh discovery after installing or removing an integration.

### OpenShift

The tools detect OpenShift through API discovery; there is nothing to
enable ([ADR 0019](adr/0019-openshift.md)). For Prometheus use the Thanos
Querier with a token of a ServiceAccount bound to `cluster-monitoring-view`:

```yaml
backends:
  prometheus:
    url: https://thanos-querier.openshift-monitoring.svc:9091
    bearerTokenFile: /var/run/secrets/kubernetes.io/serviceaccount/token
    caFile: /var/run/secrets/kubernetes.io/serviceaccount/service-ca.crt
```

Users who may only see their own projects get `cluster_triage` across
those projects.

### EKS, AKS and GKE

The tools recognise managed clusters from node labels and provider IDs;
there is nothing to enable. The shipped ClusterRole can read Karpenter
NodePools and NodeClaims; cluster-autoscaler's status is read from the
ConfigMap `kube-system/cluster-autoscaler-status` where it exists.

**Authentication.** kubeconfigs of managed clusters usually call an exec
plugin (`aws eks get-token`, `kubelogin`, `gke-gcloud-auth-plugin`). The
kubewitness binary runs these plugins like kubectl does, so they must be on
the `PATH` of the MCP client. The container image contains no cloud CLIs:
in a cluster kubewitness uses its ServiceAccount; outside, give the
container a kubeconfig with a ServiceAccount token instead of an exec
plugin.

## Metrics backend

kubewitness talks to the query API of Prometheus or a compatible system
(Thanos Query, Mimir, VictoriaMetrics). It only sends queries: every request
passes the backend guard, which allows the query, alert and build-info
endpoints and nothing else, and checks the query budget before the request
leaves the process ([ADR 0012](adr/0012-backend-guard-and-query-budgets.md),
[ADR 0013](adr/0013-metrics-backend.md)).

With a backend configured:

- `workload_metrics`, `query_metrics` and `list_alerts` are available,
- `diagnose_workload` adds usage over the last hour and findings such as
  "memory at 94% of the limit" or "CPU throttled in 70% of periods",
- `cluster_triage` adds firing alerts,
- `cluster_info` shows the backend's version and budget.

Without one, `cluster_info` suggests in-cluster Services that look like a
Prometheus query API; kubewitness never connects to one on its own.

**Namespace scope.** Prometheus does not know Kubernetes RBAC: everything
the backend stores is readable through it. `workload_metrics` and
`list_alerts` honour `scope.namespaces`. Free PromQL cannot, so when a scope
is set `query_metrics` is only exposed if it is named in `tools.enable`. For
real isolation point kubewitness at a tenant-scoped endpoint, such as
[prom-label-proxy](https://github.com/prometheus-community/prom-label-proxy)
or a Mimir tenant.

Why select tools at all:

- **Tokens.** Every exposed tool costs context for its description in every
  session. A diagnosis-only agent does not need the primitives.
- **Surface.** A tool that is not registered cannot be called, whatever the
  agent is told. For example, disable `get_pod_logs` when log contents are
  more sensitive than object metadata in your environment.
- **Focus.** Server instructions only mention enabled tools, so agents are
  never pointed to a tool that does not exist. `cluster_info` lists the
  enabled tools when the configuration restricts them.

Diagnose findings may still suggest a disabled tool as the next step (for
example "read the crash with get_pod_logs"); the agent then tells the user
instead of calling it.

## Log backend

`log_patterns` needs no backend: it reads the logs of a workload's pods
through the Kubernetes API, like `kubectl logs`. A Loki backend adds
`search_logs`, which also finds logs of pods that no longer exist and covers
longer windows. Every request passes the backend guard; the query budget caps
the time range and the lines per query
([ADR 0014](adr/0014-logs.md)).

`namespaceLabel`, `podLabel` and `containerLabel` name the stream labels your
collector sets (Alloy and Promtail default to `namespace`, `pod` and
`container`; the OpenTelemetry Collector often uses `k8s_namespace_name`).

**Namespace scope.** With `scope.namespaces` set, every stream selector of a
query must contain `<namespaceLabel>="<namespace>"` with a namespace inside
the scope; other queries are refused before they reach Loki.

### Elasticsearch and OpenSearch

Instead of Loki, `backends.elasticsearch` points `search_logs` and
`investigate` at Elasticsearch or OpenSearch. `search_logs` then takes
namespace, pod (a name, or a prefix such as `checkout-*`), container,
`contains` and an optional Lucene query string (`timeout AND NOT healthz`).
kubewitness only calls `_search` on the configured index pattern; scripts,
aggregations and scroll are refused by the backend guard
([ADR 0017](adr/0017-jaeger-and-elasticsearch.md)).

Field names depend on the collector:

| Collector | `namespace` | `pod` | `container` | `message` |
|---|---|---|---|---|
| Elastic Agent, Filebeat 8 (ECS, the default) | `kubernetes.namespace` | `kubernetes.pod.name` | `kubernetes.container.name` | `message` |
| Fluent Bit (`kubernetes` filter) | `kubernetes.namespace_name` | `kubernetes.pod_name` | `kubernetes.container_name` | `log` |

Filters need keyword fields. When an index has no template and the fields
are mapped dynamically as text, use the `.keyword` sub-fields, for example
`kubernetes.pod.name.keyword`. The user needs the `read` privilege on the
index; without the `monitor` cluster privilege `cluster_info` shows no
version. Under a namespace scope a namespace is required, and it is always
applied as a filter outside the query string.

## Trace backend

A Tempo or Jaeger backend adds `find_traces` (the slowest or failing traces of a
service, by service name or TraceQL) and `get_trace` (one trace reduced to
its failing spans, critical path and time per service). Both go through the
backend guard; the budget caps the time range and the traces per search
([ADR 0015](adr/0015-traces-and-investigate.md)).

**Namespace scope.** Traces carry no reliable namespace, so under a scope
both trace tools are only exposed when named in `tools.enable`, like
`query_metrics`.

**Jaeger** (`backends.jaeger`, instead of Tempo) is read through the Query
service's API v3, available since Jaeger 1.35 and the only API of Jaeger v2.
Jaeger has no query language: `find_traces` takes a service with
`operation`, `errorsOnly` and `minDuration`.

## investigate

`investigate` (toolset `diagnose`) combines workload findings with a UTC
timeline for the requested window. It dates retained controller revisions,
warning events, active alerts, notable metric trends, log patterns and the
first matching failing trace. The metric timestamp is the last sample used
to observe the trend. Each observation identifies its source, and missing
backends or unavailable evidence are reported under **Not checked**.
Historical events, revisions and backend data depend on their respective
retention settings.

## Operations checks

- Pass `checkDrain: true` and a node name to `node_capacity` for a read-only
  assessment of disruption budgets, local volumes and alternative nodes.
- Pass `operation` to `check_access` with a verb, plural resource and optional
  API group, subresource and name. The authorizer checks the current
  identity. Binding evidence depends on the RBAC objects it can read.
- Pass `baselineRevision` to `get_rollout_history` to compare against a
  known-good revision, or `compare: true` to use an older fully ready
  ReplicaSet when available. Istio 5xx and latency comparisons use bounded
  workload-wide windows around revision creation when Prometheus has data.
- Pass `upgradeTarget`, for example `1.37`, to `cluster_info` for the
  readiness report. It checks observed deprecations, recorded manifest
  versions and kubelet skew against Kubernetes guidance.
  See the [API migration guide](https://kubernetes.io/docs/reference/using-api/deprecation-guide/)
  and [version skew policy](https://kubernetes.io/releases/version-skew-policy/).

## Support bundles

Collect an investigation for one workload using your usual tool selection,
namespace scope and backend configuration. The example uses a one-hour
window and writes the JSON file with user-only permissions.

```bash
umask 077
kubewitness bundle collect Deployment shop checkout 1h --config kubewitness.yaml > checkout-support.json
kubewitness bundle inspect < checkout-support.json
```

`collect` requires the `investigate` tool. It records the target, UTC time
window and bounded text report. No kubeconfig, backend configuration or
raw Kubernetes objects are included. Redaction is best effort. Review the
report before sharing it because it can include operational details such as
resource names, error messages and trace IDs.

`inspect` can run on a machine without cluster credentials or networking.
It checks the target fields and verifies that the timestamps span the
requested window (1 minute to 168 hours). These checks cannot authenticate
the file. It shows the saved findings, timeline and collection gaps. An empty
section only covers the available evidence from the original collection.
If the report was truncated, recollect with a narrower scope before
drawing conclusions from missing sections.

## Flags

| Flag | Config key | Default |
|---|---|---|
| `--config` | | none |
| `--kubeconfig` | `kubernetes.kubeconfig` | default loading rules |
| `--context` | `kubernetes.context` | current context |
| `--kube-qps`, `--kube-burst` | `kubernetes.qps`, `kubernetes.burst` | `20`, `40` |
| `--namespaces` | `scope.namespaces` | all (comma-separated globs) |
| `--max-output-bytes` | `limits.maxOutputBytes` | `65536` |
| | `limits.maxLogLines` | `2000` |
| `--toolsets` | `toolsets` | all |
| `--enable-tools` | `tools.enable` | none |
| `--disable-tools` | `tools.disable` | none |
| `--prometheus-url` | `backends.prometheus.url` | none |
| `--loki-url` | `backends.loki.url` | none |
| `--elasticsearch-url` | `backends.elasticsearch.url` | none |
| `--tempo-url` | `backends.tempo.url` | none |
| `--jaeger-url` | `backends.jaeger.url` | none |
| `--audit-log` | `audit.log` | `-` (stderr) |
| `--transport` | `server.transport` | `stdio` |
| `--listen` | `server.listen` | `127.0.0.1:8080` |
| `--http-token-file` | `server.httpTokenFile` | `KUBEWITNESS_HTTP_TOKEN` |
| `--log-level` | `logLevel` | `info` |
| `--version` | | |

## In a cluster: ConfigMap

Mount the file from a ConfigMap and point `--config` at it. The token stays
in a Secret; the file only names its path.

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: kubewitness
  namespace: kubewitness
data:
  kubewitness.yaml: |
    apiVersion: kubewitness.io/v1alpha1
    kind: Config
    scope:
      namespaces: [app-*]
    toolsets: [diagnose]
    tools:
      enable: [cluster_info]
    server:
      transport: http
      listen: 0.0.0.0:8080
      httpTokenFile: /var/run/kubewitness/token
```

In the Deployment:

```yaml
        args: ["--config=/etc/kubewitness/config/kubewitness.yaml"]
        volumeMounts:
          - {name: config, mountPath: /etc/kubewitness/config, readOnly: true}
      volumes:
        - name: config
          configMap: {name: kubewitness}
```

kubewitness reads the file once at startup; restart the pod after changing
it. The Helm chart (`charts/kubewitness`) renders this ConfigMap from its
`config` values and restarts the pod on changes.
