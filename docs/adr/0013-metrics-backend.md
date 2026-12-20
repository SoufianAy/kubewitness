# 13. Metrics backend

- Status: accepted
- Date: 2026-12-20

## Context

Many incidents are resource problems that the Kubernetes API does not show:
a container at 95% of its memory limit before the OOMKill, CPU throttling
that makes probes time out, a restart rate. Prometheus and compatible systems
have this data. v0.3 connects kubewitness to them. Three questions had to be
answered: how the backend is configured, which tools use it, and how the
namespace scope applies to data that is not protected by Kubernetes RBAC.

## Decision

- **One Prometheus-compatible query API** per kubewitness process, configured
  in `backends.prometheus` (URL, bearer token file, CA file, headers, query
  budget) or with `--prometheus-url`. The client lives in `internal/metrics`
  and is built on the backend guard of ADR 0012; only the query, range query,
  alerts and build-info endpoints are used. The token file is read per
  request so that projected or rotated tokens work. Responses are capped at
  16 MiB.
- **No automatic connection.** `cluster_info` lists in-cluster Services that
  look like a Prometheus query API, but kubewitness only connects to a
  backend the operator configured. Talking to a new system is a decision of
  the operator, not of the agent.
- **The `metrics` toolset is tied to the backend.** Without a backend its
  tools are not registered and the default selection leaves it out; naming it
  is a startup error that names the missing setting.
- **Summaries, not samples.** `workload_metrics` and range queries in
  `query_metrics` return now, average, p95, maximum and trend per series.
  Raw samples cost context and an agent cannot read a curve from numbers
  anyway. `workload_metrics` builds its queries from the pods kubewitness
  found through the Kubernetes API, so agents need no PromQL for the common
  case and cannot widen the query by accident.
- **Findings with fixed thresholds.** Memory working set at or above 90% of
  the limit, throttling in 25% of CFS periods or more, average CPU above twice
  the request, restarts in the window. `diagnose_workload` adds these with
  one hour of usage; `cluster_triage` adds firing alerts, critical ones as
  problems and the rest as one line. A failing backend never fails a
  diagnosis; it is reported in the output.
- **Namespace scope.** Prometheus returns everything it stores to anyone who
  can query it. `workload_metrics` and `list_alerts` check the scope (alerts
  without a namespace label are hidden under a scope). Free PromQL cannot be
  scoped without rewriting queries, so under a namespace scope `query_metrics`
  is only exposed when it is named in `tools.enable`. Operators who need
  isolation point kubewitness at a tenant-scoped endpoint (prom-label-proxy,
  a Mimir tenant).

## Consequences

- Metric findings depend on cAdvisor and kube-state-metrics series with
  their usual names (`container_*`, `kube_pod_container_status_restarts_total`).
  Missing series are named in the output instead of being silently empty.
- The NetworkPolicy of the Helm chart needs an egress rule to the backend
  (`networkPolicy.egress.extraRules`).
- Alertmanager (silences, inhibitions) is not queried; `list_alerts` shows
  what Prometheus evaluates. An Alertmanager backend can follow if users ask.
- Rewriting PromQL to enforce the scope (with the Prometheus parser) stays an
  option for later; it would add a large dependency.
