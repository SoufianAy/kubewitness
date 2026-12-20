# 17. Jaeger and Elasticsearch as further backends

- Status: accepted
- Date: 2026-12-20

## Context

Many clusters keep traces in Jaeger and logs in Elasticsearch or
OpenSearch instead of Tempo and Loki. The tools should not depend on which
product holds the data, and the backend guard of ADR 0012 must keep the same
guarantees for these APIs, including Elasticsearch, whose search takes a
JSON body that can run scripts and aggregations.

## Decision

- **One backend per signal.** `backends.jaeger` is an alternative to
  `backends.tempo`, `backends.elasticsearch` an alternative to
  `backends.loki`. Configuring both of a pair is an error, so it is always
  clear where a tool reads from. The tools stay the same: `find_traces`,
  `get_trace`, `search_logs` and `investigate` work with either backend.
- **Jaeger through API v3.** Jaeger v2 removed the older internal HTTP API;
  API v3 exists since Jaeger 1.35 and returns OTLP JSON, so Tempo and Jaeger
  share one parser. Jaeger has no query language: `find_traces` takes a
  service with operation, `errorsOnly` and `minDuration`; a TraceQL query is
  refused with a message saying so. The guard allows only the trace search,
  trace by ID, services and operations; search needs a time range within
  the budget and `query.search_depth` within `maxTraces`.
- **Elasticsearch and OpenSearch through `_search` only.** The guard allows
  `GET /` (version) and `POST /<index pattern>/_search`, with no URL
  parameters, so no scroll, no `_bulk`, `_doc`, `_delete_by_query`, `_sql`,
  `_cat`, `_cluster` or `_security`. The JSON body must carry `size` within
  `maxLines` and a time range filter within `maxRange`. Scripts, runtime
  fields, aggregations, point in time, suggesters, rescoring and kNN are
  refused anywhere in the body.
- **Structured filters plus a Lucene query string.** `search_logs` builds a
  bool query: a time range, term filters for namespace and container, a
  term or prefix filter for the pod, and optionally a `query_string` with
  leading wildcards disabled. The namespace is always a term filter outside
  the query string, so under a namespace scope the query string cannot
  widen the search.
- **Field names are configuration.** The defaults follow the Elastic Common
  Schema (`kubernetes.namespace`, `kubernetes.pod.name`, ...). Collectors
  that write other fields (Fluent Bit) or indexes without a template
  (`.keyword` sub-fields) are configured, not guessed.
- **Authentication** by a token file read on every request with the scheme
  Bearer, ApiKey or Basic, a CA file and fixed headers.

## Consequences

- LogQL-only features (metric queries such as `count_over_time`) are not
  available with Elasticsearch; patterns and raw lines are.
- Users without the `monitor` cluster privilege get no version in
  `cluster_info`; a minimal search checks that the index answers instead.
- e2e tests run against Jaeger v2 and OpenSearch; Elasticsearch 9 was tested
  manually, as its default `logs-*-*` mappings match the ECS defaults.
