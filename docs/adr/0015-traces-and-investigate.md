# 15. Traces and investigate

- Status: accepted
- Date: 2026-12-20

## Context

Traces answer what metrics and logs cannot: which downstream call made a
request slow or fail. A raw trace is a tree of hundreds of spans with dozens
of attributes each, far too much for a context window. And during an
incident the agent has to look at all signals of one workload, which takes
many calls and lets it miss the order in which things happened.

## Decision

- **Tempo as the first trace backend**, configured in `backends.tempo` or
  with `--tempo-url`, behind the backend guard of ADR 0012. The client uses
  the search API (TraceQL) and the trace-by-ID API, v2 first with a fallback
  to v1, and parses OTLP JSON with hex or base64 span IDs. Trace IDs are
  validated as hex before they become part of a URL.
- **`find_traces`** takes a service name with `errorsOnly` and `minDuration`,
  or TraceQL. It asks for the budget's worth of traces and returns them
  slowest first, because Tempo returns matches in no particular order.
- **`get_trace` explains instead of dumping.** Failing spans deepest first
  (the deepest failing span is usually the cause, its ancestors only
  propagate it) with status message, exception and a fixed set of useful
  attributes; the critical path (from the root, the child that finishes
  last); self time per service; and a span tree capped at 40 lines in which
  runs of identical sibling calls are collapsed ("12x SELECT, 340ms in
  total"), which makes N+1 patterns visible.
- **Scope.** Traces carry no reliable namespace. Under a namespace scope the
  trace tools are only exposed when named in `tools.enable`, the same rule as
  for `query_metrics` (ADR 0013).
- **`investigate`** (toolset `diagnose`) correlates the signals of one
  workload: the findings of `diagnose_workload`, alerts linked to the
  workload or its pods, usage, error and warning log patterns (Loki when
  configured, because it also has the logs of replaced pods, else the pods'
  logs), and failing traces with the cause of the latest one. A timeline
  orders rollouts, warning events, the first occurrence of log errors, alerts
  and the first failing trace; what started before the window and still
  matters is shown at the window start as "already since". Every signal is
  best effort: an unavailable backend is listed under "Not checked" and never
  fails the call.
- The trace service name defaults to the `app.kubernetes.io/name` or `app`
  label, else the workload name, and can be given explicitly.

## Consequences

- Jaeger stays on the roadmap; it needs its own allowlist in the guard.
- `investigate` costs several backend queries per call, all within the
  budgets; agents should use it for unclear cases, not for every workload.
- Search results cannot say how many traces of a service succeeded, so there
  is no error rate; the metrics backend is the place for rates.
