# 12. Backend guard and query budgets

- Status: accepted
- Date: 2026-12-20

## Context

From v0.3 on, kubewitness talks to observability backends: Prometheus and
compatible APIs (Thanos, Mimir, VictoriaMetrics), Loki, Tempo. Two risks come
with that, independent of the Kubernetes guard (ADR 0004):

1. **Writes and admin actions.** These APIs have endpoints that delete data
   (`/api/v1/admin/tsdb/delete_series`, Loki's delete API), take snapshots,
   reload or shut down the server (`/-/quit`), accept pushes or expose the
   configuration. Backend credentials are often broad, and many backends
   run without authentication inside the cluster.
2. **Load.** A single PromQL or LogQL query over a long range with a small
   step can occupy a backend for minutes. An agent that retries or fans out
   can take monitoring down exactly during an incident.

## Decision

Every backend client is built from `internal/backend`; no tool creates its
own HTTP client for a backend.

- **Backend guard** (`backend.Guard`, an `http.RoundTripper`): per backend
  kind an allowlist of query endpoints with their methods. Everything else is
  refused before it leaves the process. The guard also refuses requests to
  another scheme or host than the configured backend, paths outside its base
  path, non-canonical or percent-encoded paths, credentials in URLs, POST
  bodies that are not form-encoded, and it never follows redirects.
- **Query budgets** (`backend.Budget`), checked by the guard on the query
  string and on form bodies: maximum time range, points per series for range
  queries (range / step), a required `limit` for series, label, log and trace
  queries, a request timeout and a cap on concurrent requests per backend.
  Errors name the limit and how to narrow the query, so agents can retry
  with a smaller question instead of failing silently.
- Defaults are small (7 days, 1000 points, 500 series, 1000 log lines,
  50 traces, 30 s, 4 concurrent). The configuration file gets a `backends`
  section with per-backend budgets when the first backend toolset ships.
- The guard is tested with tables per backend and fuzzed against an
  independent oracle in CI, like the Kubernetes guard.

## Alternatives considered

- **Rely on backend authorization.** Most self-hosted Prometheus and Loki
  installations have none, or one token for everything.
- **Budgets in each tool only.** Easy to forget in a new tool; the guard
  makes them impossible to bypass for any request.
- **Rewriting queries to fit the budget** (raise the step, shorten the
  range). Silently changes the meaning of a result; refusing with a clear
  message is more honest.

## Consequences

- New endpoints need an allowlist change with tests; that is a reviewed
  change to this ADR's scope.
- Queries that legitimately need more (a 30-day trend) need a larger budget
  in the configuration, a deliberate operator decision.
- Concurrency is limited per guard instance; one guard per configured
  backend.
